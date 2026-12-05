package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Event represents a single observability event.
type Event struct {
	ID        int64          `json:"id"`
	Timestamp time.Time      `json:"ts"`
	Type      string         `json:"type"`
	UserID    string         `json:"user_id,omitempty"`
	SandboxID string         `json:"sandbox_id,omitempty"`
	Meta      map[string]any `json:"meta,omitempty"`
}

// Keep the same millisecond precision as SQLite's original strftime default so
// timestamps compare the same in the indexes and retention queries.
const eventTimeLayout = "2006-01-02T15:04:05.000Z"

// InsertEvents inserts a batch of events in a single transaction.
//
// A producer that knows a sandbox's owner must capture it before buffering:
// deletion can remove the sandbox before this transaction runs. The lookup is
// only a fallback for callers that know the sandbox ID but not its owner.
func (s *Store) InsertEvents(ctx context.Context, events []Event) error {
	// Marshal metadata at the origin so numbers and custom JSON encodings
	// don't round-trip through map[string]any on each replica.
	args := make([]insertEventArgs, len(events))
	for i, e := range events {
		meta, err := json.Marshal(e.Meta)
		if err != nil {
			meta = []byte(`{"error":"marshal_failed"}`)
		}
		args[i] = insertEventArgs{Type: e.Type, UserID: e.UserID, SandboxID: e.SandboxID, Meta: string(meta)}
	}
	return s.propose(ctx, cmdInsertEvents, commandV1, args, nil)
}

type insertEventArgs struct{ Type, UserID, SandboxID, Meta string }

func applyInsertEvents(ctx context.Context, tx *sql.Tx, _ CommandHeader, events []insertEventArgs) error {
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO events (type, user_id, sandbox_id, meta, ts) VALUES (?1,
		CASE WHEN ?2 != '' OR ?3 = '' THEN ?2
		ELSE COALESCE((SELECT created_by FROM sandboxes WHERE id = ?3 AND status != 'creating'), '') END,
		?3, ?4, ?5)`)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	defer stmt.Close()

	ts := now(ctx).Format(eventTimeLayout)
	for _, e := range events {
		if _, err := stmt.ExecContext(ctx, e.Type, e.UserID, e.SandboxID, e.Meta, ts); err != nil {
			return fmt.Errorf("insert event %s: %w", e.Type, err)
		}
	}

	return nil
}

// EventFilter specifies query criteria for listing events.
type EventFilter struct {
	Type      string // exact match or prefix (e.g. "thermal" matches "thermal.*")
	UserID    string
	SandboxID string
	Since     time.Time
	Limit     int
	CountOnly bool
}

// QueryEvents returns events matching the filter, ordered by timestamp descending.
func (s *Store) QueryEvents(ctx context.Context, f EventFilter) ([]Event, error) {
	var conditions []string
	var args []any

	if f.Type != "" {
		// Support prefix matching: "thermal" matches "thermal.pause", "thermal.wake", etc.
		if strings.ContainsRune(f.Type, '.') {
			conditions = append(conditions, "type = ?")
			args = append(args, f.Type)
		} else {
			conditions = append(conditions, "(type = ? OR type LIKE ?)")
			args = append(args, f.Type, f.Type+".%")
		}
	}
	if f.UserID != "" {
		conditions = append(conditions, "user_id = ?")
		args = append(args, f.UserID)
	}
	if f.SandboxID != "" {
		conditions = append(conditions, "sandbox_id = ?")
		args = append(args, f.SandboxID)
	}
	if !f.Since.IsZero() {
		conditions = append(conditions, "ts > ?")
		args = append(args, f.Since.UTC().Format(eventTimeLayout))
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	s.dbMu.RLock()
	defer s.dbMu.RUnlock()

	if f.CountOnly {
		var count int
		err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM events "+where, args...).Scan(&count)
		if err != nil {
			return nil, err
		}
		return []Event{{Meta: map[string]any{"count": count}}}, nil
	}

	limit := 50
	if f.Limit > 0 {
		limit = f.Limit
	}

	query := fmt.Sprintf("SELECT id, ts, type, user_id, sandbox_id, meta FROM events %s ORDER BY ts DESC LIMIT ?", where)
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// scanEvent reads the six columns every events query selects. A meta that is
// not valid JSON leaves Meta empty instead of failing the read: InsertEvents
// writes valid JSON, and one damaged row must not stop a reader from getting
// the rows after it.
func scanEvent(rows *sql.Rows) (Event, error) {
	var e Event
	var tsStr, metaStr string
	if err := rows.Scan(&e.ID, &tsStr, &e.Type, &e.UserID, &e.SandboxID, &metaStr); err != nil {
		return Event{}, err
	}
	e.Timestamp, _ = time.Parse(eventTimeLayout, tsStr)
	if e.Timestamp.IsZero() {
		e.Timestamp, _ = time.Parse(time.DateTime, tsStr)
	}
	json.Unmarshal([]byte(metaStr), &e.Meta)
	return e, nil
}

// EventQuery selects one user's events past a position in the events table.
type EventQuery struct {
	UserID     string // whose events; required, so events with no user can never be asked for through here
	After      int64  // only events with a greater id
	TypePrefix string // when set, only events whose type starts with it
	SandboxID  string // when set, only this sandbox's events
	Limit      int    // at most this many events; must be positive
}

// EventPage couples matching events with the retention boundary from the same
// read snapshot. ScannedThrough is safe to resume after even when filters
// rejected every event; a full page stops at its last returned event instead.
type EventPage struct {
	Events         []Event
	Oldest         int64
	ScannedThrough int64
}

// EventsAfter returns one user's matching events in increasing ID order.
// The read transaction ends before returning, so a slow consumer holds neither
// a SQLite snapshot nor its WAL history while writing the page to the network.
func (s *Store) EventsAfter(ctx context.Context, q EventQuery) (EventPage, error) {
	if q.UserID == "" {
		return EventPage{}, errors.New("store: events are read for a user")
	}
	if q.Limit <= 0 {
		return EventPage{}, fmt.Errorf("store: events limit %d, want positive", q.Limit)
	}
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()

	// ReadOnly bypasses the store's immediate-write transaction mode. Bounds
	// and rows must share a snapshot without excluding concurrent writers.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return EventPage{}, err
	}
	defer tx.Rollback()
	page := EventPage{ScannedThrough: q.After}
	var newest int64
	if err := tx.QueryRowContext(ctx, eventIDBoundsSQL).Scan(&page.Oldest, &newest); err != nil {
		return EventPage{}, err
	}
	query := `SELECT id, ts, type, user_id, sandbox_id, meta FROM events WHERE user_id = ? AND id > ?`
	args := []any{q.UserID, q.After}
	if q.TypePrefix != "" {
		// instr, not LIKE: the prefix is the caller's text, and "_" and "%" in it
		// must stay literal ("restart_" is a prefix, not a pattern).
		query += ` AND instr(type, ?) = 1`
		args = append(args, q.TypePrefix)
	}
	if q.SandboxID != "" {
		query += ` AND sandbox_id = ?`
		args = append(args, q.SandboxID)
	}
	query += ` ORDER BY id LIMIT ?`
	args = append(args, q.Limit)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return EventPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return EventPage{}, err
		}
		page.Events = append(page.Events, e)
	}
	if err := rows.Err(); err != nil {
		return EventPage{}, err
	}
	if len(page.Events) == q.Limit {
		page.ScannedThrough = page.Events[len(page.Events)-1].ID
	} else {
		// All matches through newest were exhausted, including any rejected
		// tail. Never move a caller's cursor backwards when it is ahead of us.
		page.ScannedThrough = max(q.After, newest)
	}
	return page, nil
}

// Separate min/max subqueries each seek the primary key; a combined aggregate
// makes SQLite scan the entire event table.
const eventIDBoundsSQL = `SELECT COALESCE((SELECT MIN(id) FROM events), 0), COALESCE((SELECT MAX(id) FROM events), 0)`

// EventIDBounds returns the smallest and largest event id stored, both 0 when
// there is none. Ids below oldest are gone: retention deletes from the old end,
// and the ids of deleted rows are not handed out again.
func (s *Store) EventIDBounds(ctx context.Context) (oldest, newest int64, err error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	err = s.db.QueryRowContext(ctx, eventIDBoundsSQL).Scan(&oldest, &newest)
	return oldest, newest, err
}

// NewestEventID checks the live edge with one primary-key seek, independent of
// the history size. It also observes commits made through other Store handles.
func (s *Store) NewestEventID(ctx context.Context) (int64, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var newest int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM events`).Scan(&newest)
	return newest, err
}

// CountEvents returns the count of events matching the filter.
func (s *Store) CountEvents(ctx context.Context, f EventFilter) (int, error) {
	f.CountOnly = true
	events, err := s.QueryEvents(ctx, f)
	if err != nil {
		return 0, err
	}
	if len(events) > 0 {
		if c, ok := events[0].Meta["count"].(int); ok {
			return c, nil
		}
	}
	return 0, nil
}

// PurgeOldEvents deletes events older than the given duration.
func (s *Store) PurgeOldEvents(ctx context.Context, retention time.Duration) (int64, error) {
	var n int64
	err := s.propose(ctx, cmdPurgeOldEvents, commandV1, retention, &n)
	return n, err
}

func applyPurgeOldEvents(ctx context.Context, tx *sql.Tx, _ CommandHeader, retention time.Duration) (int64, error) {
	cutoff := now(ctx).Add(-retention).Format(eventTimeLayout)
	res, err := tx.ExecContext(ctx, "DELETE FROM events WHERE ts < ?", cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
