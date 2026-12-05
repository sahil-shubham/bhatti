package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const snapshotCopyTimeout = store.SnapshotCopyLease - time.Minute

// SnapshotCopies runs the local side of snapshot replication. Its import
// endpoint is only mounted on the cluster mux's mutually authenticated HTTP.
type SnapshotCopies struct {
	s      *Server
	mux    transport.Mux
	porter engine.SnapshotPorter
	// A receiving daemon must not reap its directory between an atomic
	// publication and the copy's ready acknowledgement.
	localMu sync.Mutex
}

func NewSnapshotCopies(s *Server, mux transport.Mux) *SnapshotCopies {
	porter, _ := s.engine.(engine.SnapshotPorter)
	return &SnapshotCopies{s: s, mux: mux, porter: porter}
}

func (c *SnapshotCopies) MemberHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != cluster.SnapshotCopyPath {
			next.ServeHTTP(w, r)
			return
		}
		c.receive(w, r)
	})
}

// Start registers separate loops so an outgoing multi-gigabyte copy cannot
// delay this node's deletion acknowledgements. Both wait for startup recovery.
func (c *SnapshotCopies) Start() {
	if c.porter != nil {
		c.start("snapshot copy sender", c.replicate)
	}
	c.start("snapshot copy reaper", c.reap)
}

func (c *SnapshotCopies) start(name string, pass func(context.Context) error) {
	c.s.startBackground(name, func() {
		ctx := c.s.ctx
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if c.s.clusterReady.Load() {
				available, err := c.s.store.SnapshotCopiesAvailable(ctx)
				if err == nil && available {
					err = pass(ctx)
				}
				if err != nil && ctx.Err() == nil {
					slog.Warn("snapshot.copy_pass_failed", "worker", name, "error", err)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (c *SnapshotCopies) replicate(ctx context.Context) error {
	self := c.s.nodeName
	members, err := c.s.store.ListMembers(ctx)
	if err != nil {
		return err
	}
	for _, m := range members {
		if m.Name == self || m.Role != "member" || m.Down {
			continue
		}
		jobs, err := c.s.store.SnapshotCopiesToSend(ctx, self, m.Name, time.Now())
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := c.send(ctx, m, j); err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrConflict) {
				slog.Warn("snapshot.copy_failed", "snapshot_id", j.ID, "name", j.Name,
					"source", self, "node", m.Name, "error", err)
			}
		}
	}
	return nil
}

func (c *SnapshotCopies) send(ctx context.Context, target store.Member, job store.SnapshotCopyJob) error {
	dir := c.s.snapshotDirOnNode(job.UserID, job.ID, job.Node, job.MemPath)
	if job.Legacy {
		if _, err := os.Stat(dir); err != nil {
			return err
		}
		if err := c.s.store.RegisterSnapshotCopy(ctx, job.ID, snapshotDiskSize(dir)); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotCopyTimeout)
	defer cancel()
	slog.Info("snapshot.copy_started", "snapshot_id", job.ID, "name", job.Name,
		"source", c.s.nodeName, "node", target.Name)
	return cluster.SendSnapshotCopy(ctx, c.mux, target.Name, target.Address, job.ID, func(ctx context.Context, w io.Writer) error {
		// The target need not have the exporting member's tier or custom base.
		return c.porter.ExportSnapshot(ctx, w, dir, []byte(job.ManifestJSON), engine.SnapshotExport{Name: job.Name, IncludeBase: true})
	})
}

func (c *SnapshotCopies) receive(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		http.NotFound(w, r)
		return
	}
	peer := r.TLS.PeerCertificates[0].Subject
	if !slices.Contains(peer.OrganizationalUnit, "member") || peer.CommonName == c.s.nodeName {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if !isValidName(id) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if c.porter == nil {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	if !c.s.clusterReady.Load() || c.s.ctx.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// Respond immediately to an incompatible checkpoint, rather than letting
	// net/http drain part of the archive before sending the refusal.
	ctl := http.NewResponseController(w)
	if err := ctl.EnableFullDuplex(); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Connection", "close")
	ctx, cancel := context.WithTimeout(r.Context(), snapshotCopyTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := ctl.SetReadDeadline(deadline); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	stop := context.AfterFunc(c.s.ctx, func() {
		cancel()
		_ = ctl.SetReadDeadline(time.Now())
	})
	defer stop()
	if !c.localMu.TryLock() {
		w.WriteHeader(http.StatusConflict)
		return
	}
	defer c.localMu.Unlock()
	attempt, err := c.s.store.BeginSnapshotCopy(ctx, id, peer.CommonName)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			w.WriteHeader(http.StatusConflict)
		} else {
			c.receiveFailed(w, id, peer.CommonName, err)
		}
		return
	}
	if !isValidName(attempt.UserID) {
		c.receiveFailed(w, id, peer.CommonName, errors.New("invalid snapshot owner"))
		return
	}
	dir := c.s.snapshotReplicaDir(attempt.UserID, id)
	err = c.importCopy(ctx, r.Body, dir)
	switch {
	case errors.Is(err, engine.ErrSnapshotIncompatible):
		if persistErr := c.s.store.FinishSnapshotCopy(ctx, id, attempt, 0, true); persistErr != nil {
			c.receiveFailed(w, id, peer.CommonName, persistErr)
			return
		}
		slog.Info("snapshot.copy_incompatible", "snapshot_id", id, "source", peer.CommonName, "node", c.s.nodeName, "error", err)
		w.WriteHeader(http.StatusUnprocessableEntity)
	case err != nil:
		c.receiveFailed(w, id, peer.CommonName, err)
	default:
		size := snapshotDiskSize(dir)
		if err := c.s.store.FinishSnapshotCopy(ctx, id, attempt, size, false); err != nil {
			// Keeping the already-published files is safe: the row might have
			// committed, or either the reaper or the next lease will find them.
			c.receiveFailed(w, id, peer.CommonName, err)
			return
		}
		slog.Info("snapshot.copy_ready", "snapshot_id", id, "source", peer.CommonName, "node", c.s.nodeName, "size", size)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (c *SnapshotCopies) receiveFailed(w http.ResponseWriter, id, source string, err error) {
	slog.Warn("snapshot.copy_receive_failed", "snapshot_id", id, "source", source, "node", c.s.nodeName, "error", err)
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (c *SnapshotCopies) importCopy(ctx context.Context, archive io.Reader, dir string) error {
	// This ID-specific path can only have been published by a successful
	// import, even if the member stopped before it could commit the result.
	if fi, err := os.Lstat(dir); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("snapshot copy %s is not a directory", dir)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	staging := dir + ".tmp"
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if _, err := c.porter.ImportSnapshot(ctx, archive, staging); err != nil {
		return err
	}
	return c.porter.PublishSnapshotImport(ctx, staging, dir)
}

func (c *SnapshotCopies) reap(ctx context.Context) error {
	if !c.localMu.TryLock() {
		return nil
	}
	defer c.localMu.Unlock()
	jobs, err := c.s.store.SnapshotCopiesToDelete(ctx, c.s.nodeName)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		dir := c.s.snapshotDirOnNode(j.UserID, j.ID, j.Node, j.MemPath)
		if err := c.s.deleteLocalSnapshotFiles(ctx, dir); err != nil {
			if errors.Is(err, engine.ErrSnapshotInUse) {
				slog.Debug("snapshot.copy_in_use", "snapshot_id", j.ID, "name", j.Name, "error", err)
			} else if ctx.Err() == nil {
				slog.Warn("snapshot.copy_delete_failed", "snapshot_id", j.ID, "name", j.Name, "error", err)
			}
			continue
		}
		if err := c.s.store.FinishSnapshotCopyDeletion(ctx, j.ID); err != nil {
			return err
		}
		slog.Info("snapshot.copy_deleted", "snapshot_id", j.ID, "name", j.Name, "node", c.s.nodeName)
	}
	return nil
}

func (s *Server) snapshotReplicaDir(userID, id string) string {
	// Imports must not collide with a tenant's named checkpoint, including
	// one being taken concurrently on this member before its record commits.
	return filepath.Join(s.dataDir, "snapshots", userID, ".copy-"+id)
}

func (s *Server) snapshotDirOnNode(userID, id, source, memPath string) string {
	if source == "" || source == s.nodeName || s.clusterBarrier == nil {
		return filepath.Dir(memPath)
	}
	return s.snapshotReplicaDir(userID, id)
}

func (s *Server) localSnapshotDir(snap *store.SnapshotRecord) string {
	return s.snapshotDirOnNode(snap.UserID, snap.ID, snap.Node, snap.MemPath)
}

func (s *Server) deleteLocalSnapshotFiles(ctx context.Context, dir string) error {
	removed, err := s.removeSnapshotFiles(ctx, dir)
	if err != nil || removed {
		return err
	}
	return os.RemoveAll(dir)
}
