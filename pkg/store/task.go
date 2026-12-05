package store

import (
	"context"
	"database/sql"
	"time"
)

type TaskRecord struct {
	ID          string     `json:"id"`
	UserID      string     `json:"user_id"`
	Type        string     `json:"type"`
	Status      string     `json:"status"` // "running", "completed", "failed"
	Progress    string     `json:"progress"`
	ResultJSON  string     `json:"result,omitempty"`
	Error       string     `json:"error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// Sandbox is a running or stopped sandbox instance.

func (s *Store) CreateTask(ctx context.Context, t TaskRecord) error {
	return s.propose(ctx, cmdCreateTask, commandV1, createTaskArgs{
		ID: t.ID, UserID: t.UserID, Type: t.Type, Status: t.Status, Progress: t.Progress,
		ResultJSON: t.ResultJSON, Error: t.Error, CreatedAt: commandSQLiteTime(t.CreatedAt),
	}, nil)
}

type createTaskArgs struct {
	ID, UserID, Type, Status, Progress, ResultJSON, Error, CreatedAt string
}

func applyCreateTask(ctx context.Context, tx *sql.Tx, _ CommandHeader, t createTaskArgs) error {
	_, err := tx.ExecContext(
		ctx, `INSERT INTO tasks (id, user_id, type, status, progress, result_json, error, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Type, t.Status, t.Progress, t.ResultJSON, t.Error, t.CreatedAt,
	)
	return classify(err)
}

// GetTask retrieves a task by ID.
func (s *Store) GetTask(ctx context.Context, id string) (*TaskRecord, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var t TaskRecord
	var completedAt sql.NullTime
	err := s.db.QueryRowContext(
		ctx, `SELECT id, user_id, type, status, progress, result_json, error, created_at, completed_at
		 FROM tasks WHERE id = ?`, id).Scan(
		&t.ID, &t.UserID, &t.Type, &t.Status, &t.Progress,
		&t.ResultJSON, &t.Error, &t.CreatedAt, &completedAt,
	)
	if err != nil {
		return nil, noRows(err, "task %q not found", id)
	}
	if completedAt.Valid {
		t.CompletedAt = &completedAt.Time
	}
	return &t, nil
}

// UpdateTaskProgress updates the progress string on a running task.
func (s *Store) UpdateTaskProgress(ctx context.Context, id, progress string) error {
	return s.propose(ctx, cmdUpdateTaskProgress, commandV1, taskProgressArgs{ID: id, Progress: progress}, nil)
}

type taskProgressArgs struct{ ID, Progress string }

func applyUpdateTaskProgress(ctx context.Context, tx *sql.Tx, _ CommandHeader, a taskProgressArgs) error {
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET progress = ? WHERE id = ?`, a.Progress, a.ID)
	return err
}

// CompleteTask marks a task as completed with a result.
func (s *Store) CompleteTask(ctx context.Context, id, resultJSON string) error {
	return s.propose(ctx, cmdCompleteTask, commandV1, completeTaskArgs{ID: id, ResultJSON: resultJSON}, nil)
}

type completeTaskArgs struct{ ID, ResultJSON string }

func applyCompleteTask(ctx context.Context, tx *sql.Tx, _ CommandHeader, a completeTaskArgs) error {
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'completed', result_json = ?, completed_at = ? WHERE id = ?`,
		a.ResultJSON, now(ctx), a.ID)
	return err
}

// FailTask marks a task as failed with an error.
func (s *Store) FailTask(ctx context.Context, id, errMsg string) error {
	return s.propose(ctx, cmdFailTask, commandV1, failTaskArgs{ID: id, Message: errMsg}, nil)
}

type failTaskArgs struct{ ID, Message string }

func applyFailTask(ctx context.Context, tx *sql.Tx, _ CommandHeader, a failTaskArgs) error {
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'failed', error = ?, completed_at = ? WHERE id = ?`,
		a.Message, now(ctx), a.ID)
	return err
}

// CleanupOldTasks removes completed/failed tasks older than the given duration.
func (s *Store) CleanupOldTasks(ctx context.Context, maxAge time.Duration) (int64, error) {
	var n int64
	err := s.propose(ctx, cmdCleanupOldTasks, commandV1, maxAge, &n)
	return n, err
}

func applyCleanupOldTasks(ctx context.Context, tx *sql.Tx, _ CommandHeader, maxAge time.Duration) (int64, error) {
	cutoff := now(ctx).Add(-maxAge)
	ids, err := expiredTaskIDs(ctx, tx, cutoff)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	stmt, err := tx.PrepareContext(ctx, `DELETE FROM tasks WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			return 0, err
		}
	}
	return int64(len(ids)), nil
}

func expiredTaskIDs(ctx context.Context, tx *sql.Tx, cutoff time.Time) ([]string, error) {
	// Prior writes used the host's local zone. Decode their instants rather
	// than comparing their wall-clock text with the UTC command cutoff.
	rows, err := tx.QueryContext(ctx, `SELECT id, created_at FROM tasks WHERE status IN ('completed', 'failed')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var createdAt time.Time
		if err := rows.Scan(&id, &createdAt); err != nil {
			return nil, err
		}
		if createdAt.Before(cutoff) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// ==========================================================================
// v0.4 Publish Rules (public proxy)
// ==========================================================================

// PublishRule maps a public alias to a sandbox port.
