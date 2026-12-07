package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/gateway"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

// --- Sandboxes ---

type createSandboxReq struct {
	Name       string               `json:"name"`
	TemplateID string               `json:"template_id,omitempty"`
	Image      string               `json:"image,omitempty"` // v0.3: image name
	From       string               `json:"from,omitempty"`  // fork: clone this running sandbox (memory copy)
	CPUs       float64              `json:"cpus,omitempty"`
	MemoryMB   int                  `json:"memory_mb,omitempty"`
	DiskSizeMB int                  `json:"disk_size_mb,omitempty"` // v0.3: resize rootfs
	Env        map[string]string    `json:"env,omitempty"`
	Init       string               `json:"init,omitempty"`
	NewVolumes []engine.VolumeSpec  `json:"new_volumes,omitempty"`
	Volumes    []engine.VolumeMount `json:"volumes,omitempty"`
	Mounts     []engine.FsMount     `json:"mounts,omitempty"` // live virtio-fs host-dir binds (create --mount)
	KeepHot    bool                 `json:"keep_hot,omitempty"`
	Hugepages  bool                 `json:"hugepages,omitempty"` // 2MB hugepages (faster boot, no Diff snapshots)

	// v0.3: persistent volumes
	PersistentVolumes []engine.PersistentVolume `json:"persistent_volumes,omitempty"`

	// B15: secrets and files on create
	Secrets []string        `json:"secrets,omitempty"` // secret names to resolve from store
	Files   []createFileReq `json:"files,omitempty"`   // files to inject via config drive

	// Secrets the guest gets as placeholders, substituted by netd only toward
	// the named hosts (grant_handlers.go). Env var = secret name.
	SecretGrants []createGrantReq `json:"secret_grants,omitempty"`

	// G1.6: operator-controlled labels for fleet enumeration
	Labels map[string]string `json:"labels,omitempty"`

	// Per-sandbox network policy; nil resolves to the configured default (none
	// unless the operator explicitly configures another posture).
	NetPolicy *gateway.NetPolicyWire `json:"net_policy,omitempty"`
}

// createFileReq describes a file to inject at sandbox creation.
type createFileReq struct {
	GuestPath string `json:"guest_path"`
	Content   string `json:"content"`        // base64-encoded
	Mode      string `json:"mode,omitempty"` // default "0644"
}

// checkSandboxSize answers 400 and returns false when a sandbox of this size
// is over user's per-sandbox caps. Create and snapshot resume both ask, so the
// limits and their messages are one thing.
func checkSandboxSize(w http.ResponseWriter, user *store.User, cpus float64, memoryMB int) bool {
	if cpus > float64(user.MaxCPUsPerSandbox) {
		errResp(w, 400, fmt.Sprintf("max %d CPUs per sandbox", user.MaxCPUsPerSandbox))
		return false
	}
	if memoryMB > user.MaxMemoryMBPerSandbox {
		errResp(w, 400, fmt.Sprintf("max %d MB memory per sandbox", user.MaxMemoryMBPerSandbox))
		return false
	}
	return true
}

// handleSandboxList serves GET /sandboxes.
func (s *Server) handleSandboxList(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())

	labelFilter, err := parseLabelQueryParams(r.URL.Query()["label"])
	if err != nil {
		errResp(w, 400, err.Error())
		return
	}
	list, err := s.store.ListSandboxesWithFilter(r.Context(), user.ID, labelFilter)
	if err != nil {
		errRespInternal(w, r, "list sandboxes failed", err)
		return
	}
	if list == nil {
		list = []store.Sandbox{}
	}

	self := ""
	var peers map[string]bool // available members, with or without the thermal RPC
	if s.forwarder != nil {
		self = s.forwarder.Self()
		if slices.ContainsFunc(list, func(sb store.Sandbox) bool { return sb.Node != "" && sb.Node != self }) {
			members, err := s.store.ListMembers(r.Context())
			if err != nil {
				errRespInternal(w, r, "list sandbox members failed", err)
				return
			}
			peers = make(map[string]bool, len(members))
			for _, m := range members {
				if m.Role == "member" && !m.Down {
					peers[m.Name] = m.SupportsFeature(store.FeatureThermalQuery, 1)
				}
			}
		}
	}

	// Enrich with thermal state + published URLs
	type enrichedSandbox struct {
		store.Sandbox
		Thermal string   `json:"thermal,omitempty"`
		URLs    []string `json:"urls,omitempty"`
	}

	// Thermal state (read-only, no VM interaction)
	te, hasThermal := thermalOf(s.engine)

	// Published URLs (single query for all user's rules)
	rules, _ := s.store.ListUserPublishRules(r.Context(), user.ID)
	urlsByID := make(map[string][]string)
	zone := s.domainFor(r).ProxyZone
	for _, r := range rules {
		url := publishedURL(r.Alias, zone, s.publicProxyAddr)
		urlsByID[r.SandboxID] = append(urlsByID[r.SandboxID], url)
	}

	var foreignRows map[string][]int
	enriched := make([]enrichedSandbox, len(list))
	for i, sb := range list {
		foreign := self != "" && sb.Node != "" && sb.Node != self
		var queryThermal bool
		if foreign {
			var available bool
			queryThermal, available = peers[sb.Node]
			if !available {
				sb.Status = "unknown"
			}
		}
		enriched[i] = enrichedSandbox{Sandbox: sb}
		if sb.Status == "running" {
			if queryThermal {
				if foreignRows == nil {
					foreignRows = make(map[string][]int)
				}
				foreignRows[sb.Node] = append(foreignRows[sb.Node], i)
			} else if !foreign && hasThermal {
				enriched[i].Thermal = te.ThermalState(sb.EngineID)
			}
		}
		if urls, ok := urlsByID[sb.ID]; ok {
			enriched[i].URLs = urls
		}
	}
	if len(foreignRows) != 0 {
		// Thermal state is owner-local and optional; slow peers share
		// one latency budget and cannot fail the metadata read.
		ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
		defer cancel()
		var wg sync.WaitGroup
		for node, rows := range foreignRows {
			wg.Go(func() {
				ids := make([]string, len(rows))
				for i, row := range rows {
					ids[i] = enriched[row].EngineID
				}
				states, err := s.forwarder.ThermalStates(ctx, node, ids)
				if err != nil {
					slog.Debug("cluster.thermal_lookup_failed", "node", node, "error", err)
					return
				}
				for i, row := range rows {
					enriched[row].Thermal = states[ids[i]]
				}
			})
		}
		wg.Wait()
	}
	writeJSON(w, 200, enriched)
}

// handleSandboxCreate serves POST /sandboxes.
func (s *Server) handleSandboxCreate(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	p := placementFrom(r.Context())

	handlerStart := time.Now()
	handlerPhase := func(name string) {
		slog.Debug("create.handler", "phase", name,
			"elapsed_ms", time.Since(handlerStart).Milliseconds())
	}

	var req createSandboxReq
	if err := readPlacementJSON(r, &req); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	reserved, ok := s.acceptPlacementReservation(w, r, req.Name)
	if !ok {
		return
	}
	var info engine.SandboxInfo
	pendingID := reserved.ID
	defer func() {
		if pendingID != "" {
			s.releaseSandbox(r.Context(), pendingID, info.EngineID)
		}
	}()
	handlerPhase("request_parsed")

	if req.From != "" && len(req.Mounts) > 0 {
		errResp(w, 400, "mounts cannot be added to a fork; create a fresh sandbox instead")
		return
	}
	if req.From != "" && req.NetPolicy != nil {
		errResp(w, http.StatusBadRequest, "a fork inherits the source's net_policy; explicit network overrides are not supported")
		return
	}
	checkMounts := func() bool {
		if status, message := s.authorizeMounts(req.Mounts); status != 0 {
			errResp(w, status, message)
			return false
		}
		return true
	}
	if p == nil && !checkMounts() {
		return
	}

	// An interrupted create may have consumed the very slot it is trying
	// to recover. Keep the legacy quota-first behavior for ordinary requests.
	if pendingID == "" && r.Header.Get("X-Bhatti-Create-Replay") == "true" && isValidName(req.Name) {
		existing, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.Sandbox, error) {
			return s.store.GetActiveSandboxByName(ctx, user.ID, req.Name)
		})
		if err == nil {
			existingSandboxResponse(w, existing)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			if !writeClusterError(w, err) {
				errRespInternal(w, r, "read sandbox failed", err)
			}
			return
		}
	}

	if !s.checkSandboxQuota(w, r, user) {
		return
	}

	// Validate sandbox name
	if req.Name != "" && !isValidName(req.Name) {
		errResp(w, 400, "invalid sandbox name: must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,62}")
		return
	}
	if pendingID != "" {
		req.Name = reserved.Name
	}

	// Validate labels.
	if err := validateLabels(req.Labels); err != nil {
		errResp(w, 400, err.Error())
		return
	}

	// Resolve posture explicitly before persisting or pushing the policy.
	// A sibling-only opt-in needs a NIC but must not imply public internet.
	// Without rules the server default is none unless configured otherwise.
	np := gateway.NetPolicyWire{}
	if req.NetPolicy != nil {
		np = *req.NetPolicy
	}
	if np.Default == "" {
		switch {
		case np.Siblings == "allow" || len(np.AllowHosts) > 0 || len(np.AllowCIDRs) > 0:
			np.Default = "deny"
		case s.defaultEgress != "":
			np.Default = s.defaultEgress
		default:
			np.Default = gateway.PostureNone
		}
	}
	if err := gateway.ValidateWire(np); err != nil {
		errResp(w, 400, "invalid net_policy: "+err.Error())
		return
	}
	req.NetPolicy = &np

	// Create-time secret grants: checked before anything is built; the
	// placeholders are minted just before boot.
	grantHostsBySecret := make(map[string][]string, len(req.SecretGrants))
	if len(req.SecretGrants) > 0 && req.From != "" {
		errResp(w, 400, "secret grants can't be injected into a fork (its environment is the source's); it inherits the source's active grants, and `bhatti secret grant` adds more once it exists")
		return
	}
	for _, g := range req.SecretGrants {
		if g.Secret == "" {
			errResp(w, 400, "secret grant: secret name required")
			return
		}
		if _, dup := grantHostsBySecret[g.Secret]; dup {
			errResp(w, 400, fmt.Sprintf("secret %q is granted twice", g.Secret))
			return
		}
		if slices.Contains(req.Secrets, g.Secret) {
			errResp(w, 400, fmt.Sprintf("secret %q is requested both as a plain secret and as a grant", g.Secret))
			return
		}
		hosts, err := grantHosts(g.Hosts, req.NetPolicy)
		if err != nil {
			errResp(w, 400, fmt.Sprintf("secret grant %q: %v", g.Secret, err))
			return
		}
		if _, err := s.store.GetSecret(r.Context(), user.ID, g.Secret); err != nil {
			errResp(w, 400, fmt.Sprintf("secret %q not found", g.Secret))
			return
		}
		grantHostsBySecret[g.Secret] = hosts
	}
	if p == nil && len(req.SecretGrants) > 0 {
		if _, ok := s.engine.(engine.GuestAgentCapabilities); !ok {
			errResp(w, 501, "engine does not support guest-agent capability checks for secret grants")
			return
		}
	}

	var spec engine.SandboxSpec
	var templateID string
	var volumes []engine.VolumeMount
	var autoVolumes []string

	if req.TemplateID != "" {
		// --- Template-based creation (existing behavior) ---
		tmpl, err := s.store.GetTemplate(r.Context(), req.TemplateID)
		if err != nil {
			errResp(w, 404, "template not found")
			return
		}
		templateID = tmpl.ID

		name := req.Name
		if name == "" {
			name = tmpl.Name + "-" + genID()[:6]
		}

		// Resolve volumes: use request volumes if provided, else template defaults
		volumes = req.Volumes
		if len(volumes) == 0 && len(tmpl.Mounts) > 0 {
			for _, m := range tmpl.Mounts {
				volName := m.VolumeName
				if volName == "" {
					volName = "bhatti-" + name + "-workspace"
				}
				if m.AutoCreate {
					if p == nil {
						s.store.CreateVolume(r.Context(), volName) // idempotent
					} else {
						autoVolumes = append(autoVolumes, volName)
					}
				}
				volumes = append(volumes, engine.VolumeMount{
					Name: volName, Target: m.Target, ReadOnly: m.ReadOnly,
				})
			}
		}

		// B2: Build env from request env, then add secrets. Secrets are the
		// union of tmpl.Secrets and req.Secrets (dedup, template names first
		// for deterministic error ordering). Secrets override env for the
		// same name, matching the direct-creation branch.
		env := make(map[string]string)
		for k, v := range req.Env {
			env[k] = v
		}
		seenSecret := make(map[string]bool, len(tmpl.Secrets)+len(req.Secrets))
		secretNames := make([]string, 0, len(tmpl.Secrets)+len(req.Secrets))
		for _, name := range tmpl.Secrets {
			if !seenSecret[name] {
				secretNames = append(secretNames, name)
				seenSecret[name] = true
			}
		}
		for _, name := range req.Secrets {
			if !seenSecret[name] {
				secretNames = append(secretNames, name)
				seenSecret[name] = true
			}
		}
		for _, secretName := range secretNames {
			ciphertext, err := s.store.GetSecretValue(r.Context(), user.ID, secretName)
			if err != nil {
				errResp(w, 400, fmt.Sprintf("secret %q not found", secretName))
				return
			}
			plaintext, err := s.decryptSecret(ciphertext)
			if err != nil {
				errResp(w, 500, fmt.Sprintf("decrypt secret %q failed", secretName))
				return
			}
			env[secretName] = string(plaintext)
		}

		// B2: Resolve files from request (templates have no files of their own).
		var files map[string]engine.FileSpec
		if len(req.Files) > 0 {
			files = make(map[string]engine.FileSpec, len(req.Files))
			for _, f := range req.Files {
				if f.GuestPath == "" {
					errResp(w, 400, "file guest_path required")
					return
				}
				content, err := base64.StdEncoding.DecodeString(f.Content)
				if err != nil {
					errResp(w, 400, fmt.Sprintf("file %q: invalid base64 content", f.GuestPath))
					return
				}
				mode := f.Mode
				if mode == "" {
					mode = "0644"
				}
				files[f.GuestPath] = engine.FileSpec{Content: content, Mode: mode}
			}
		}

		// Apply request overrides on template defaults
		cpus := tmpl.CPUs
		if req.CPUs > 0 {
			cpus = req.CPUs
		}
		memMB := tmpl.MemoryMB
		if req.MemoryMB > 0 {
			memMB = req.MemoryMB
		}

		spec = engine.SandboxSpec{
			Name:              name,
			Image:             tmpl.Image,
			CPUs:              cpus,
			MemoryMB:          memMB,
			DiskSizeMB:        req.DiskSizeMB,
			Labels:            tmpl.Labels,
			UserData:          tmpl.UserData,
			Env:               env,
			Init:              req.Init,
			Files:             files,
			Volumes:           volumes,
			Mounts:            req.Mounts,
			PersistentVolumes: req.PersistentVolumes,
			Hugepages:         req.Hugepages,
		}
		// Request image overrides template image
		if req.Image != "" {
			spec.Image = req.Image
		}
	} else {
		// --- Direct creation (no template) ---
		env := req.Env
		if env == nil {
			env = make(map[string]string)
		}

		// B15: Resolve secrets from store (same logic as template path)
		for _, secretName := range req.Secrets {
			ciphertext, err := s.store.GetSecretValue(r.Context(), user.ID, secretName)
			if err != nil {
				errResp(w, 400, fmt.Sprintf("secret %q not found", secretName))
				return
			}
			plaintext, err := s.decryptSecret(ciphertext)
			if err != nil {
				errResp(w, 500, fmt.Sprintf("decrypt secret %q failed", secretName))
				return
			}
			env[secretName] = string(plaintext)
		}

		// B15: Resolve files from request
		var files map[string]engine.FileSpec
		if len(req.Files) > 0 {
			files = make(map[string]engine.FileSpec, len(req.Files))
			for _, f := range req.Files {
				if f.GuestPath == "" {
					errResp(w, 400, "file guest_path required")
					return
				}
				content, err := base64.StdEncoding.DecodeString(f.Content)
				if err != nil {
					errResp(w, 400, fmt.Sprintf("file %q: invalid base64 content", f.GuestPath))
					return
				}
				mode := f.Mode
				if mode == "" {
					mode = "0644"
				}
				files[f.GuestPath] = engine.FileSpec{Content: content, Mode: mode}
			}
		}

		spec = engine.SandboxSpec{
			Name:              req.Name,
			Image:             req.Image, // user-visible image name; mirror of template branch so inspect/audit show the real image, not the "minimal" fallback
			CPUs:              req.CPUs,
			MemoryMB:          req.MemoryMB,
			DiskSizeMB:        req.DiskSizeMB,
			Env:               env,
			Init:              req.Init,
			Files:             files,
			NewVolumes:        req.NewVolumes,
			Volumes:           req.Volumes,
			Mounts:            req.Mounts,
			PersistentVolumes: req.PersistentVolumes,
			Hugepages:         req.Hugepages,
		}
		volumes = req.Volumes

		// Apply defaults
		if spec.CPUs == 0 {
			spec.CPUs = 1
		}
		if spec.MemoryMB == 0 {
			spec.MemoryMB = 1024
		}
		if spec.Name == "" {
			spec.Name = "sandbox-" + genID()[:6]
		}
	}

	// Explicit retries get the committed sandbox before validating it as
	// a new boot (the request may name an image or source now gone).
	if spec.Name != "" {
		existing, err := s.store.GetActiveSandboxByName(r.Context(), user.ID, spec.Name)
		if err == nil {
			existingSandboxResponse(w, existing)
			return
		}
	}

	// A fork runs at its source's size, a template at its own: the caps
	// judge what will actually run, and a cap lowered since the source or
	// template was made still applies.
	var src *store.Sandbox // fork source
	var forker engine.ForkEngine
	if req.From != "" {
		if p == nil {
			var ok bool
			if forker, ok = s.engine.(engine.ForkEngine); !ok {
				errResp(w, 501, "engine does not support fork (--from)")
				return
			}
		}
		var serr error
		if src, serr = lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.Sandbox, error) {
			return s.store.GetSandbox(ctx, user.ID, req.From)
		}); serr != nil {
			if !writeClusterError(w, serr) {
				errResp(w, 404, fmt.Sprintf("source sandbox %q not found", req.From))
			}
			return
		}
		// The record matches the forked VM: the source's image, vCPUs and
		// RAM, and a clone of its disk.
		spec.Image = src.Image
		spec.CPUs = src.CPUs
		spec.MemoryMB = src.MemoryMB
		spec.DiskSizeMB = src.DiskSizeMB
	}
	if !checkSandboxSize(w, user, spec.CPUs, spec.MemoryMB) {
		return
	}

	// Set user context for engine-level network isolation
	spec.UserID = user.ID
	spec.SubnetIndex = user.SubnetIndex
	spec.NetPolicy = req.NetPolicy // resolved above: never nil

	var constraints store.PlacementConstraints
	imageName := req.Image
	if p != nil && src == nil {
		imageName = spec.Image // a template can also name a required image
	}
	if imageName != "" {
		img, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.ImageRecord, error) {
			return s.store.GetImage(ctx, user.ID, imageName)
		})
		if err != nil {
			if !writeClusterError(w, err) {
				errResp(w, 404, fmt.Sprintf("image %q not found", imageName))
			}
			return
		}
		spec.BaseImage = img.FilePath
		if p != nil {
			if img.Source != "built-in" {
				constraints.ImageNodes = []string{p.owner(img.Node)}
			} else if img.FilePath != "" {
				spec.BaseImage = filepath.Join(s.dataDir, "images", filepath.Base(img.FilePath))
			}
		}
	}
	if p != nil {
		if src != nil {
			constraints.SourceNode = p.owner(src.Node)
		}
		if len(volumes) != 0 {
			// Legacy template volumes have no ownership column; like other
			// unstamped assets, they belong to the original member.
			constraints.VolumeNodes = append(constraints.VolumeNodes, p.original)
		}
		for _, vol := range spec.PersistentVolumes {
			if !checkPersistentMount(w, vol) {
				return
			}
			node, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (string, error) {
				return s.store.PersistentVolumeNode(ctx, user.ID, vol.Name)
			})
			switch {
			case err == nil:
				constraints.VolumeNodes = append(constraints.VolumeNodes, p.owner(node))
			case !errors.Is(err, store.ErrNotFound):
				errRespInternal(w, r, "resolve volume placement failed", err)
				return
			case !vol.AutoCreate || vol.SizeMB <= 0:
				errResp(w, http.StatusNotFound, fmt.Sprintf("volume %q not found", vol.Name))
				return
			}
		}
	}

	handlerPhase("spec_built")

	sbID, engineID := reserved.ID, reserved.EngineID
	if sbID == "" {
		sbID, engineID = genID(), genID()
	}
	sb := store.Sandbox{
		ID: sbID, Name: spec.Name, TemplateID: templateID, EngineID: engineID,
		CreatedBy: user.ID, Node: s.nodeName, KeepHot: req.KeepHot,
		CPUs: spec.CPUs, MemoryMB: spec.MemoryMB, DiskSizeMB: spec.DiskSizeMB,
		Image: spec.Image, Labels: req.Labels, HasInit: spec.Init != "",
	}
	if sb.Image == "" {
		sb.Image = "minimal"
	}
	if src != nil {
		sb.NetPolicy, sb.HasInit = src.NetPolicy, src.HasInit
	} else if b, err := json.Marshal(req.NetPolicy); err == nil {
		sb.NetPolicy = b
	}
	checkLocal := func() bool {
		if !checkMounts() {
			return false
		}
		if src != nil {
			var ok bool
			if forker, ok = s.engine.(engine.ForkEngine); !ok {
				errResp(w, 501, "engine does not support fork (--from)")
				return false
			}
		}
		if len(req.SecretGrants) != 0 {
			if _, ok := s.engine.(engine.GuestAgentCapabilities); !ok {
				errResp(w, 501, "engine does not support guest-agent capability checks for secret grants")
				return false
			}
		}
		return true
	}
	if !s.placeSandbox(w, r, &sb, constraints, true, checkLocal) {
		return
	}
	pendingID = sbID
	for _, name := range autoVolumes {
		if err := s.store.CreateVolume(r.Context(), name); err != nil {
			errRespInternal(w, r, "create template volume failed", err)
			return
		}
	}

	// Attachments can now be recorded against a real row even while the
	// engine is booting. ReleaseSandbox cleans them up if boot fails.
	var resolvedVolumes []engine.ResolvedVolume
	if len(spec.PersistentVolumes) > 0 {
		for _, vol := range spec.PersistentVolumes {
			if p == nil && !checkPersistentMount(w, vol) {
				return
			}

			existing, err := s.store.GetPersistentVolume(r.Context(), user.ID, vol.Name)
			if err != nil && vol.AutoCreate && vol.SizeMB > 0 {
				// Auto-create: insert store record first with status='creating'
				volDir := filepath.Join(s.dataDir, "volumes", user.ID)
				os.MkdirAll(volDir, 0700)
				volPath := filepath.Join(volDir, vol.Name+".ext4")

				storeVol := store.PersistentVolume{
					ID: genID(), UserID: user.ID, Node: sb.Node,
					Name: vol.Name, SizeMB: vol.SizeMB, FilePath: volPath,
					Status: "creating", CreatedAt: time.Now(),
				}
				createErr := s.store.CreatePersistentVolume(r.Context(), storeVol)
				if createErr != nil {
					if writeClusterError(w, createErr) {
						return
					}
					// UNIQUE violation — another request won the race
					time.Sleep(500 * time.Millisecond)
					existing, err = s.store.GetPersistentVolume(r.Context(), user.ID, vol.Name)
					if err != nil {
						errResp(w, 500, fmt.Sprintf("volume %q: race recovery failed", vol.Name))
						return
					}
					if existing.Status == "creating" {
						errResp(w, 409, fmt.Sprintf("volume %q is being created by another request, retry", vol.Name))
						return
					}
				} else {
					// We won the race. Create the ext4 file.
					if err := createVolumeFile(volPath, vol.SizeMB); err != nil {
						s.store.DeletePersistentVolume(r.Context(), user.ID, vol.Name)
						errRespInternal(w, r, "create volume failed", err)
						return
					}
					s.store.UpdatePersistentVolumeStatus(r.Context(), user.ID, vol.Name, "ready")
					storeVol.Status = "ready"
					existing = &storeVol
				}
			} else if err != nil {
				errResp(w, 404, fmt.Sprintf("volume %q not found", vol.Name))
				return
			}
			if p != nil && p.owner(existing.Node) != sb.Node {
				errResp(w, http.StatusConflict, fmt.Sprintf("volume %q is on a different node", vol.Name))
				return
			}

			// The attachment gate must cover both the fresh attachment read
			// and any journal repair. A backup clone and new RW attachment
			// take this same gate; neither may overlap e2fsck.
			if vol.ReadOnly {
				unlock := s.lockVolumeAttachments(user.ID, vol.Name)
				var checkErr error
				existing, checkErr = s.store.GetPersistentVolume(r.Context(), user.ID, vol.Name)
				if checkErr == nil && p != nil && p.owner(existing.Node) != sb.Node {
					checkErr = fmt.Errorf("volume %q is on a different node", vol.Name)
				}
				if checkErr == nil && existing.FilePath != "" {
					switch {
					case len(existing.Attachments) == 0:
						// A previously RW-mounted volume may need its journal
						// replayed before the first RO attachment.
						if !volumeIsClean(existing.FilePath) {
							slog.Info("cleaning dirty journal before ro attach", "volume", vol.Name)
							if out, err := exec.Command("e2fsck", "-f", "-y", existing.FilePath).CombinedOutput(); err != nil {
								slog.Warn("e2fsck before ro attach failed", "volume", vol.Name, "output", string(out), "error", err)
							}
						}
					case !volumeIsClean(existing.FilePath):
						// A mounted filesystem must never be repaired in place.
						checkErr = fmt.Errorf("volume %q has a dirty journal and existing attachments — detach all and retry", vol.Name)
					}
				}
				unlock() // The attachment takes the gate again below.
				if checkErr != nil {
					errResp(w, 409, checkErr.Error())
					return
				}
			}

			if err := s.attachPersistentVolume(r.Context(), user.ID, vol.Name, sbID, vol.Mount, vol.ReadOnly); err != nil {
				if !writeClusterError(w, err) {
					errResp(w, 409, err.Error())
				}
				return
			}

			resolvedVolumes = append(resolvedVolumes, engine.ResolvedVolume{
				FilePath: existing.FilePath,
				DriveID:  fmt.Sprintf("vol%d", len(resolvedVolumes)),
				Name:     vol.Name,
				Mount:    vol.Mount,
				ReadOnly: vol.ReadOnly,
			})
		}
		spec.ResolvedVolumes = resolvedVolumes
	}

	handlerPhase("volumes_resolved")
	handlerPhase("engine_create_start")
	bootCtx := engine.WithReservedEngineID(r.Context(), sb.EngineID)
	var err error
	var grants []store.SecretGrant // the sandbox's own at boot, or a fork's inherited ones
	if src != nil {
		// Fork: clone a running sandbox (memory copy) instead of a fresh boot.
		info, err = forker.Fork(bootCtx, src.EngineID, spec.Name)
	} else {
		// netd names the guest by our ID, so a grant minted now resolves
		// from the guest's first request. A sandbox with a network gets its
		// own CA in its trust store, so grants can be added while it runs.
		spec.SandboxID = sbID
		spec.RequireGuestCA = len(req.SecretGrants) > 0
		if !req.NetPolicy.NoNetwork() {
			spec.CACert, err = s.mintSandboxCA(r.Context(), user.ID, sbID, spec.Name)
		}
		for _, g := range req.SecretGrants {
			if err != nil {
				break
			}
			var grant store.SecretGrant
			if grant, err = s.newGrant(r.Context(), user.ID, g.Secret, sbID, grantHostsBySecret[g.Secret], 0); err == nil {
				spec.Env[g.Secret] = grant.Placeholder
				grants = append(grants, grant)
			}
		}
		if err == nil {
			info, err = s.engine.Create(bootCtx, spec)
		}
	}
	handlerPhase("engine_create_done")
	if err != nil {
		if src != nil && errors.Is(err, engine.ErrGuestReseedFailed) {
			s.RecordEvent(store.Event{
				Type: "guest.reseed_failed", UserID: user.ID, SandboxID: src.ID,
				Meta: map[string]any{"operation": "fork", "new_sandbox": spec.Name, "error": err.Error()},
			})
		}
		errRespInternal(w, r, "sandbox create failed", err)
		return
	}

	for _, v := range volumes {
		s.store.AttachVolume(detached(r.Context()), sbID, v.Name, v.Target, v.ReadOnly)
	}
	sb.EngineID, sb.Status, sb.IP = info.EngineID, info.Status, info.IP
	sb.EngineMeta = json.RawMessage("{}")
	if err := s.store.CommitSandbox(detached(r.Context()), &sb); err != nil {
		errRespInternal(w, r, "store sandbox failed", err)
		return
	}
	pendingID = ""
	if src != nil {
		grants = s.inheritFromSandbox(r.Context(), user.ID, src, sb)
	}

	handlerPhase("db_store_done")

	slog.Info("sandbox.created",
		"sandbox_id", sb.ID, "name", sb.Name, "user", user.Name,
		"cpus", spec.CPUs, "memory_mb", spec.MemoryMB)
	s.RecordEvent(store.Event{
		Type: "sandbox.created", UserID: user.ID, SandboxID: sb.ID,
		Meta: map[string]any{
			"name": sb.Name, "cpus": spec.CPUs, "memory_mb": spec.MemoryMB,
			"image": sb.Image, "template_id": templateID,
			"keep_hot": req.KeepHot,
		},
	})
	if src != nil && info.GuestReseedUnsupported {
		s.RecordEvent(store.Event{
			Type: "guest.reseed_unsupported", UserID: user.ID, SandboxID: sb.ID,
			Meta: map[string]any{"operation": "fork", "source_sandbox": src.ID},
		})
	}
	inheritedFrom := ""
	if src != nil {
		inheritedFrom = "sandbox:" + src.ID
	}
	writeJSON(w, 201, createdSandbox{Sandbox: sb, SecretGrants: s.announceGrants(grants, sb.Name, inheritedFrom)})
}

func checkPersistentMount(w http.ResponseWriter, vol engine.PersistentVolume) bool {
	if !isValidName(vol.Name) {
		errResp(w, 400, fmt.Sprintf("invalid volume name %q", vol.Name))
		return false
	}
	if !isValidMountPath(vol.Mount) {
		errResp(w, 400, fmt.Sprintf("invalid mount path %q: must be absolute, no '..' components, not a system path", vol.Mount))
		return false
	}
	return true
}

// handleSandboxGet serves GET /sandboxes/{id}.
func (s *Server) handleSandboxGet(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	id := r.PathValue("id")

	sb, err := s.lookupSandbox(r, user.ID, id)
	if err != nil {
		errResp(w, 404, "not found")
		return
	}
	// Refresh status from engine. Use sb.ID, not the URL path id —
	// callers can pass a name there and UpdateSandboxStatus keys on
	// the primary key, so a name would silently update zero rows.
	info, err := s.engine.Status(r.Context(), sb.EngineID)
	if err == nil {
		if info.Status != sb.Status {
			s.store.UpdateSandboxStatus(detached(r.Context()), sb.ID, info.Status)
		}
		sb.Status = info.Status
		sb.IP = info.IP
	}
	// Routing already brought this read to the owner. Keep the legacy
	// inspect shape for standalone and single-member daemons.
	if s.forwarder != nil && sb.Status == "running" {
		if te, ok := thermalOf(s.engine); ok {
			if state := te.ThermalState(sb.EngineID); state != "" {
				if multi, _ := s.store.HasOtherServingMember(r.Context(), s.forwarder.Self()); multi {
					writeJSON(w, 200, struct {
						*store.Sandbox
						Thermal string `json:"thermal"`
					}{sb, state})
					return
				}
			}
		}
	}
	writeJSON(w, 200, sb)
}

func (s *Server) writeUnknownSandbox(w http.ResponseWriter, sb *store.Sandbox) {
	sb.Status = "unknown"
	writeJSON(w, http.StatusOK, sb)
}

// handleSandboxDelete serves DELETE /sandboxes/{id}.
func (s *Server) handleSandboxDelete(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	id := r.PathValue("id")

	sb, err := s.lookupSandbox(r, user.ID, id)
	if err != nil {
		errResp(w, 404, "not found")
		return
	}
	// Hold the attachment leases through the engine's final guest sync and
	// teardown so another sandbox cannot mount the volume while it is written.
	s.closeTunnels(sb.EngineID) // close live WebSocket streams before the guest exits
	defer s.finishTunnelDestroy(sb.EngineID)
	if err := s.engine.Destroy(r.Context(), sb.EngineID); err != nil {
		slog.Warn("sandbox.destroy.engine_cleanup_failed", "sandbox", sb.ID, "error", err)
	}
	s.store.DetachVolumes(detached(r.Context()), sb.ID)
	s.store.DetachAllPersistentVolumesForSandbox(detached(r.Context()), sb.ID) // v0.3 persistent volumes
	if n, err := s.store.DeletePublishRulesForSandbox(detached(r.Context()), sb.ID); err != nil {
		slog.Warn("cleanup publish rules", "sandbox", sb.ID, "error", err)
	} else if n > 0 {
		slog.Info("cleaned up publish rules", "sandbox", sb.ID, "count", n)
	}
	if err := s.store.DeleteSandbox(detached(r.Context()), user.ID, sb.ID); err != nil {
		if !writeClusterError(w, err) {
			errRespInternal(w, r, "delete sandbox failed", err)
		}
		return
	}
	s.discardSubstitution(r.Context(), sb.ID)
	s.writeSandboxDestroyed(w, r, sb)
}

// Routing calls this only when no owner handler could have run this request.
func (s *Server) tombstoneSandbox(w http.ResponseWriter, r *http.Request, sb *store.Sandbox) {
	if err := s.store.TombstoneSandbox(detached(r.Context()), sb.CreatedBy, sb.ID, sb.Node); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			errResp(w, http.StatusNotFound, "not found")
		} else if !writeClusterError(w, err) {
			errRespInternal(w, r, "delete sandbox failed", err)
		}
		return
	}
	slog.Info("sandbox.destroy_tombstoned", "sandbox_id", sb.ID, "node", sb.Node)
	s.writeSandboxDestroyed(w, r, sb)
}

func (s *Server) writeSandboxDestroyed(w http.ResponseWriter, r *http.Request, sb *store.Sandbox) {
	user := UserFromContext(r.Context())
	slog.Info("sandbox.destroyed", "sandbox_id", sb.ID, "name", sb.Name, "user", user.Name)
	s.RecordEvent(store.Event{
		Type: "sandbox.destroyed", UserID: user.ID, SandboxID: sb.ID,
		Meta: map[string]any{
			"name":       sb.Name,
			"lifetime_s": int(time.Since(sb.CreatedAt).Seconds()),
		},
	})
	writeJSON(w, 200, map[string]string{"status": "destroyed"})
}

// handleSandboxPatch serves PATCH /sandboxes/{id}.
func (s *Server) handleSandboxPatch(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	id := r.PathValue("id")

	sb, err := s.lookupSandbox(r, user.ID, id)
	if err != nil {
		errResp(w, 404, "not found")
		return
	}
	var req struct {
		KeepHot      *bool             `json:"keep_hot"`
		Name         *string           `json:"name"`
		LabelsAdd    map[string]string `json:"labels_add,omitempty"`
		LabelsRemove []string          `json:"labels_remove,omitempty"`
	}
	if err := readJSON(r, &req); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	// Apply rename first so any subsequent log lines (and the keep_hot
	// wake path) reference the new name. Each field is independent;
	// these are sequential DB writes, not a single transaction —
	// acceptable since there is no consistency invariant between them.
	if req.Name != nil && *req.Name != sb.Name {
		newName := *req.Name
		if !isValidName(newName) {
			errResp(w, 400, "invalid sandbox name: must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,62}")
			return
		}
		if err := s.store.RenameSandbox(r.Context(), user.ID, sb.ID, newName); err != nil {
			if errors.Is(err, store.ErrConflict) {
				errResp(w, 409, fmt.Sprintf("name %q is already in use", newName))
				return
			}
			errRespInternal(w, r, "rename sandbox failed", err)
			return
		}
		oldName := sb.Name
		sb.Name = newName
		slog.Info("sandbox.updated",
			"sandbox_id", sb.ID, "old_name", oldName, "new_name", newName,
			"user", user.Name)
		s.RecordEvent(store.Event{
			Type: "sandbox.updated", UserID: user.ID, SandboxID: sb.ID,
			Meta: map[string]any{"old_name": oldName, "new_name": newName},
		})
	}
	// Labels: validate, then merge via UpdateSandboxLabels.
	if len(req.LabelsAdd) > 0 || len(req.LabelsRemove) > 0 {
		if err := validateLabels(req.LabelsAdd); err != nil {
			errResp(w, 400, err.Error())
			return
		}
		if err := validateLabelKeys(req.LabelsRemove); err != nil {
			errResp(w, 400, err.Error())
			return
		}
		if err := s.store.UpdateSandboxLabels(r.Context(), user.ID, sb.ID, req.LabelsAdd, req.LabelsRemove); err != nil {
			errRespInternal(w, r, "update labels failed", err)
			return
		}
		// Refresh sb so the response reflects the new labels.
		if refreshed, err := s.store.GetSandbox(r.Context(), user.ID, sb.ID); err == nil {
			sb = refreshed
		}
		slog.Info("sandbox.updated", "sandbox_id", sb.ID, "name", sb.Name,
			"labels_added", len(req.LabelsAdd), "labels_removed", len(req.LabelsRemove),
			"user", user.Name)
		s.RecordEvent(store.Event{
			Type: "sandbox.updated", UserID: user.ID, SandboxID: sb.ID,
			Meta: map[string]any{
				"name":           sb.Name,
				"labels_added":   len(req.LabelsAdd),
				"labels_removed": len(req.LabelsRemove),
			},
		})
	}
	if req.KeepHot != nil {
		if err := s.store.UpdateSandboxKeepHot(r.Context(), sb.ID, *req.KeepHot); err != nil {
			errRespInternal(w, r, "update keep_hot failed", err)
			return
		}
		sb.KeepHot = *req.KeepHot
		slog.Info("sandbox.updated", "sandbox_id", sb.ID, "name", sb.Name, "keep_hot", sb.KeepHot, "user", user.Name)
		s.RecordEvent(store.Event{
			Type: "sandbox.updated", UserID: user.ID, SandboxID: sb.ID,
			Meta: map[string]any{"name": sb.Name, "keep_hot": sb.KeepHot},
		})

		// If setting keep_hot=true, wake the sandbox immediately.
		if *req.KeepHot {
			if err := s.ensureHot(r.Context(), sb.EngineID); err != nil {
				errRespInternal(w, r, "wake sandbox failed", err)
				return
			}
			sb.Status = "running"
			s.store.UpdateSandboxStatus(detached(r.Context()), sb.ID, "running")
		}
	}
	writeJSON(w, 200, sb)
}

func (s *Server) handleSandboxStop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sb := s.getUserSandbox(w, r, id)
	if sb == nil {
		return
	}
	s.lifecycle.abortRestart(sb.EngineID) // a backing-off keep_hot restart must not undo this stop
	stopErr := s.engine.Stop(r.Context(), sb.EngineID)
	reason, poweredOffUnclean := uncleanStopReason(stopErr)
	if stopErr != nil && !poweredOffUnclean {
		errRespInternal(w, r, "stop sandbox failed", stopErr)
		return
	}
	s.store.StopSandbox(detached(r.Context()), sb.ID)
	if poweredOffUnclean {
		s.recordUncleanStop(*sb, reason)
	}
	user := UserFromContext(r.Context())
	s.RecordEvent(store.Event{
		Type: "sandbox.stopped", UserID: user.ID, SandboxID: sb.ID,
		Meta: map[string]any{"name": sb.Name, "reason": "api"},
	})
	updated, err := s.store.GetSandboxByID(r.Context(), sb.ID)
	if err != nil {
		sb.Status = "stopped"
		writeJSON(w, 200, sb)
		return
	}
	writeJSON(w, 200, updated)
}

func (s *Server) handleSandboxStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sb := s.getUserSandbox(w, r, id)
	if sb == nil {
		return
	}
	if err := s.checkStoredMounts(sb.EngineID); err != nil {
		errResp(w, http.StatusForbidden, err.Error())
		return
	}

	if err := s.engine.Start(r.Context(), sb.EngineID); err != nil {
		errRespInternal(w, r, "start sandbox failed", err)
		return
	}
	// Refresh from engine — IP may have changed after restart. Use
	// sb.ID throughout: the URL path id may be a name (resolveID in
	// the CLI returns names as-is when GET-by-name succeeds), and
	// these store methods all key on the primary key. Passing a name
	// is a silent no-op that leaves the store out of sync with the
	// engine — e.g. running VMs showing stopped in `bhatti list`.
	info, err := s.engine.Status(r.Context(), sb.EngineID)
	if err == nil {
		s.store.UpdateSandboxStatus(detached(r.Context()), sb.ID, info.Status)
		s.store.UpdateSandboxEngine(detached(r.Context()), sb.ID, sb.EngineID, info.IP)
	} else {
		s.store.UpdateSandboxStatus(detached(r.Context()), sb.ID, "running")
	}
	user := UserFromContext(r.Context())
	s.RecordEvent(store.Event{
		Type: "sandbox.started", UserID: user.ID, SandboxID: sb.ID,
		Meta: map[string]any{"name": sb.Name, "reason": "api"},
	})
	updated, err := s.store.GetSandboxByID(r.Context(), sb.ID)
	if err != nil {
		// Start succeeded but DB refresh failed — return the original sandbox
		// with updated status rather than null.
		sb.Status = "running"
		writeJSON(w, 200, sb)
		return
	}
	writeJSON(w, 200, updated)
}
