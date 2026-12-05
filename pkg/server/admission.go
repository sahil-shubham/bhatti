package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
		errRespCode(w, http.StatusTooManyRequests, codeQuotaExceeded, quota.Error())
		return false
	}
	return true
}

func existingSandboxResponse(w http.ResponseWriter, sb *store.Sandbox) {
	w.Header().Set("X-Bhatti-Existing", "true")
	writeJSON(w, http.StatusOK, sb)
}

func (s *Server) reserveSandbox(w http.ResponseWriter, r *http.Request, sb *store.Sandbox, returnExisting bool) bool {
	res := store.Reservation{
		ID: sb.ID, UserID: sb.CreatedBy, Name: sb.Name, Node: s.nodeName, EngineID: sb.EngineID,
		CPUs: sb.CPUs, MemoryMB: sb.MemoryMB, MaxSandboxes: UserFromContext(r.Context()).MaxSandboxes,
		MaxVCPUs: s.admission.VCPUs, MaxMemoryMB: s.admission.MemoryMB,
	}
	err := s.reserveOrWait(r.Context(), res)
	if err == nil {
		return true
	}
	var quota *store.SandboxQuotaExceeded
	var capacity *store.SandboxCapacityUnavailable
	var conflict *store.SandboxNameConflict
	switch {
	case errors.As(err, &quota):
		errRespCode(w, http.StatusTooManyRequests, codeQuotaExceeded, quota.Error())
	case errors.As(err, &capacity):
		w.Header().Set("Retry-After", "1")
		errRespCode(w, http.StatusServiceUnavailable, codeCapacityUnavailable, capacity.Error())
	case returnExisting && errors.As(err, &conflict):
		existing, lookupErr := s.store.GetActiveSandboxByName(r.Context(), sb.CreatedBy, sb.Name)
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
	return false
}

func (s *Server) reserveOrWait(ctx context.Context, res store.Reservation) error {
	var conflict *store.SandboxNameConflict
	err := s.store.ReserveSandbox(ctx, res)
	if !errors.As(err, &conflict) || !conflict.Creating {
		return err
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
			return ctx.Err()
		case <-ticker.C:
		}
		pending, err := s.store.SandboxReservationPending(ctx, conflict.ID)
		if err != nil {
			return err
		}
		if pending {
			continue
		}
		err = s.store.ReserveSandbox(ctx, res)
		if !errors.As(err, &conflict) || !conflict.Creating {
			return err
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
