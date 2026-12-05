package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// WriteSnapshot streams a consistent copy, including the applied index and
// SQLite's AUTOINCREMENT counters.
func (s *Store) WriteSnapshot(ctx context.Context, w io.Writer) error {
	dir, err := os.MkdirTemp(filepath.Dir(s.path), ".snapshot-*")
	if err != nil {
		return fmt.Errorf("store: create snapshot directory: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "state.db")

	// VACUUM INTO itself pins a read snapshot of the source. SQLite rejects
	// it inside an explicit BEGIN, even if that transaction is read-only.
	s.dbMu.RLock()
	_, err = s.db.ExecContext(ctx, `VACUUM INTO ?`, path)
	s.dbMu.RUnlock()
	if err != nil {
		return fmt.Errorf("store: copy snapshot: %w", err)
	}
	// Don't pin the live database while the sink writes the file.
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("store: open snapshot: %w", err)
	}
	defer f.Close()
	if _, err := io.Copy(w, snapshotReader{ctx, f}); err != nil {
		return fmt.Errorf("store: stream snapshot: %w", err)
	}
	return nil
}

// RestoreSnapshot replaces this replica without replacing the Store itself.
// The daemon must own the database exclusively: in-process users of s are
// coordinated, but independent Store handles cannot follow a file rename.
func (s *Store) RestoreSnapshot(ctx context.Context, r io.Reader) error {
	dir, err := os.MkdirTemp(filepath.Dir(s.path), ".restore-*")
	if err != nil {
		return fmt.Errorf("store: create restore directory: %w", err)
	}
	defer os.RemoveAll(dir)
	staged := filepath.Join(dir, "state.db")
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("store: stage snapshot: %w", err)
	}
	_, err = io.Copy(f, snapshotReader{ctx, r})
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("store: write staged snapshot: %w", err)
	}
	if err := validateSnapshot(ctx, staged); err != nil {
		return fmt.Errorf("store: validate staged snapshot: %w", err)
	}

	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.installSnapshot(ctx, staged, filepath.Join(dir, "previous.db")); err != nil {
		return err
	}
	if fn := s.publicRoutesChanged.Load(); fn != nil {
		(*fn)(PublicRouteChange{})
	}
	return nil
}

func validateSnapshot(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro&immutable=1"))
	if err != nil {
		return err
	}
	defer db.Close()
	var check string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("SQLite integrity check: %s", check)
	}
	if _, err := schemaVersion(ctx, db, len(migrations)); err != nil {
		return err
	}
	_, err = appliedIndex(ctx, db)
	return err
}

func (s *Store) installSnapshot(ctx context.Context, staged, previous string) error {
	// The WAL belongs to the old inode. Checkpoint before closing the pool;
	// neither that WAL nor an open connection may survive the replacement.
	var busy, remaining, checkpointed int
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &remaining, &checkpointed); err != nil {
		return fmt.Errorf("store: checkpoint before restore: %w", err)
	}
	if busy != 0 {
		return errors.New("store: cannot restore while the SQLite WAL is busy")
	}
	if err := os.Link(s.path, previous); err != nil {
		return fmt.Errorf("store: hold previous replica: %w", err)
	}

	// Once the pool is closed, finish or reopen the old database even if the
	// caller goes away during the rename.
	ctx = context.WithoutCancel(ctx)
	reopen := func() error {
		db, err := openWAL(ctx, s.path)
		if err == nil {
			s.db = db
		}
		return err
	}
	if err := s.db.Close(); err != nil {
		return errors.Join(fmt.Errorf("store: close before restore: %w", err), reopen())
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(s.path + suffix); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				err = fmt.Errorf("SQLite sidecar %s is still in use", suffix)
			}
			return errors.Join(fmt.Errorf("store: restore requires exclusive db ownership: %w", err), reopen())
		}
	}
	if err := os.Rename(staged, s.path); err != nil {
		return errors.Join(fmt.Errorf("store: replace replica: %w", err), reopen())
	}
	if err := syncSnapshotDir(filepath.Dir(s.path)); err != nil {
		return errors.Join(err, restorePrevious(s.path, previous, reopen))
	}
	if err := reopen(); err != nil {
		return errors.Join(err, restorePrevious(s.path, previous, reopen))
	}
	return nil
}

func restorePrevious(path, previous string, reopen func() error) error {
	if err := os.Rename(previous, path); err != nil {
		return fmt.Errorf("store: roll back replica replacement: %w", err)
	}
	return errors.Join(syncSnapshotDir(filepath.Dir(path)), reopen())
}

func syncSnapshotDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("store: open replica directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("store: sync replica directory: %w", err)
	}
	return nil
}

type snapshotReader struct {
	ctx context.Context
	r   io.Reader
}

func (r snapshotReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
