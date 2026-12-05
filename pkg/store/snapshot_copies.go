package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const (
	cmdRegisterSnapshotCopy       = "snapshot.copy_register"
	cmdBeginSnapshotCopy          = "snapshot.copy_begin"
	cmdFinishSnapshotCopy         = "snapshot.copy_finish"
	cmdTombstoneSnapshot          = "snapshot.tombstone"
	cmdFinishSnapshotCopyDeletion = "snapshot.copy_delete"
)

// SnapshotCopyLease also bounds reuse of an interrupted upload. A receiver
// publishes or abandons its attempt before another can take its row.
const SnapshotCopyLease = 15 * time.Minute

const snapshotCopyTime = "2006-01-02T15:04:05.000000000Z"

const originalSnapshotNode = `(SELECT name FROM members WHERE role = 'member' ORDER BY joined_at, name LIMIT 1)`

const legacySnapshotNode = `COALESCE(
	NULLIF((SELECT node FROM sandboxes WHERE id = snapshots.source_sandbox AND created_by = snapshots.user_id), ''),
	` + originalSnapshotNode + `, '')`

// A standalone write can land just after cluster init stamped existing rows.
// Until the owner registers the file, interpret that blank like placement does.
const snapshotOwner = `COALESCE(NULLIF(snapshots.node, ''), ` + originalSnapshotNode + `, '')`

func migrateSnapshotCopies(ctx context.Context, tx *sql.Tx) error {
	// Before copies were tracked, each record described only the directory on
	// the host that took it. Imports have no sandbox, so use the bootstrap host.
	return execAll(ctx, tx, []string{
		`ALTER TABLE snapshots ADD COLUMN node TEXT NOT NULL DEFAULT ''`,
		`UPDATE snapshots SET node = ` + legacySnapshotNode,
		`CREATE TABLE snapshot_copies (
			snapshot_id TEXT NOT NULL,
			node TEXT NOT NULL,
			state TEXT NOT NULL CHECK (state IN ('copying', 'ready', 'incompatible', 'deleting')),
			size INTEGER NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (snapshot_id, node)
		)`,
		`CREATE INDEX idx_snapshot_copies_node_state ON snapshot_copies (node, state)`,
	})
}

func stampSnapshotNodes(ctx context.Context, tx *sql.Tx, node string) error {
	_, err := tx.ExecContext(ctx, `UPDATE snapshots SET node = ? WHERE node = ''`, node)
	return err
}

// SnapshotCopiesAvailable reports whether this replica has applied the copy
// migration. A rolling upgrade can leave the older schema serving requests.
func (s *Store) SnapshotCopiesAvailable(ctx context.Context) (bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	return snapshotCopiesAvailable(ctx, s.db)
}

func snapshotCopiesAvailable(ctx context.Context, db rowQuerier) (bool, error) {
	var yes bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'snapshot_copies')`).Scan(&yes)
	return yes, err
}

// ReadyCopyNodes returns the nodes on which the named snapshot can run. A
// legacy record without copy rows implicitly has just its original copy.
func (s *Store) ReadyCopyNodes(ctx context.Context, snapshotID string) ([]string, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	available, err := snapshotCopiesAvailable(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !available {
		var node string
		if err := s.db.QueryRowContext(ctx, `SELECT `+legacySnapshotNode+` FROM snapshots WHERE id = ?`, snapshotID).Scan(&node); err != nil {
			return nil, noRows(err, "snapshot %q not found", snapshotID)
		}
		return []string{node}, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT CASE
		WHEN c.snapshot_id IS NULL THEN s.node WHEN c.state = 'ready' THEN c.node END
		FROM snapshots s LEFT JOIN snapshot_copies c ON c.snapshot_id = s.id
		WHERE s.id = ? ORDER BY c.node`, snapshotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []string
	found := false
	for rows.Next() {
		found = true
		var node sql.NullString
		if err := rows.Scan(&node); err != nil {
			return nil, err
		}
		if node.Valid {
			nodes = append(nodes, node.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, wrap(ErrNotFound, "snapshot %q not found", snapshotID)
	}
	return nodes, nil
}

// SnapshotCopyJob describes either an archive source or a directory to reap.
// Node and MemPath identify the original directory, not an imported copy.
type SnapshotCopyJob struct {
	ID, UserID, Name, Node, MemPath, ManifestJSON string
	Legacy                                        bool
}

// SnapshotCopiesToSend returns snapshots available here that the target does
// not have and isn't already importing. A legacy source first registers its
// existing files so creation of a remote row doesn't hide its ready copy.
func (s *Store) SnapshotCopiesToSend(ctx context.Context, source, target string, at time.Time) ([]SnapshotCopyJob, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT snapshots.id, snapshots.user_id, snapshots.name, snapshots.node, snapshots.mem_path, snapshots.manifest_json,
		local.snapshot_id IS NULL
		FROM snapshots
		LEFT JOIN snapshot_copies local ON local.snapshot_id = snapshots.id AND local.node = ?
		LEFT JOIN snapshot_copies remote ON remote.snapshot_id = snapshots.id AND remote.node = ?
		WHERE (local.state = 'ready' OR (`+snapshotOwner+` = ? AND NOT EXISTS
			(SELECT 1 FROM snapshot_copies WHERE snapshot_id = snapshots.id)))
		AND (remote.snapshot_id IS NULL OR (remote.state = 'copying' AND remote.updated_at <= ?))
		ORDER BY snapshots.id`, source, target, source, at.Add(-SnapshotCopyLease).UTC().Format(snapshotCopyTime))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []SnapshotCopyJob
	for rows.Next() {
		var j SnapshotCopyJob
		if err := rows.Scan(&j.ID, &j.UserID, &j.Name, &j.Node, &j.MemPath, &j.ManifestJSON, &j.Legacy); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

type copySizeArgs struct {
	SnapshotID string
	Size       int64
}

// RegisterSnapshotCopy materializes the original copy of a legacy record.
func (s *Store) RegisterSnapshotCopy(ctx context.Context, snapshotID string, size int64) error {
	return s.propose(ctx, cmdRegisterSnapshotCopy, commandV1, copySizeArgs{snapshotID, size}, nil)
}

func applyRegisterSnapshotCopy(ctx context.Context, tx *sql.Tx, h CommandHeader, a copySizeArgs) error {
	at := now(ctx).Format(snapshotCopyTime)
	res, err := tx.ExecContext(ctx, `INSERT INTO snapshot_copies (snapshot_id, node, state, size, created_at, updated_at)
		SELECT id, ?, 'ready', ?, ?, ? FROM snapshots WHERE id = ? AND `+snapshotOwner+` = ?
		AND NOT EXISTS (SELECT 1 FROM snapshot_copies WHERE snapshot_id = snapshots.id)`, h.Proposer, a.Size, at, at, a.SnapshotID, h.Proposer)
	if err := changedCopy(res, err); err != nil {
		return err
	}
	// Pin the path's owner before placement can use a remote copy. A later
	// membership change must not reinterpret which directory is the original.
	_, err = tx.ExecContext(ctx, `UPDATE snapshots SET node = ? WHERE id = ? AND node = ''`, h.Proposer, a.SnapshotID)
	return err
}

// SnapshotCopyAttempt identifies one recipient's upload and guards its
// completion against a newer attempt or a delete racing with publication.
type SnapshotCopyAttempt struct {
	UserID    string
	StartedAt time.Time
}

type beginSnapshotCopyArgs struct{ SnapshotID, Source string }

// BeginSnapshotCopy acquires the local recipient's copy lease.
func (s *Store) BeginSnapshotCopy(ctx context.Context, snapshotID, source string) (SnapshotCopyAttempt, error) {
	var attempt SnapshotCopyAttempt
	err := s.propose(ctx, cmdBeginSnapshotCopy, commandV1, beginSnapshotCopyArgs{snapshotID, source}, &attempt)
	return attempt, err
}

func applyBeginSnapshotCopy(ctx context.Context, tx *sql.Tx, h CommandHeader, a beginSnapshotCopyArgs) (SnapshotCopyAttempt, error) {
	var attempt SnapshotCopyAttempt
	if h.Proposer == "" || a.Source == "" || h.Proposer == a.Source {
		return attempt, ErrConflict
	}
	attempt.StartedAt = now(ctx)
	at := attempt.StartedAt.Format(snapshotCopyTime)
	cutoff := attempt.StartedAt.Add(-SnapshotCopyLease).Format(snapshotCopyTime)
	res, err := tx.ExecContext(ctx, `INSERT INTO snapshot_copies (snapshot_id, node, state, size, created_at, updated_at)
		SELECT snapshot_id, ?, 'copying', 0, ?, ? FROM snapshot_copies
		WHERE snapshot_id = ? AND node = ? AND state = 'ready'
		ON CONFLICT (snapshot_id, node) DO UPDATE SET state = 'copying', updated_at = excluded.updated_at
		WHERE snapshot_copies.state = 'copying' AND snapshot_copies.updated_at <= ?`,
		h.Proposer, at, at, a.SnapshotID, a.Source, cutoff)
	if err := changedCopy(res, err); err != nil {
		return SnapshotCopyAttempt{}, err
	}
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM snapshots WHERE id = ?`, a.SnapshotID).Scan(&attempt.UserID)
	return attempt, err
}

type finishSnapshotCopyArgs struct {
	SnapshotID   string
	StartedAt    time.Time
	Size         int64
	Incompatible bool
}

// FinishSnapshotCopy publishes the recipient's report. An interrupted
// transfer is left copying; only a completed import or a probe verdict ends it.
func (s *Store) FinishSnapshotCopy(ctx context.Context, snapshotID string, attempt SnapshotCopyAttempt, size int64, incompatible bool) error {
	return s.propose(ctx, cmdFinishSnapshotCopy, commandV1, finishSnapshotCopyArgs{snapshotID, attempt.StartedAt, size, incompatible}, nil)
}

func applyFinishSnapshotCopy(ctx context.Context, tx *sql.Tx, h CommandHeader, a finishSnapshotCopyArgs) error {
	state := "ready"
	if a.Incompatible {
		state = "incompatible"
	}
	res, err := tx.ExecContext(ctx, `UPDATE snapshot_copies SET state = ?, size = ?, updated_at = ?
		WHERE snapshot_id = ? AND node = ? AND state = 'copying' AND updated_at = ?`,
		state, a.Size, now(ctx).Format(snapshotCopyTime), a.SnapshotID, h.Proposer, a.StartedAt.UTC().Format(snapshotCopyTime))
	return changedCopy(res, err)
}

func changedCopy(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrConflict
	}
	return nil
}

type tombstoneSnapshotArgs struct {
	SnapshotID   string
	RemovedLocal bool
}

// TombstoneSnapshot hides the snapshot without removing another node's
// files. A solo member can acknowledge its synchronous local deletion in the
// same command so its legacy success path still releases the name at once.
func (s *Store) TombstoneSnapshot(ctx context.Context, snapshotID string, removedLocal bool) error {
	return s.propose(ctx, cmdTombstoneSnapshot, commandV1, tombstoneSnapshotArgs{snapshotID, removedLocal}, nil)
}

func applyTombstoneSnapshot(ctx context.Context, tx *sql.Tx, h CommandHeader, a tombstoneSnapshotArgs) error {
	var node string
	if err := tx.QueryRowContext(ctx, `SELECT `+snapshotOwner+` FROM snapshots WHERE id = ?`, a.SnapshotID).Scan(&node); err != nil {
		return noRows(err, "snapshot %q not found", a.SnapshotID)
	}
	at := now(ctx).Format(snapshotCopyTime)
	if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_copies (snapshot_id, node, state, size, created_at, updated_at)
		SELECT id, ?, 'deleting', size_mb * 1048576, ?, ? FROM snapshots WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM snapshot_copies WHERE snapshot_id = ?)`, node, at, at, a.SnapshotID, a.SnapshotID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE snapshot_copies SET state = 'deleting', updated_at = ?
		WHERE snapshot_id = ? AND state != 'deleting'`, at, a.SnapshotID); err != nil {
		return err
	}
	if a.RemovedLocal {
		return applyFinishSnapshotCopyDeletion(ctx, tx, h, a.SnapshotID)
	}
	return nil
}

// SnapshotCopiesToDelete lists only that holder's tombstones, including when
// it has just returned from being down. The last acknowledgement frees the name.
func (s *Store) SnapshotCopiesToDelete(ctx context.Context, node string) ([]SnapshotCopyJob, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, s.user_id, s.name, s.node, s.mem_path
		FROM snapshot_copies c JOIN snapshots s ON s.id = c.snapshot_id
		WHERE c.node = ? AND c.state = 'deleting' ORDER BY s.id`, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []SnapshotCopyJob
	for rows.Next() {
		var j SnapshotCopyJob
		if err := rows.Scan(&j.ID, &j.UserID, &j.Name, &j.Node, &j.MemPath); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// FinishSnapshotCopyDeletion acknowledges deletion only for the local holder.
func (s *Store) FinishSnapshotCopyDeletion(ctx context.Context, snapshotID string) error {
	return s.propose(ctx, cmdFinishSnapshotCopyDeletion, commandV1, snapshotID, nil)
}

func applyFinishSnapshotCopyDeletion(ctx context.Context, tx *sql.Tx, h CommandHeader, id string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM snapshot_copies WHERE snapshot_id = ? AND node = ? AND state = 'deleting'`, id, h.Proposer)
	if err := changedCopy(res, err); err != nil {
		return fmt.Errorf("delete local snapshot copy: %w", err)
	}
	var remaining bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM snapshot_copies WHERE snapshot_id = ?)`, id).Scan(&remaining); err != nil {
		return err
	}
	if remaining {
		return nil
	}
	return deleteSnapshotRecord(ctx, tx, id)
}
