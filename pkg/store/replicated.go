package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func initRaftState(ctx context.Context, db *sql.DB) error {
	// Existing local/admin openers must still work while another process
	// holds SQLite's writer lock. Only the first opener needs to write.
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'raft_state' AND type = 'table')`).Scan(&exists); err != nil {
		return fmt.Errorf("store: inspect Raft state: %w", err)
	}
	if !exists {
		if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS raft_state (k TEXT PRIMARY KEY, v)`); err != nil {
			return fmt.Errorf("store: initialize Raft state: %w", err)
		}
	}
	return nil
}

// AppliedIndex is the last command index committed to this replica, or zero
// if this store has not applied a replicated command.
func (s *Store) AppliedIndex(ctx context.Context) (uint64, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	return appliedIndex(ctx, s.db)
}

func appliedIndex(ctx context.Context, db rowQuerier) (uint64, error) {
	var index uint64
	err := db.QueryRowContext(ctx, `SELECT v FROM raft_state WHERE k = 'applied_index'`).Scan(&index)
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("store: read applied index: %w", err)
	}
	return index, nil
}

// ApplyCommand applies a committed log entry. The Raft index, not the
// untrusted header index, decides replay and is passed to the handler.
func (s *Store) ApplyCommand(ctx context.Context, index uint64, data []byte) []byte {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	value, err := s.applyReplicated(ctx, index, data)
	response, marshalErr := json.Marshal(CommandResult{Value: value, Err: toWireError(err)})
	if marshalErr != nil {
		return []byte(`{"e":{"k":"internal","m":"store: invalid command result"}}`)
	}
	return response
}

func (s *Store) applyReplicated(ctx context.Context, index uint64, data []byte) (json.RawMessage, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	previous, err := appliedIndex(ctx, tx)
	if err != nil || index <= previous {
		return nil, err
	}

	var cmd Command
	if err := json.Unmarshal(data, &cmd); err != nil {
		return nil, fmt.Errorf("store: decode command: %w", err)
	}
	handler, ok := commandRegistry[commandKey{cmd.Type, cmd.Version}]
	if !ok {
		return nil, unknownCommand(cmd.Type, cmd.Version)
	}
	args, err := handler.decode(cmd.Args)
	if err != nil {
		return nil, fmt.Errorf("store: decode %s arguments: %w", cmd.Type, err)
	}
	cmd.Header.Index = index

	// A valid command that is refused still occupies a committed Raft entry.
	// Roll back any partial mutation, but persist its index atomically.
	if _, err := tx.ExecContext(ctx, `SAVEPOINT command`); err != nil {
		return nil, err
	}
	value, applyErr := handler.run(ctx, tx, cmd.Header, args)
	var encoded json.RawMessage
	if applyErr != nil {
		// A failed migration cannot be treated as a refusal: later
		// commands may require the schema it was supposed to install.
		if cmd.Type == cmdMigrate || abortsApply(applyErr) {
			return nil, applyErr
		}
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO command`); err != nil {
			return nil, err
		}
	} else if _, empty := value.(noResult); !empty {
		encoded, err = json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("store: encode %s result: %w", cmd.Type, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `RELEASE command`); err != nil {
		return nil, err
	}
	// Decimal text preserves the full uint64 range; SQLite integers are signed.
	if _, err := tx.ExecContext(ctx, `INSERT INTO raft_state (k, v) VALUES ('applied_index', ?)
		ON CONFLICT (k) DO UPDATE SET v = excluded.v`, strconv.FormatUint(index, 10)); err != nil {
		return nil, fmt.Errorf("store: record applied index: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if applyErr == nil {
		s.notifyPublicRoutesChanged(cmd.Type, args)
	}
	return encoded, applyErr
}

// A storage failure isn't a command refusal. Leave the previous index intact
// so the node can detect the failure and the log can be replayed after repair.
func abortsApply(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff != sqlite3.SQLITE_CONSTRAINT
}
