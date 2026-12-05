package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	_ "modernc.org/sqlite"
)

// Store wraps SQLite operations.
type Store struct {
	// Hold the read side through the last row or transaction, not just
	// while loading db: restore has to close the old pool before renaming.
	dbMu                sync.RWMutex
	db                  *sql.DB
	closed              bool
	path                string
	replicator          Replicator
	proposer            string
	commandGate         atomic.Pointer[func(string, int) error]
	publicRoutesChanged atomic.Pointer[func(PublicRouteChange)]
}

// New opens (or creates) the SQLite database and brings its schema up to date
// by running the migrations it lacks. A database that a newer build has
// migrated further than this one knows is refused.
func New(ctx context.Context, dbPath string) (*Store, error) {
	return open(ctx, dbPath, migrations)
}

// OpenReplica opens a clustered store without running schema migrations.
func OpenReplica(ctx context.Context, dbPath string) (*Store, error) {
	return OpenClustered(ctx, dbPath)
}

// OpenClustered opens a replica without running application schema migrations.
// A joining replica can receive a snapshot or apply migrations through Raft.
func OpenClustered(ctx context.Context, dbPath string) (*Store, error) {
	return openStore(ctx, dbPath, migrations, false)
}

// open is New with the ladder to climb passed in, so a test can climb another.
func open(ctx context.Context, dbPath string, ladder []migration) (*Store, error) {
	return openStore(ctx, dbPath, ladder, true)
}

func openStore(ctx context.Context, dbPath string, ladder []migration, migrateSchema bool) (*Store, error) {
	path, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: resolve db path: %w", err)
	}
	var db *sql.DB
	if migrateSchema {
		db, err = openSQLite(ctx, path, ladder)
	} else {
		db, err = openWAL(ctx, path)
		if err == nil {
			if _, err = schemaVersion(ctx, db, len(ladder)); err != nil {
				db.Close()
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if err := initRaftState(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, path: path}, nil
}

func openSQLite(ctx context.Context, dbPath string, ladder []migration) (*sql.DB, error) {
	if !filepath.IsAbs(dbPath) {
		var err error
		dbPath, err = filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("store: resolve db path: %w", err)
		}
	}
	db, err := openWAL(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db, ladder); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func sqliteURI(path, query string) string {
	return (&url.URL{Scheme: "file", Path: path, RawQuery: query}).String()
}

func openWAL(ctx context.Context, dbPath string) (*sql.DB, error) {
	if err := restrictDBFiles(dbPath); err != nil {
		return nil, err
	}
	// Taking the writer lock at BEGIN keeps read-modify-write commands
	// from reading state a second writer can change before their first write.
	db, err := sql.Open("sqlite", sqliteURI(dbPath, "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate"))
	if err != nil {
		return nil, fmt.Errorf("store: open db: %w", err)
	}
	// Four connections bound concurrent readers while allowing writes when
	// callers keep query rows open; one connection would block nested queries.
	db.SetMaxOpenConns(4)
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()
	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		return nil, fmt.Errorf("store: read journal mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return nil, fmt.Errorf("store: journal mode %q, want wal", journalMode)
	}
	ok = true
	return db, nil
}

// restrictDBFiles makes the database owner-only before SQLite opens it. It
// holds API key hashes, sealed secrets and guest agent tokens. SQLite creates
// the -wal and -shm files with the database file's mode, so creating it 0600
// covers them; files left by an older version are tightened here.
func restrictDBFiles(dbPath string) error {
	f, err := os.OpenFile(dbPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("store: open db: %w", err)
	}
	f.Close()
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("store: restrict %s: %w", p, err)
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.closed = true
	return s.db.Close()
}
