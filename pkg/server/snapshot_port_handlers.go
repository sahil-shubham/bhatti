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
	"strconv"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

// --- Snapshot export/import: moving a named snapshot to another host ---

// snapshotLimitError is why userID can't have another snapshot, "" if it can.
func (s *Server) snapshotLimitError(ctx context.Context, userID string) string {
	existing, _ := s.store.ListSnapshots(ctx, userID)
	maxSnaps := 5
	if u, _ := s.store.GetUser(ctx, userID); u != nil && u.MaxSnapshots > 0 {
		maxSnaps = u.MaxSnapshots
	}
	if len(existing) >= maxSnaps {
		return fmt.Sprintf("snapshot limit reached (%d/%d)", len(existing), maxSnaps)
	}
	return ""
}

// newSnapshotRecord describes files owned by the member that took or imported
// the snapshot. Its directory on another member is derived from the same ID.
func newSnapshotRecord(userID, name, sourceSandbox, dir string, manifestJSON []byte) (store.SnapshotRecord, int64) {
	total := snapshotDiskSize(dir)
	return store.SnapshotRecord{
		ID: genID(), UserID: userID, Name: name,
		SourceSandbox: sourceSandbox,
		MemPath:       filepath.Join(dir, "mem.snap"),
		VMPath:        filepath.Join(dir, "vm.snap"),
		RootfsPath:    filepath.Join(dir, "rootfs.ext4"),
		ConfigPath:    filepath.Join(dir, "config.ext4"),
		ManifestJSON:  string(manifestJSON),
		SizeMB:        int(total / 1024 / 1024),
		CreatedAt:     time.Now(),
	}, total
}

func snapshotDiskSize(dir string) int64 {
	var total int64
	filepath.Walk(dir, func(_ string, fi os.FileInfo, _ error) error {
		if fi != nil && !fi.IsDir() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func (s *Server) recordLocalSnapshot(ctx context.Context, snap store.SnapshotRecord, size int64) error {
	if s.clusterBarrier != nil {
		available, err := s.store.SnapshotCopiesAvailable(ctx)
		if err != nil {
			return err
		}
		if available {
			return s.store.CreateSnapshotWithCopy(ctx, snap, size)
		}
	}
	return s.store.CreateSnapshot(ctx, snap)
}

// snapshotPortError reports an export or import failure: a damaged archive is
// the client's (400), a snapshot this host can't run is refused with the
// engine's reason (422), anything else is internal.
func snapshotPortError(w http.ResponseWriter, r *http.Request, logMsg string, err error) {
	switch {
	case errors.Is(err, engine.ErrBadSnapshotArchive):
		errResp(w, 400, err.Error())
	case errors.Is(err, engine.ErrSnapshotIncompatible):
		errResp(w, 422, err.Error())
	default:
		errRespInternal(w, r, logMsg, err)
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// handleSnapshotExport serves GET /snapshots/{name}/export[?include_base=true]:
// it streams a named snapshot as an archive another host's POST
// /snapshots/import takes in.
func (s *Server) handleSnapshotExport(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	name := r.PathValue("name")
	var includeBase bool
	if v := r.URL.Query().Get("include_base"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errResp(w, 400, "include_base must be true or false")
			return
		}
		includeBase = b
	}
	snap, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.SnapshotRecord, error) {
		return s.store.GetSnapshot(ctx, user.ID, name)
	})
	if err != nil {
		errResp(w, 404, err.Error())
		return
	}
	if s.forwardSnapshotExport(w, r, snap) {
		return
	}
	sp, ok := s.engine.(engine.SnapshotPorter)
	if !ok {
		errResp(w, 501, "engine does not support snapshot export")
		return
	}

	w.Header().Set("Content-Type", "application/zstd")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".tar.zst"))
	cw := &countingWriter{w: w}
	err = sp.ExportSnapshot(r.Context(), cw, s.localSnapshotDir(snap), []byte(snap.ManifestJSON),
		engine.SnapshotExport{Name: name, IncludeBase: includeBase})
	if err != nil {
		if cw.n == 0 {
			w.Header().Del("Content-Disposition")
			snapshotPortError(w, r, "export snapshot failed", err)
			return
		}
		// Part of the archive is out with a 200: only a broken connection
		// tells the client it didn't get all of it.
		slog.Error("snapshot.export_failed", "request_id", RequestIDFromContext(r.Context()),
			"name", name, "user", user.Name, "sent_bytes", cw.n, "error", err)
		panic(http.ErrAbortHandler)
	}
	slog.Info("snapshot.exported", "name", name, "user", user.Name,
		"include_base", includeBase, "bytes", cw.n)
	s.RecordEvent(store.Event{
		Type: "snapshot.exported", UserID: user.ID,
		Meta: map[string]any{"name": name, "include_base": includeBase, "bytes": cw.n},
	})
}

func (s *Server) forwardSnapshotExport(w http.ResponseWriter, r *http.Request, snap *store.SnapshotRecord) bool {
	if s.forwarder == nil {
		return false
	}
	ctx := r.Context()
	for retry := true; ; retry = false {
		nodes, err := s.store.ReadyCopyNodes(ctx, snap.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				errResp(w, http.StatusNotFound, fmt.Sprintf("snapshot %q not found", snap.Name))
			} else {
				errRespInternal(w, r, "locate snapshot copy failed", err)
			}
			return true
		}
		if len(nodes) == 1 && nodes[0] == "" {
			members, err := s.store.ListMembers(ctx)
			if err != nil {
				errRespInternal(w, r, "locate snapshot copy failed", err)
				return true
			}
			nodes[0] = store.OriginalMember(members)
		}
		if slices.Contains(nodes, s.forwarder.Self()) {
			return false
		}
		if r.Header.Get(headerForwardedBy) != "" {
			writeMisdirected(w, r)
			return true
		}
		retryOwner := false
		for _, node := range nodes {
			tagged, down, err := s.store.ServingMemberSupports(ctx, node, store.FeatureForwardAPI, 1)
			if err != nil || down {
				continue
			}
			rw := newMemberResponseWriter(w, retry)
			if err := s.forwardAPI(rw, r, node, tagged); err != nil {
				continue
			}
			if !rw.misdirected {
				return true
			}
			retryOwner = catchUp(ctx, s.clusterBarrier)
			break
		}
		if !retryOwner {
			writeNodeUnavailable(w, snap.Node)
			return true
		}
	}
}

// handleSnapshotImport registers a snapshot from an archive an export wrote,
// under ?name= or the name it was exported with. POST /snapshots/import
func (s *Server) handleSnapshotImport(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	name := r.URL.Query().Get("name")
	if name != "" && !isValidName(name) {
		errResp(w, 400, "invalid snapshot name")
		return
	}
	sp, ok := s.engine.(engine.SnapshotPorter)
	if !ok {
		errResp(w, 501, "engine does not support snapshot import")
		return
	}
	// Checked before the upload when the name is known; again after it.
	exists := func(name string) bool {
		_, err := lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.SnapshotRecord, error) {
			return s.store.GetSnapshot(ctx, user.ID, name)
		})
		return err == nil
	}
	if name != "" && exists(name) {
		errResp(w, 409, fmt.Sprintf("snapshot %q already exists", name))
		return
	}
	if msg := s.snapshotLimitError(r.Context(), user.ID); msg != "" {
		errRespCode(w, http.StatusTooManyRequests, codeQuotaExceeded, msg)
		return
	}

	snapRoot := filepath.Join(s.dataDir, "snapshots", user.ID)
	if err := os.MkdirAll(snapRoot, 0o700); err != nil {
		errRespInternal(w, r, "import snapshot failed", err)
		return
	}
	// A .tmp directory: daemon startup removes one an interrupted import left.
	staging := filepath.Join(snapRoot, "import-"+genID()+".tmp")
	imp, err := sp.ImportSnapshot(r.Context(), r.Body, staging)
	if err != nil {
		snapshotPortError(w, r, "import snapshot failed", err)
		return
	}
	defer os.RemoveAll(staging) // a no-op once it is renamed into place

	if name == "" {
		name = imp.Name
		if !isValidName(name) {
			errResp(w, 400, fmt.Sprintf("the archive's snapshot name %q isn't valid; pass ?name=", name))
			return
		}
	}
	finalDir := filepath.Join(snapRoot, name)
	if _, err := os.Lstat(finalDir); exists(name) || err == nil {
		errResp(w, 409, fmt.Sprintf("snapshot %q already exists", name))
		return
	}
	if err := sp.PublishSnapshotImport(r.Context(), staging, finalDir); err != nil {
		errRespInternal(w, r, "import snapshot failed", err)
		return
	}
	snap, size := newSnapshotRecord(user.ID, name, "", finalDir, imp.ManifestJSON)
	if err := s.recordLocalSnapshot(detached(r.Context()), snap, size); err != nil {
		// A lost proposal response may still leave a ready copy in the log.
		if s.clusterBarrier == nil || errors.Is(err, store.ErrConflict) {
			os.RemoveAll(finalDir)
		}
		if errors.Is(err, store.ErrConflict) {
			errResp(w, 409, fmt.Sprintf("snapshot %q already exists", name))
		} else {
			errRespInternal(w, r, "store snapshot record failed", err)
		}
		return
	}
	slog.Info("snapshot.imported", "name", name, "type", imp.Type, "user", user.Name, "size_mb", snap.SizeMB)
	s.RecordEvent(store.Event{
		Type: "snapshot.imported", UserID: user.ID,
		Meta: map[string]any{"name": name, "type": imp.Type, "size_mb": snap.SizeMB},
	})
	writeJSON(w, 201, snap)
}
