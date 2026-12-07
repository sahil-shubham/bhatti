package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/store"
)

// Keep the old quota response ahead of validation and idempotent lookup when
// the user was already at the limit. Only the reservation decides whether a
// new sandbox can actually be admitted, counting boots in progress too.
func (s *Server) checkSandboxQuota(w http.ResponseWriter, r *http.Request, user *store.User) bool {
	count, err := s.store.CountUserCommittedSandboxes(r.Context(), user.ID)
	if err != nil {
		errRespInternal(w, r, "count sandboxes failed", err)
		return false
	}
	if count >= user.MaxSandboxes {
		quota := &store.SandboxQuotaExceeded{Count: count, Max: user.MaxSandboxes}
		writeQuotaExceeded(w, quota)
		return false
	}
	return true
}

func existingSandboxResponse(w http.ResponseWriter, sb *store.Sandbox) {
	w.Header().Set("X-Bhatti-Existing", "true")
	writeJSON(w, http.StatusOK, sb)
}

const reservationLease = 15 * time.Minute

type placementContextKey struct{}

type placementRequest struct {
	members                []store.Member
	self, target, original string
	body                   []byte
	reservationID          string
	reservation            store.Reservation
}

func placementFrom(ctx context.Context) *placementRequest {
	p, _ := ctx.Value(placementContextKey{}).(*placementRequest)
	return p
}

func (p *placementRequest) owner(node string) string {
	if node == "" {
		return p.original
	}
	return node
}

func (p *placementRequest) supportsIngressReservation(nodes []string) bool {
	// Raft may choose any candidate, even one that looked full at ingress.
	// Let the owner reserve if the choice could land on a legacy target,
	// rather than excluding that target and biasing placement by version.
	for _, m := range p.members {
		if m.Name != p.self && !m.SupportsFeature(store.FeaturePlaceReservation, 1) && slices.Contains(nodes, m.Name) {
			return false
		}
	}
	return true
}

// withPlacement lets the normal limiter run in single-member mode and spend
// the placed route's budget only on the member that actually handles it.
func (s *Server) withPlacement(w http.ResponseWriter, r *http.Request) (*http.Request, bool, bool) {
	self, target := s.forwarder.Self(), r.Header.Get(headerPlace)
	if (target != "" || r.Header.Get(headerForwardedBy) != "") && target != self {
		writeMisdirected(w, r)
		return r, false, false
	}
	members, err := s.store.ListMembers(r.Context())
	if err != nil {
		errRespInternal(w, r, "read placement members failed", err)
		return r, false, false
	}
	serving := 0
	for _, m := range members {
		if m.Role == "member" {
			serving++
		}
	}
	if serving < 2 && target == "" {
		return r, false, true
	}
	p := &placementRequest{members: members, self: self, target: target, original: store.OriginalMember(members)}
	// A target marker can only reach here from the authenticated member listener.
	if target != "" {
		p.reservationID = r.Header.Get(headerReservation)
	}
	return r.WithContext(context.WithValue(r.Context(), placementContextKey{}, p)), true, true
}

func readPlacementJSON(r *http.Request, v any) error {
	p := placementFrom(r.Context())
	if p == nil || p.target != "" {
		return readJSON(r, v)
	}
	// Replays must preserve the caller's JSON, not a handler's mutated spec.
	defer r.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		return err
	}
	p.body = body
	return json.NewDecoder(bytes.NewReader(body)).Decode(v)
}

func (s *Server) acceptPlacementReservation(w http.ResponseWriter, r *http.Request, name string) (store.Reservation, bool) {
	p := placementFrom(r.Context())
	if p == nil || p.reservationID == "" {
		return store.Reservation{}, true
	}
	userID := UserFromContext(r.Context()).ID
	res, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (store.Reservation, error) {
		return s.store.GetSandboxReservation(ctx, p.reservationID, p.self, userID)
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		errRespInternal(w, r, "read forwarded reservation failed", err)
		return store.Reservation{}, false
	}
	// An unnamed request gets its generated name from the reservation.
	if err != nil || (name != "" && res.Name != name) {
		writeMisdirected(w, r)
		return store.Reservation{}, false
	}
	p.reservation = res
	return res, true
}

func (s *Server) placeSandbox(w http.ResponseWriter, r *http.Request, sb *store.Sandbox, c store.PlacementConstraints,
	returnExisting bool, checkLocal func() bool,
) bool {
	res := store.Reservation{
		ID: sb.ID, UserID: sb.CreatedBy, Name: sb.Name, Node: sb.Node, EngineID: sb.EngineID,
		CPUs: sb.CPUs, MemoryMB: sb.MemoryMB, MaxSandboxes: UserFromContext(r.Context()).MaxSandboxes,
		MaxVCPUs: s.admission.VCPUs, MaxMemoryMB: s.admission.MemoryMB,
	}
	p := placementFrom(r.Context())
	if p == nil {
		err := s.reserveOrWait(r.Context(), res)
		if err != nil {
			s.writeReservationError(w, r, sb, returnExisting, err)
		}
		return err == nil
	}

	ctx := r.Context()
	res.Node, sb.Node = p.self, p.self
	res.Lease = reservationLease
	c.CPUs, c.MemoryMB = sb.CPUs, sb.MemoryMB
	var policy struct {
		Siblings string `json:"siblings"`
	}
	if json.Unmarshal(sb.NetPolicy, &policy) == nil && policy.Siblings == "allow" {
		res.SiblingNetwork = true
		nodes, err := s.store.SiblingSandboxNodes(ctx, sb.CreatedBy)
		if err != nil {
			errRespInternal(w, r, "read sibling placement failed", err)
			return false
		}
		for i, node := range nodes {
			nodes[i] = p.owner(node)
		}
		c.SiblingNodes = nodes
	}

	allowLocal := func() bool {
		return s.allowRequest(w, r) && (checkLocal == nil || checkLocal())
	}

	for retried := false; ; retried = true {
		nodes, fitting, err := s.placementCandidates(ctx, p, c)
		if errors.Is(err, store.ErrVolumesOnDifferentNodes) {
			errRespCode(w, http.StatusConflict, "volumes_on_different_nodes", err.Error())
			return false
		}
		if err != nil {
			errRespInternal(w, r, "place sandbox failed", err)
			return false
		}
		if p.reservationID != "" {
			// The commit already spent capacity. Recheck local constraints
			// and use the admitted size rather than reserving a second row.
			if len(nodes) == 0 || sb.ID != p.reservation.ID || sb.CPUs != p.reservation.CPUs || sb.MemoryMB != p.reservation.MemoryMB {
				writeMisdirected(w, r)
				return false
			}
			return allowLocal()
		}
		for p.target == "" && len(nodes) > 0 && p.supportsIngressReservation(nodes) {
			var chosen string
			var supported bool
			_, err := s.waitForReservation(ctx, func(ctx context.Context) error {
				var reserveErr error
				chosen, supported, reserveErr = s.store.ReserveSandboxWithPlacement(ctx, res, nodes)
				return reserveErr
			})
			if err != nil {
				s.writeReservationError(w, r, sb, returnExisting, err)
				return false
			}
			if !supported {
				break // A mixed-version cluster still places with target-side v2 reservations.
			}
			if chosen == p.self {
				if !allowLocal() {
					s.releaseSandbox(ctx, res.ID, "")
					return false
				}
				return true
			}
			if s.forwardPlacement(w, r, p.body, chosen, res.ID) {
				return false
			}
			// No bytes reached the member. Releasing before the next proposal
			// avoids both a duplicate boot and holding capacity on a failed dial.
			if err := s.store.ReleaseSandbox(detached(ctx), res.ID); err != nil {
				errRespInternal(w, r, "release undelivered placement failed", err)
				return false
			}
			i := slices.Index(nodes, chosen)
			nodes = slices.Delete(nodes, i, i+1)
			if i < fitting {
				fitting--
			}
			if len(nodes) == 0 {
				writeCapacityUnavailable(w)
				return false
			}
		}
		nodes = nodes[:fitting]
		for _, node := range nodes {
			if node != p.self {
				if s.forwardPlacement(w, r, p.body, node, "") {
					return false
				}
				continue
			}
			if !allowLocal() {
				return false
			}
			err = s.reserveOrWait(ctx, res)
			if err == nil {
				return true
			}
			var capacity *store.SandboxCapacityUnavailable
			if !errors.As(err, &capacity) {
				s.writeReservationError(w, r, sb, returnExisting, err)
				return false
			}
		}

		// Full nodes must not mask a quota refusal or a retry of the same
		// name. If an in-flight winner failed, it may also have freed room.
		waited, err := s.waitForReservation(ctx, func(ctx context.Context) error {
			return s.store.CheckSandboxReservation(ctx, res)
		})
		if err != nil {
			s.writeReservationError(w, r, sb, returnExisting, err)
			return false
		}
		if !waited || retried || len(nodes) != 0 {
			writeCapacityUnavailable(w)
			return false
		}
	}
}

func (s *Server) placementCandidates(ctx context.Context, p *placementRequest, c store.PlacementConstraints) ([]string, int, error) {
	if p.target != "" {
		// Forwarded requests can only run locally. A committed reservation
		// needs the hard constraints; v2 also checks local member eligibility.
		for i, m := range p.members {
			if m.Name == p.self {
				return store.PlacementOrder(p.members[i:i+1], nil, c)
			}
		}
		return store.PlacementOrder(nil, nil, c)
	}
	// A burst of creates reads the same load before any of its reservations
	// commits, so every request picked the same least-loaded member. Choices
	// are made one at a time and counted until the replica can show them.
	s.placing.mu.Lock()
	defer s.placing.mu.Unlock()
	load, err := s.store.NodeLoad(ctx)
	if err != nil {
		return nil, 0, err
	}
	now := time.Now()
	c.InFlight = s.placing.load(now)
	nodes, fitting, err := store.PlacementOrder(p.members, load, c)
	if err == nil && fitting > 0 {
		s.placing.record(nodes[0], c.CPUs, c.MemoryMB, now)
	}
	return nodes, fitting, err
}

// inflightPlacements remembers this ingress's recent placement choices. A
// choice is visible in NodeLoad once its reservation commits, normally within
// milliseconds; until it expires it may be counted twice, which only makes
// the next choice slightly more even.
type inflightPlacements struct {
	mu      sync.Mutex
	entries []inflightPlacement
}

type inflightPlacement struct {
	node     string
	cpus     float64
	memoryMB int
	at       time.Time
}

const inflightPlacementTTL = 3 * time.Second

func (f *inflightPlacements) load(now time.Time) map[string]store.NodeLoad {
	var load map[string]store.NodeLoad
	live := f.entries[:0]
	for _, e := range f.entries {
		if now.Sub(e.at) >= inflightPlacementTTL {
			continue
		}
		live = append(live, e)
		if load == nil {
			load = make(map[string]store.NodeLoad)
		}
		l := load[e.node]
		l.VCPUs += max(e.cpus, 1)
		l.MemoryMB += e.memoryMB
		load[e.node] = l
	}
	f.entries = live
	return load
}

func (f *inflightPlacements) record(node string, cpus float64, memoryMB int, now time.Time) {
	f.entries = append(f.entries, inflightPlacement{node: node, cpus: cpus, memoryMB: memoryMB, at: now})
}

func (s *Server) writeReservationError(w http.ResponseWriter, r *http.Request, sb *store.Sandbox, returnExisting bool, err error) {
	var quota *store.SandboxQuotaExceeded
	var capacity *store.SandboxCapacityUnavailable
	var conflict *store.SandboxNameConflict
	switch {
	case errors.As(err, &quota):
		writeQuotaExceeded(w, quota)
	case errors.As(err, &capacity):
		writeCapacityUnavailable(w)
	case returnExisting && errors.As(err, &conflict):
		existing, lookupErr := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.Sandbox, error) {
			return s.store.GetActiveSandboxByName(ctx, sb.CreatedBy, sb.Name)
		})
		if lookupErr == nil {
			existingSandboxResponse(w, existing)
		} else {
			errRespInternal(w, r, "store sandbox failed", lookupErr)
		}
	default:
		// Snapshot resume never returned the winner: a duplicate used to
		// fail its insert and reply with the standard internal-error body.
		errRespInternal(w, r, "store sandbox failed", err)
	}
}

func writeQuotaExceeded(w http.ResponseWriter, err *store.SandboxQuotaExceeded) {
	w.Header().Set("Retry-After", "5")
	errRespCode(w, http.StatusTooManyRequests, codeQuotaExceeded, err.Error())
}

func writeCapacityUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	errRespCode(w, http.StatusServiceUnavailable, codeCapacityUnavailable, (&store.SandboxCapacityUnavailable{}).Error())
}

// A committed placement can only be retried after a proven dial failure. The
// legacy path can also proceed after the target explicitly refuses to reserve.
func (s *Server) forwardPlacement(w http.ResponseWriter, r *http.Request, body []byte, node, reservationID string) bool {
	p := placementFrom(r.Context())
	i := slices.IndexFunc(p.members, func(m store.Member) bool { return m.Name == node })
	tagged := i >= 0 && p.members[i].SupportsFeature(store.FeatureForwardAPI, 1)
	out := r.Clone(r.Context())
	out.Header.Set(headerPlace, node)
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.GetBody = nil
	out.ContentLength = int64(len(body))
	if reservationID != "" {
		out.Header.Set(headerReservation, reservationID)
		return s.forwardAPI(w, out, node, tagged) == nil
	}
	reply := placementReply{dst: w, headers: make(http.Header)}
	if err := s.forwardAPI(&reply, out, node, tagged); err != nil {
		return false
	}
	if reply.status == http.StatusServiceUnavailable {
		var e struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(reply.body.Bytes(), &e) == nil && e.Code == codeCapacityUnavailable {
			return false
		}
		reply.sendHeader(reply.status)
		_, _ = w.Write(reply.body.Bytes())
	}
	return true
}

// These routes return JSON, but the proxy can still flush an unknown-length
// response. Keep a 503 private until we know whether it allows another try.
type placementReply struct {
	dst     http.ResponseWriter
	headers http.Header
	status  int
	body    bytes.Buffer
}

func (w *placementReply) Header() http.Header { return w.headers }

func (w *placementReply) sendHeader(status int) {
	for k, v := range w.headers {
		w.dst.Header()[k] = v
	}
	w.dst.WriteHeader(status)
}

func (w *placementReply) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.status = status
	}
	if status != http.StatusServiceUnavailable {
		w.sendHeader(status)
	}
}

func (w *placementReply) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.status == http.StatusServiceUnavailable {
		return w.body.Write(b)
	}
	return w.dst.Write(b)
}

func (w *placementReply) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.status != http.StatusServiceUnavailable {
		_ = http.NewResponseController(w.dst).Flush()
	}
}

func (s *Server) reserveOrWait(ctx context.Context, res store.Reservation) error {
	_, err := s.waitForReservation(ctx, func(ctx context.Context) error {
		return s.store.ReserveSandbox(ctx, res)
	})
	return err
}

func (s *Server) waitForReservation(ctx context.Context, attempt func(context.Context) error) (waited bool, err error) {
	var conflict *store.SandboxNameConflict
	err = attempt(ctx)
	if !errors.As(err, &conflict) || !conflict.Creating {
		return false, err
	}

	// A failed winner releases the name so the next request can try it.
	// The timeout bounds the entire wait, including successive winners.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-ticker.C:
		}
		pending, err := s.store.SandboxReservationPending(ctx, conflict.ID)
		if err != nil {
			return true, err
		}
		if pending {
			continue
		}
		err = attempt(ctx)
		if !errors.As(err, &conflict) || !conflict.Creating {
			return true, err
		}
	}
}

func (s *Server) releaseSandbox(ctx context.Context, id, liveEngineID string) {
	ctx = detached(ctx)
	if liveEngineID != "" {
		if err := s.engine.Destroy(ctx, liveEngineID); err != nil {
			// Keep the reservation for startup recovery. Its disks are not
			// safe to reattach while the failed boot's VM may still use them.
			slog.Error("sandbox.reservation.destroy_failed", "sandbox_id", id, "engine_id", liveEngineID, "error", err)
			return
		}
	}
	if err := s.store.ReleaseSandbox(ctx, id); err != nil {
		slog.Error("sandbox.reservation.release_failed", "sandbox_id", id, "error", err)
	}
}

// RecoverSandboxReservations runs after engine adoption, before normal
// reconciliation or serving. An adopted VM without a committed row belongs
// to a failed request, not to an existing sandbox to be brought back up.
func (s *Server) RecoverSandboxReservations(ctx context.Context) error {
	pending, err := s.store.ListNodeCreatingSandboxes(ctx, s.nodeName)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	known, err := s.engine.List(ctx)
	if err != nil {
		return fmt.Errorf("list adopted VMs: %w", err)
	}
	vmIDs := make(map[string]struct{}, len(known))
	for _, vm := range known {
		vmIDs[vm.EngineID] = struct{}{}
	}
	for _, sb := range pending {
		if _, exists := vmIDs[sb.EngineID]; exists {
			if err := s.engine.Destroy(ctx, sb.EngineID); err != nil {
				return fmt.Errorf("destroy uncommitted VM %q: %w", sb.EngineID, err)
			}
		}
		if err := s.store.ReleaseSandbox(ctx, sb.ID); err != nil {
			return fmt.Errorf("release sandbox reservation %q: %w", sb.ID, err)
		}
	}
	return nil
}
