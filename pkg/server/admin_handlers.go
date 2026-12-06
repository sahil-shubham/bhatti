package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sahil-shubham/bhatti/pkg/agent"
	"github.com/sahil-shubham/bhatti/pkg/agent/proto"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/oci"
	"github.com/sahil-shubham/bhatti/pkg/secrets"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

func (s *Server) handleTemplateList(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListTemplates(r.Context())
	if err != nil {
		errRespInternal(w, r, "list templates failed", err)
		return
	}
	if list == nil {
		list = []store.Template{}
	}
	writeJSON(w, 200, list)
}

func (s *Server) handleTemplateCreate(w http.ResponseWriter, r *http.Request) {
	var t store.Template
	if err := readJSON(r, &t); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	if t.ID == "" {
		t.ID = genID()
	}
	if t.Engine == "" {
		t.Engine = "firecracker"
	}
	if t.CPUs == 0 {
		t.CPUs = 1
	}
	if t.MemoryMB == 0 {
		t.MemoryMB = 2048
	}
	t.CreatedAt = time.Now()
	if err := s.store.CreateTemplate(r.Context(), t); err != nil {
		errRespInternal(w, r, "create template failed", err)
		return
	}
	writeJSON(w, 201, t)
}

func (s *Server) handleTemplateGet(w http.ResponseWriter, r *http.Request) {
	t, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.Template, error) {
		return s.store.GetTemplate(ctx, r.PathValue("id"))
	})
	if err != nil {
		errResp(w, 404, "not found")
		return
	}
	writeJSON(w, 200, t)
}

func (s *Server) handleTemplateDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteTemplate(r.Context(), r.PathValue("id")); err != nil {
		if !writeClusterError(w, err) {
			errResp(w, 404, err.Error())
		}
		return
	}
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

const (
	wsPingInterval = 30 * time.Second
	wsPongTimeout  = 90 * time.Second // 3 missed pings = dead
	wsWriteTimeout = 10 * time.Second
)

type createSecretReq struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (s *Server) handleSecretList(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	list, err := s.store.ListUserSecrets(r.Context(), user.ID)
	if err != nil {
		errRespInternal(w, r, "list secrets failed", err)
		return
	}
	if list == nil {
		list = []store.SecretRecord{}
	}
	writeJSON(w, 200, list)
}

func (s *Server) handleSecretCreate(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	var req createSecretReq
	if err := readJSON(r, &req); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	if req.Name == "" || req.Value == "" {
		errResp(w, 400, "name and value required")
		return
	}
	// Encrypt the secret value before storing
	ciphertext, err := s.encryptSecret([]byte(req.Value))
	if err != nil {
		errResp(w, 500, "encryption failed")
		return
	}
	if err := s.store.SetSecret(r.Context(), user.ID, req.Name, ciphertext); err != nil {
		errRespInternal(w, r, "store secret failed", err)
		return
	}
	sr, _ := s.store.GetSecret(r.Context(), user.ID, req.Name)
	writeJSON(w, 201, sr)
}

// handleSecretDelete serves DELETE /secrets/{name...}; the bare /secrets/ path
// reaches it with an empty name.
func (s *Server) handleSecretDelete(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	name := r.PathValue("name")
	if name == "" {
		errResp(w, 400, "missing secret name")
		return
	}
	if err := s.store.DeleteSecret(r.Context(), user.ID, name); err != nil {
		if !writeClusterError(w, err) {
			errResp(w, 404, err.Error())
		}
		return
	}
	// A deleted secret takes its grants with it: re-creating the name later
	// must not quietly revive access granted to the old one.
	if err := s.store.DeleteSecretGrantsForSecret(r.Context(), user.ID, name); err != nil {
		slog.Warn("secret.grants_cleanup", "secret", name, "error", err)
	}
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// --- Images (v0.3) ---

func (s *Server) handleImageList(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	list, err := s.store.ListImages(r.Context(), user.ID)
	if err != nil {
		errRespInternal(w, r, "list images failed", err)
		return
	}
	if list == nil {
		list = []store.ImageRecord{}
	}
	writeJSON(w, 200, list)
}

func (s *Server) handleImageGet(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	img, err := s.lookupImage(r, user.ID, r.PathValue("name"))
	if err != nil {
		errResp(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, img)
}

func (s *Server) handleImageDelete(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	name := r.PathValue("name")
	unlock := s.lockImage(user.ID, name)
	defer unlock()
	img, err := s.lookupImage(r, user.ID, name)
	if err != nil {
		errResp(w, 404, err.Error())
		return
	}
	if s.forwarder != nil {
		if img.UserID != user.ID {
			errRespInternal(w, r, "delete image failed", fmt.Errorf("image %q not found: %w", name, store.ErrNotFound))
			return
		}
		// A different member may have since claimed the name; only the
		// registration we routed to this engine can be removed here.
		err = s.store.DeleteImageByID(r.Context(), img.ID)
	} else {
		err = s.store.DeleteImage(r.Context(), user.ID, name)
	}
	if err != nil {
		errRespInternal(w, r, "delete image failed", err)
		return
	}
	if img.FilePath != "" {
		if err := s.removeImageFiles(detached(r.Context()), img.FilePath); err != nil {
			errRespInternal(w, r, "delete image files failed", err)
			return
		}
	}
	slog.Info("image.deleted", "name", name, "user", user.Name)
	s.RecordEvent(store.Event{
		Type: "image.deleted", UserID: user.ID,
		Meta: map[string]any{"name": name},
	})
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// --- Snapshots (v0.3) ---

func (s *Server) handleSnapshotList(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	list, err := s.store.ListSnapshots(r.Context(), user.ID)
	if err != nil {
		errRespInternal(w, r, "list snapshots failed", err)
		return
	}
	if list == nil {
		list = []store.SnapshotRecord{}
	}
	writeJSON(w, 200, list)
}

func (s *Server) handleSnapshotGet(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	name := r.PathValue("name")
	snap, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.SnapshotRecord, error) {
		return s.store.GetSnapshot(ctx, user.ID, name)
	})
	if err != nil {
		errResp(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, snap)
}

func (s *Server) handleSnapshotDelete(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	name := r.PathValue("name")
	snap, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.SnapshotRecord, error) {
		return s.store.GetSnapshot(ctx, user.ID, name)
	})
	if err != nil {
		errResp(w, 404, err.Error())
		return
	}
	err = s.deleteSnapshot(r.Context(), snap)
	if errors.Is(err, engine.ErrSnapshotInUse) {
		errResp(w, 409, err.Error())
		return
	}
	if err != nil {
		errRespInternal(w, r, "delete snapshot failed", err)
		return
	}
	slog.Info("snapshot.deleted", "name", name, "user", user.Name)
	s.RecordEvent(store.Event{
		Type: "snapshot.deleted", UserID: user.ID,
		Meta: map[string]any{"name": name},
	})
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

func (s *Server) deleteSnapshot(ctx context.Context, snap *store.SnapshotRecord) error {
	var tracked bool
	if s.clusterBarrier != nil {
		members, err := s.store.ListMembers(ctx)
		if err != nil {
			return err
		}
		tracked, err = s.store.SnapshotCopiesAvailable(ctx)
		if err != nil {
			return err
		}
		remote := snap.Node != "" && snap.Node != s.nodeName
		for _, m := range members {
			remote = remote || m.Role == "member" && m.Name != s.nodeName
		}
		if remote {
			if !tracked {
				return &store.ClusterUpgradePending{Type: "snapshot.tombstone", Version: 1, Cause: errors.New("snapshot copy schema is not installed")}
			}
			return s.store.TombstoneSnapshot(ctx, snap.ID, false)
		}
	}

	// On one machine, an in-use refusal leaves the snapshot whole and a
	// successful delete releases the name before answering, as before.
	dir := s.localSnapshotDir(snap)
	removed, err := s.removeSnapshotFiles(ctx, dir)
	if err != nil {
		return err
	}
	if tracked {
		if !removed {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
		return s.store.TombstoneSnapshot(ctx, snap.ID, true)
	}
	if err := s.store.DeleteSnapshot(ctx, snap.UserID, snap.Name); err != nil {
		return err
	}
	if !removed {
		os.RemoveAll(dir)
	}
	return nil
}

// --- Tasks (v0.3) ---

func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	user := UserFromContext(r.Context())
	task, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.TaskRecord, error) {
		return s.store.GetTask(ctx, id)
	})
	if err != nil {
		errResp(w, 404, err.Error())
		return
	}
	if task.UserID != user.ID {
		errResp(w, 404, "not found")
		return
	}
	writeJSON(w, 200, task)
}

func (s *Server) handleTaskDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	user := UserFromContext(r.Context())
	task, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.TaskRecord, error) {
		return s.store.GetTask(ctx, id)
	})
	if err != nil {
		errResp(w, 404, err.Error())
		return
	}
	if task.UserID != user.ID {
		errResp(w, 404, "not found")
		return
	}
	// Cancel running task via context cancellation
	s.pullCancelMu.Lock()
	if cancelFn, ok := s.pullCancels[id]; ok {
		cancelFn()
		delete(s.pullCancels, id)
	}
	s.pullCancelMu.Unlock()
	s.store.FailTask(detached(r.Context()), id, "cancelled by user")
	writeJSON(w, 200, map[string]string{"status": "cancelled"})
}

type FileEngine interface {
	FileRead(ctx context.Context, id, path string, w io.Writer, opts ...agent.FileReadOpts) (int64, string, error)
	FileWrite(ctx context.Context, id, path, mode string, size int64, r io.Reader) error
	FileStat(ctx context.Context, id, path string) (*proto.FileInfo, error)
	FileList(ctx context.Context, id, path string) ([]proto.FileInfo, error)
}

// handleSandboxCheckpoint serves POST /sandboxes/{id}/checkpoint.
func (s *Server) handleSandboxCheckpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	user := UserFromContext(r.Context())
	sb := s.getUserSandbox(w, r, id)
	if sb == nil {
		return
	}

	var req struct {
		Name string `json:"name"`
		Type string `json:"type,omitempty"` // "memory" (default) | "filesystem"
	}
	if err := readJSON(r, &req); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	if req.Name == "" || !isValidName(req.Name) {
		errResp(w, 400, "valid name required")
		return
	}

	if msg := s.snapshotLimitError(r.Context(), user.ID); msg != "" {
		errRespCode(w, http.StatusTooManyRequests, codeQuotaExceeded, msg)
		return
	}

	snapDir := filepath.Join(s.dataDir, "snapshots", user.ID)
	os.MkdirAll(snapDir, 0700)

	var manifestIface any
	var err error
	if req.Type != "" {
		// Typed snapshot (memory|filesystem) — optional capability; FC implements
		// only the untyped Checkpoint below, so this 501s there.
		tc, ok := s.engine.(interface {
			CheckpointTyped(ctx context.Context, sandboxID, userID string, subnetIndex int, snapName, snapDir, snapType string) (any, error)
		})
		if !ok {
			errResp(w, 501, "engine does not support typed snapshots (--type)")
			return
		}
		manifestIface, err = tc.CheckpointTyped(r.Context(), sb.EngineID, user.ID, user.SubnetIndex, req.Name, snapDir, req.Type)
	} else {
		cp, ok := s.engine.(interface {
			Checkpoint(ctx context.Context, sandboxID, userID string, subnetIndex int, snapName, snapDir string) (any, error)
		})
		if !ok {
			errResp(w, 501, "engine does not support checkpoint")
			return
		}
		manifestIface, err = cp.Checkpoint(r.Context(), sb.EngineID, user.ID, user.SubnetIndex, req.Name, snapDir)
	}
	if err != nil {
		errRespInternal(w, r, "checkpoint failed", err)
		return
	}

	manifestJSON, _ := json.Marshal(manifestIface)
	snap, size := newSnapshotRecord(user.ID, req.Name, sb.ID, filepath.Join(snapDir, req.Name), manifestJSON)
	// What a resume can't read back from the engine's manifest, and the CA and
	// placeholders a memory snapshot's guest carries: the source may be gone
	// by the time anyone resumes. A filesystem snapshot cold-boots a fresh
	// guest, which has neither.
	snap.Source = store.SnapshotSource{Image: sb.Image, DiskSizeMB: sb.DiskSizeMB, HasInit: sb.HasInit}
	if req.Type != "filesystem" {
		sub, err := s.captureSubstitution(r.Context(), user.ID, sb.ID)
		if err != nil {
			errRespInternal(w, r, "read substitution state failed", err)
			return
		}
		snap.Substitution = sub
	}
	sizeMB := snap.SizeMB
	if err := s.recordLocalSnapshot(detached(r.Context()), snap, size); err != nil {
		if s.clusterBarrier != nil && errors.Is(err, store.ErrConflict) {
			if cleanupErr := s.deleteLocalSnapshotFiles(detached(r.Context()), s.localSnapshotDir(&snap)); cleanupErr != nil {
				slog.Warn("snapshot.checkpoint_cleanup_failed", "name", req.Name, "error", cleanupErr)
			}
			errResp(w, http.StatusConflict, fmt.Sprintf("snapshot %q already exists", req.Name))
			return
		}
		errRespInternal(w, r, "store snapshot record failed", err)
		return
	}

	slog.Info("snapshot.created", "name", req.Name, "sandbox", sb.ID,
		"user", user.Name, "size_mb", sizeMB)
	s.RecordEvent(store.Event{
		Type: "snapshot.created", UserID: user.ID, SandboxID: sb.ID,
		Meta: map[string]any{"name": req.Name, "sandbox": sb.ID, "size_mb": sizeMB},
	})
	writeJSON(w, 201, snap)
}

// --- Snapshot Resume ---

func (s *Server) handleSnapshotResume(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	snapName := r.PathValue("name")
	p := placementFrom(r.Context())

	var req struct {
		Name    string `json:"name"`     // new sandbox name
		KeepHot bool   `json:"keep_hot"` // never thermal-pause the resumed sandbox
	}
	if err := readPlacementJSON(r, &req); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	if req.Name != "" && !isValidName(req.Name) {
		errResp(w, 400, "invalid sandbox name")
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
	if pendingID != "" {
		req.Name = reserved.Name
	}

	// Load snapshot from store
	snap, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.SnapshotRecord, error) {
		return s.store.GetSnapshot(ctx, user.ID, snapName)
	})
	if err != nil {
		if !writeClusterError(w, err) {
			errResp(w, 404, err.Error())
		}
		return
	}

	// Parse manifest
	type manifest struct {
		Name        string `json:"name"`
		CreatedFrom string `json:"created_from"`
		UserID      string `json:"user_id"`
		SubnetIndex int    `json:"subnet_index"`
		// What the engine recorded of the VM it restores (krucible's names).
		Vcpus  uint8  `json:"vcpus"`
		MemMiB uint32 `json:"mem_mib"`
		Drives []struct {
			DriveID      string `json:"drive_id"`
			Role         string `json:"role"`
			SnapshotFile string `json:"snapshot_file"`
			Name         string `json:"name"`
			ReadOnly     bool   `json:"read_only"`
			Mount        string `json:"mount"`
		} `json:"drives"`
		Network struct {
			GuestMAC string `json:"guest_mac"`
			GuestIP  string `json:"guest_ip"`
		} `json:"network"`
		AgentToken string `json:"agent_token"`
		// krucible: "memory" (default) restores the guest's RAM, trust store
		// included; "filesystem" cold-boots a fresh guest from the disk.
		Type      string          `json:"type"`
		NetPolicy json.RawMessage `json:"net_policy"`
	}
	var m manifest
	if err := json.Unmarshal([]byte(snap.ManifestJSON), &m); err != nil {
		errRespInternal(w, r, "parse snapshot manifest failed", err)
		return
	}

	if !s.checkSandboxQuota(w, r, user) {
		return
	}
	// A snapshot can hold a bigger VM than the caps allow (imported from a
	// host with other limits, or the caps came down since): resume is held to
	// them like create.
	if !checkSandboxSize(w, user, float64(m.Vcpus), int(m.MemMiB)) {
		return
	}

	type snapshotResumer interface {
		ResumeFromManifestJSON(ctx context.Context, snapDir string, manifestJSON []byte, newName, ownerUserID string) (engine.SandboxInfo, error)
	}

	var sr snapshotResumer
	checkLocal := func() bool {
		var ok bool
		if sr, ok = s.engine.(snapshotResumer); !ok {
			errResp(w, 501, "engine does not support snapshot resume")
			return false
		}
		return true
	}
	if p == nil && !checkLocal() {
		return
	}

	snapDir := s.localSnapshotDir(snap)

	sandboxName := req.Name
	if sandboxName == "" {
		sandboxName = snapName + "-" + genID()[:6]
	}

	sbID, engineID := reserved.ID, reserved.EngineID
	if sbID == "" {
		sbID, engineID = genID(), genID()
	}
	sb := store.Sandbox{
		ID: sbID, Name: sandboxName, EngineID: engineID, CreatedBy: user.ID, Node: s.nodeName,
		KeepHot: req.KeepHot, CPUs: float64(m.Vcpus), MemoryMB: int(m.MemMiB),
	}
	memory := m.Type != "filesystem"
	if memory && len(m.NetPolicy) > 0 && string(m.NetPolicy) != "null" {
		sb.NetPolicy = m.NetPolicy
	}
	var constraints store.PlacementConstraints
	if p != nil {
		nodes, err := s.store.ReadyCopyNodes(r.Context(), snap.ID)
		if err != nil {
			errRespInternal(w, r, "read snapshot placement failed", err)
			return
		}
		for i, node := range nodes {
			nodes[i] = p.owner(node)
		}
		if nodes == nil {
			nodes = []string{} // a tracked snapshot without a ready copy cannot run
		}
		constraints.ReadyCopyNodes = nodes
	}
	if !s.placeSandbox(w, r, &sb, constraints, false, checkLocal) {
		return
	}
	pendingID = sbID

	bootCtx := engine.WithReservedEngineID(r.Context(), sb.EngineID)
	info, err = sr.ResumeFromManifestJSON(bootCtx, snapDir, []byte(snap.ManifestJSON), sandboxName, user.ID)
	if err != nil {
		if errors.Is(err, engine.ErrGuestReseedFailed) {
			s.RecordEvent(store.Event{
				Type: "guest.reseed_failed", UserID: user.ID, SandboxID: snap.SourceSandbox,
				Meta: map[string]any{"operation": "snapshot_restore", "snapshot": snapName, "new_sandbox": sandboxName, "error": err.Error()},
			})
		}
		errRespInternal(w, r, "resume snapshot failed", err)
		return
	}

	// What the new sandbox is told about its source, and where that came from:
	// the snapshot's own record or, for one taken before snapshots recorded
	// their source, the live source (if it still exists). Never both.
	source, sub, inheritedFrom := snap.Source, snap.Substitution, "snapshot:"+snapName
	if snap.SourceRecordedAt == nil {
		source, sub = s.liveSnapshotSource(r.Context(), user.ID, snap.SourceSandbox)
		inheritedFrom = "sandbox:" + snap.SourceSandbox
	}

	// The restored disk carries the image, size and boot config of the source.
	sb.EngineID, sb.Status, sb.IP = info.EngineID, info.Status, info.IP
	sb.EngineMeta = json.RawMessage("{}")
	sb.DiskSizeMB, sb.Image, sb.HasInit = source.DiskSizeMB, source.Image, source.HasInit

	// Create volume_attachments for volumes in the snapshot manifest.
	for _, d := range m.Drives {
		if d.Role != "volume" || d.Name == "" {
			continue
		}
		vol, err := s.store.GetPersistentVolume(r.Context(), user.ID, d.Name)
		if err != nil {
			slog.Warn("snapshot resume: volume not found in store",
				"volume", d.Name, "sandbox", sbID)
			continue
		}
		// The snapshot carries its own frozen disk. A replica can restore
		// that disk but cannot claim an attachment to a foreign live volume.
		if p != nil && p.owner(vol.Node) != sb.Node {
			continue
		}
		mount := d.Mount
		if mount == "" {
			mount = "/vol-" + d.Name
		}
		if err := s.attachPersistentVolume(
			r.Context(), user.ID, d.Name, sbID, mount, d.ReadOnly,
		); err != nil {
			slog.Warn("snapshot resume: attach volume failed",
				"volume", d.Name, "sandbox", sbID, "error", err)
		}
	}

	if err := s.store.CommitSandbox(detached(r.Context()), &sb); err != nil {
		errRespInternal(w, r, "store sandbox failed", err)
		return
	}
	pendingID = ""
	var grants []store.SecretGrant
	if memory {
		// The restored guest trusts its source's CA and holds its placeholders.
		grants = s.inheritSubstitution(r.Context(), user.ID, sb, inheritedFrom, sub)
	}

	slog.Info("snapshot.resumed", "snapshot", snapName, "sandbox_id", sbID,
		"name", sandboxName, "user", user.Name)
	s.RecordEvent(store.Event{
		Type: "snapshot.resumed", UserID: user.ID, SandboxID: sbID,
		Meta: map[string]any{"name": snapName, "new_sandbox": sandboxName, "keep_hot": req.KeepHot},
	})
	if info.GuestReseedUnsupported {
		s.RecordEvent(store.Event{
			Type: "guest.reseed_unsupported", UserID: user.ID, SandboxID: sbID,
			Meta: map[string]any{"operation": "snapshot_restore", "snapshot": snapName},
		})
	}
	writeJSON(w, 201, createdSandbox{Sandbox: sb, SecretGrants: s.announceGrants(grants, sb.Name, inheritedFrom)})
}

// --- Image Pull (async) ---

func (s *Server) handleImagePull(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	var req struct {
		Ref  string `json:"ref"`            // e.g. "python:3.12"
		Name string `json:"name"`           // e.g. "python-3.12"
		Auth string `json:"auth,omitempty"` // "user:token"
	}
	if err := readJSON(r, &req); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	if req.Ref == "" || req.Name == "" {
		errResp(w, 400, "ref and name required")
		return
	}
	if !isValidName(req.Name) {
		errResp(w, 400, "invalid image name")
		return
	}

	// Check if image already exists with same digest (no-op pull detection).
	// If the user already has an image with this name from the same OCI ref,
	// and we can verify the digest hasn't changed, skip the pull.
	if existing, err := s.store.GetImage(r.Context(), user.ID, req.Name); err == nil {
		if existing.Source == "oci:"+req.Ref && existing.OCIDigest != "" {
			// Image exists from same source. Return success without re-pulling.
			writeJSON(w, 200, map[string]any{
				"status": "exists",
				"image":  req.Name,
				"digest": existing.OCIDigest,
			})
			return
		}
		errResp(w, 409, fmt.Sprintf("image %q already exists — delete first", req.Name))
		return
	}

	if !s.loharAvailable(w) {
		return
	}

	taskID := genID()
	task := store.TaskRecord{
		ID: taskID, UserID: user.ID, Type: "image_pull",
		Status: "running", CreatedAt: time.Now(),
	}
	s.store.CreateTask(r.Context(), task)

	// Store cancellation context so DELETE /tasks/:id can cancel it
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	s.pullCancelMu.Lock()
	s.pullCancels[taskID] = cancel
	s.pullCancelMu.Unlock()

	loharPath := s.loharPath
	outputDir := filepath.Join(s.dataDir, "images", user.ID)
	outputPath := filepath.Join(outputDir, req.Name+".ext4")

	// Run in background goroutine
	goSafe("image pull", func() {
		defer cancel()
		defer func() {
			s.pullCancelMu.Lock()
			delete(s.pullCancels, taskID)
			s.pullCancelMu.Unlock()
		}()
		staging, err := imageStage(outputDir)
		if err != nil {
			s.store.FailTask(detached(ctx), taskID, "create image stage: "+err.Error())
			return
		}
		defer s.removeImageFiles(context.Background(), staging)

		var ociOpts []oci.Option
		ociOpts = append(ociOpts, oci.WithProgress(func(msg string) {
			s.store.UpdateTaskProgress(ctx, taskID, msg)
		}))
		if req.Auth != "" {
			parts := strings.SplitN(req.Auth, ":", 2)
			if len(parts) == 2 {
				ociOpts = append(ociOpts, oci.WithAuth(parts[0], parts[1]))
			}
		}

		config, err := oci.PullAndConvert(ctx, req.Ref, staging, loharPath, ociOpts...)
		if err != nil {
			s.store.FailTask(detached(ctx), taskID, err.Error())
			slog.Error("image pull failed", "ref", req.Ref, "user", user.ID, "error", err)
			s.RecordEvent(store.Event{
				Type: "image.pull_failed", UserID: user.ID,
				Meta: map[string]any{"ref": req.Ref, "error": err.Error()},
			})
			return
		}

		configJSON, _ := json.Marshal(config)
		sizeMB := int(config.TotalSize / 1024 / 1024)

		img := store.ImageRecord{
			ID: genID(), UserID: user.ID, Name: req.Name, Node: s.nodeName,
			Source:        "oci:" + req.Ref,
			FilePath:      outputPath,
			SizeMB:        sizeMB,
			OCIDigest:     config.Digest,
			OCIConfigJSON: string(configJSON),
			CreatedAt:     time.Now(),
		}
		if err := s.registerImage(ctx, img, staging, true); err != nil {
			s.store.FailTask(detached(ctx), taskID, "register image: "+err.Error())
			return
		}

		resultJSON, _ := json.Marshal(map[string]any{
			"image": req.Name, "size_mb": sizeMB, "source": req.Ref,
		})
		s.store.CompleteTask(detached(ctx), taskID, string(resultJSON))
		slog.Info("image.pulled", "ref", req.Ref, "name", req.Name,
			"user", user.Name, "size_mb", sizeMB, "digest", config.Digest)
		s.RecordEvent(store.Event{
			Type: "image.pulled", UserID: user.ID,
			Meta: map[string]any{"ref": req.Ref, "name": req.Name, "size_mb": sizeMB, "digest": config.Digest},
		})
	})

	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"task_id": taskID, "status": "running"})
}

// --- Import Image (tarball → ext4) ---

func (s *Server) handleImageImport(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())

	name := r.URL.Query().Get("name")
	if name == "" || !isValidName(name) {
		errResp(w, 400, "valid name required")
		return
	}
	if !s.loharAvailable(w) {
		return
	}

	if _, err := s.store.GetImage(r.Context(), user.ID, name); err == nil {
		errResp(w, 409, fmt.Sprintf("image %q already exists \u2014 delete first", name))
		return
	}

	// Write streamed tarball to temp file (don't hold multi-GB in memory)
	tmpFile, err := os.CreateTemp("", "bhatti-import-*.tar")
	if err != nil {
		errRespInternal(w, r, "create temp file", err)
		return
	}
	defer os.Remove(tmpFile.Name())

	limited := io.LimitReader(r.Body, 10<<30) // 10GB cap
	if _, err := io.Copy(tmpFile, limited); err != nil {
		tmpFile.Close()
		errRespInternal(w, r, "receive tarball", err)
		return
	}
	tmpFile.Close()

	loharPath := s.loharPath
	outputDir := filepath.Join(s.dataDir, "images", user.ID)
	outputPath := filepath.Join(outputDir, name+".ext4")
	staging, err := imageStage(outputDir)
	if err != nil {
		errRespInternal(w, r, "create image stage", err)
		return
	}
	defer s.removeImageFiles(context.Background(), staging)

	config, err := oci.ImportFromTarball(r.Context(), tmpFile.Name(), staging, loharPath)
	if err != nil {
		errResp(w, 400, "import failed: "+err.Error())
		return
	}

	configJSON, _ := json.Marshal(config)
	sizeMB := int(config.TotalSize / 1024 / 1024)

	img := store.ImageRecord{
		ID: genID(), UserID: user.ID, Name: name, Node: s.nodeName,
		Source:        "import:" + name,
		FilePath:      outputPath,
		SizeMB:        sizeMB,
		OCIConfigJSON: string(configJSON),
		CreatedAt:     time.Now(),
	}
	if err := s.registerImage(r.Context(), img, staging, true); err != nil {
		errRespInternal(w, r, "register image", err)
		return
	}

	slog.Info("image.imported", "name", name, "user", user.Name, "size_mb", sizeMB)
	s.RecordEvent(store.Event{
		Type: "image.imported", UserID: user.ID,
		Meta: map[string]any{"name": name, "size_mb": sizeMB},
	})
	writeJSON(w, 201, map[string]any{"name": name, "size_mb": sizeMB})
}

// loharAvailable answers 501 when the guest agent that image pull/import write
// into converted images isn't installed, instead of failing deep in a
// background task.
func (s *Server) loharAvailable(w http.ResponseWriter) bool {
	if s.loharPath != "" {
		if fi, err := os.Stat(s.loharPath); err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	errResp(w, 501, fmt.Sprintf("image pull/import needs the guest agent (lohar) at %q, which this install doesn't have; reinstall the runtime bundle", s.loharPath))
	return false
}

// --- Save Image (sandbox rootfs → image) ---

func (s *Server) handleSandboxSaveImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	user := UserFromContext(r.Context())
	sb := s.getUserSandbox(w, r, id)
	if sb == nil {
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		errResp(w, 400, "invalid json: "+err.Error())
		return
	}
	if req.Name == "" || !isValidName(req.Name) {
		errResp(w, 400, "valid name required")
		return
	}

	// Check if image already exists
	if _, err := s.store.GetImage(r.Context(), user.ID, req.Name); err == nil {
		errResp(w, 409, fmt.Sprintf("image %q already exists — delete first", req.Name))
		return
	}

	// Type assertion for SaveImage capability
	type imageSaver interface {
		SaveImage(ctx context.Context, sandboxID, destPath string) error
	}
	saver, ok := s.engine.(imageSaver)
	if !ok {
		errResp(w, 501, "engine does not support save-image")
		return
	}

	outputDir := filepath.Join(s.dataDir, "images", user.ID)
	outputPath := filepath.Join(outputDir, req.Name+".ext4")
	staging, err := imageStage(outputDir)
	if err != nil {
		errRespInternal(w, r, "create image stage", err)
		return
	}
	defer s.removeImageFiles(context.Background(), staging)

	if err := saver.SaveImage(r.Context(), sb.EngineID, staging); err != nil {
		errRespInternal(w, r, "save image failed", err)
		return
	}

	var sizeMB int
	if fi, err := os.Stat(staging); err == nil {
		sizeMB = int(fi.Size() / 1024 / 1024)
	}

	img := store.ImageRecord{
		ID: genID(), UserID: user.ID, Name: req.Name, Node: s.nodeName,
		Source:   "saved:" + sb.ID,
		FilePath: outputPath, SizeMB: sizeMB,
		CreatedAt: time.Now(),
	}
	if err := s.registerImage(r.Context(), img, staging, false); err != nil {
		errRespInternal(w, r, "register image", err)
		return
	}

	slog.Info("image.saved", "name", req.Name, "source_sandbox", sb.ID,
		"user", user.Name, "size_mb", sizeMB)
	s.RecordEvent(store.Event{
		Type: "image.saved", UserID: user.ID, SandboxID: sb.ID,
		Meta: map[string]any{"name": req.Name, "source_sandbox": sb.ID, "size_mb": sizeMB},
	})
	writeJSON(w, 201, img)
}

// errRespInternal logs the real error and returns a generic message with request ID.
// Used for 500 errors to avoid leaking internal paths, IPs, or system details.
// An engine.ErrNotSupported is the caller asking for something this engine
// can't do, so it's a 501 carrying the engine's (deliberately user-facing) message.
// An outdated guest agent, an owner network with no free address, or a
// snapshot name already taken is a client-actionable conflict (recreate,
// destroy sandboxes, pick another name), distinct from an unavailable
// capability probe or a broken engine.
func errRespInternal(w http.ResponseWriter, r *http.Request, logMsg string, err error) {
	if writeClusterError(w, err) {
		return
	}
	if errors.Is(err, engine.ErrGuestAgentOutdated) || errors.Is(err, engine.ErrNetworkFull) || errors.Is(err, engine.ErrSnapshotExists) {
		errResp(w, 409, err.Error())
		return
	}
	if errors.Is(err, engine.ErrNotSupported) {
		errResp(w, 501, err.Error())
		return
	}
	reqID := RequestIDFromContext(r.Context())
	slog.Error(logMsg, "request_id", reqID, "error", err)
	writeJSON(w, 500, map[string]string{
		"error":      "internal error",
		"request_id": reqID,
	})
}

// encryptSecret encrypts a plaintext secret using the age key in dataDir.
func (s *Server) encryptSecret(plaintext []byte) ([]byte, error) {
	if s.dataDir == "" {
		// No dataDir configured (e.g., tests) — store plaintext
		return plaintext, nil
	}
	keyPath := filepath.Join(s.dataDir, "age.key")
	_, recipient, err := secrets.EnsureKey(keyPath)
	if err != nil {
		return nil, fmt.Errorf("load age key: %w", err)
	}
	return secrets.Encrypt(plaintext, recipient)
}

// decryptSecret decrypts a ciphertext secret using the age key in dataDir.
func (s *Server) decryptSecret(ciphertext []byte) ([]byte, error) {
	if s.dataDir == "" {
		// No dataDir configured (e.g., tests) — data is plaintext
		return ciphertext, nil
	}
	keyPath := filepath.Join(s.dataDir, "age.key")
	identity, _, err := secrets.EnsureKey(keyPath)
	if err != nil {
		return nil, fmt.Errorf("load age key: %w", err)
	}
	return secrets.Decrypt(ciphertext, identity)
}

// --- Publish Handlers ---
