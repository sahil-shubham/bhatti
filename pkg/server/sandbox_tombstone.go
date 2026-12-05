package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

// A member can return by healing a partition without restarting. Run only
// after startup recovery; even the first destroy needs a caught-up replica.
func (s *Server) startTombstoneReaper() {
	s.startBackground("sandbox tombstone reaper", func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				rows, err := s.store.ListNodeSandboxTombstones(s.ctx, s.nodeName)
				if err != nil {
					slog.Debug("sandbox.tombstone_list_failed", "error", err)
					continue
				}
				s.reapSandboxTombstones(s.ctx, rows, false)
			}
		}
	})
}

func (s *Server) reapSandboxTombstones(ctx context.Context, rows []store.Sandbox, includeDestroyed bool) {
	var known []engine.SandboxInfo
	loaded := false
	for _, sb := range rows {
		if sb.Status != "destroying" && !(includeDestroyed && sb.Status == "destroyed") {
			continue
		}
		if !loaded {
			// A previous daemon can have destroyed the VM without committing
			// completion. Distinguish that from a failed engine call.
			var err error
			known, err = s.engine.List(ctx)
			if err != nil {
				slog.Warn("sandbox.tombstone_engine_list_failed", "error", err)
				return
			}
			loaded = true
		}
		if slices.ContainsFunc(known, func(vm engine.SandboxInfo) bool { return vm.EngineID == sb.EngineID }) {
			gate := s.lockTransition(sb.EngineID)
			s.lifecycle.abortRestart(sb.EngineID)
			s.closeTunnels(sb.EngineID)
			err := s.engine.Destroy(ctx, sb.EngineID)
			s.finishTunnelDestroy(sb.EngineID)
			s.unlockTransition(sb.EngineID, gate)
			if err != nil {
				slog.Warn("sandbox.tombstone_destroy_failed", "sandbox_id", sb.ID, "error", err)
				continue
			}
		}
		// The tombstone commit already detached disks and revoked aliases.
		// Finish like an ordinary destroy once the local guest is gone.
		if sb.Status == "destroying" {
			if err := s.store.DeleteSandbox(ctx, sb.CreatedBy, sb.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				slog.Warn("sandbox.tombstone_commit_failed", "sandbox_id", sb.ID, "error", err)
				continue
			}
			slog.Info("sandbox.tombstone_reaped", "sandbox_id", sb.ID, "node", s.nodeName)
		}
	}
}
