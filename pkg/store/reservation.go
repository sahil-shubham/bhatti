package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Reservation carries the boot identity and the limits checked by admission.
type Reservation struct {
	ID, UserID, Name, Node string
	EngineID               string
	CPUs                   float64
	MemoryMB               int
	MaxSandboxes           int
	MaxVCPUs               float64
	MaxMemoryMB            int
}

type SandboxNameConflict struct {
	Name, ID string
	Creating bool
}

func (e *SandboxNameConflict) Error() string { return fmt.Sprintf("sandbox %q already exists", e.Name) }
func (e *SandboxNameConflict) Unwrap() error { return ErrConflict }

type SandboxQuotaExceeded struct{ Count, Max int }

func (e *SandboxQuotaExceeded) Error() string {
	return fmt.Sprintf("sandbox limit reached (%d/%d)", e.Count, e.Max)
}

type SandboxCapacityUnavailable struct{}

func (*SandboxCapacityUnavailable) Error() string { return "node capacity unavailable" }

// ReserveSandbox takes the SQLite writer at BEGIN (the store's immediate
// transaction mode). Different requests cannot admit against the same name,
// quota slot or capacity, and the engine never runs under the write lock.
func (s *Store) ReserveSandbox(ctx context.Context, r Reservation) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var id, status string
	err = tx.QueryRowContext(ctx, `SELECT id, status FROM sandboxes
		WHERE created_by = ? AND name = ? AND status != 'destroyed'`, r.UserID, r.Name).Scan(&id, &status)
	if err == nil {
		return &SandboxNameConflict{Name: r.Name, ID: id, Creating: status == "creating"}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check sandbox name: %w", err)
	}
	count, err := countUserSandboxes(ctx, tx, r.UserID)
	if err != nil {
		return fmt.Errorf("count sandboxes: %w", err)
	}
	if count >= r.MaxSandboxes {
		return &SandboxQuotaExceeded{Count: count, Max: r.MaxSandboxes}
	}
	if r.MaxVCPUs > 0 || r.MaxMemoryMB > 0 {
		// Paused/warm VMs are still recorded as running: their allocations
		// remain held and they may wake any time. Unknown can mean a failed
		// power-off; only stopped/cold or destroyed are known to have no VM.
		// Legacy requests below the engine's minimum consume its defaults.
		var usedCPUs float64
		var usedMB int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(MAX(COALESCE(cpus, 1), 1)), 0),
			COALESCE(SUM(CASE WHEN memory_mb > 0 THEN memory_mb ELSE 1024 END), 0)
			FROM sandboxes WHERE node IN ('', ?) AND status IN ('creating', 'running', 'unknown')`, r.Node).Scan(&usedCPUs, &usedMB); err != nil {
			return fmt.Errorf("count node capacity: %w", err)
		}
		requestedMB := r.MemoryMB
		if requestedMB <= 0 {
			requestedMB = 1024
		}
		if (r.MaxVCPUs > 0 && max(r.CPUs, 1) > r.MaxVCPUs-usedCPUs) ||
			(r.MaxMemoryMB > 0 && int64(requestedMB) > int64(r.MaxMemoryMB)-usedMB) {
			return &SandboxCapacityUnavailable{}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sandboxes
		(id, name, engine_id, status, created_by, created_at, node, cpus, memory_mb)
		VALUES (?, ?, ?, 'creating', ?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.EngineID, r.UserID, now(ctx), r.Node, r.CPUs, r.MemoryMB)
	if err != nil {
		return classify(err)
	}
	return tx.Commit()
}

// SandboxReservationPending checks the specific reservation a caller lost to.
// A read avoids competing with that boot's commit for SQLite's writer lock.
func (s *Store) SandboxReservationPending(ctx context.Context, id string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sandboxes WHERE id = ? AND status = 'creating')`, id).Scan(&pending)
	return pending, err
}

// CommitSandbox publishes the boot result and sets sb.CreatedAt to the time
// it became visible, as the pre-reservation insert did. The admitted owner,
// name and resources stay the same.
func (s *Store) CommitSandbox(ctx context.Context, sb *Sandbox) error {
	labelsJSON, err := marshalLabels(sb.Labels)
	if err != nil {
		return err
	}
	meta := string(sb.EngineMeta)
	if meta == "" {
		meta = "{}"
	}
	createdAt := now(ctx)
	res, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET template_id = ?, engine_id = ?,
		status = ?, ip = ?, engine_meta_json = ?, created_at = ?, keep_hot = ?,
		disk_size_mb = ?, image = ?, labels = ?, net_policy = ?, has_init = ?
		WHERE id = ? AND status = 'creating'`, sb.TemplateID, sb.EngineID, sb.Status, sb.IP,
		meta, createdAt, sb.KeepHot, sb.DiskSizeMB, sb.Image, labelsJSON, string(sb.NetPolicy), sb.HasInit, sb.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return wrap(ErrNotFound, "sandbox reservation %q not found", sb.ID)
	}
	sb.CreatedAt = createdAt
	return nil
}

// ReleaseSandbox only removes an uncommitted row. Its attachments and boot
// credentials go in the same transaction so neither a second create nor a
// crash can leave them behind under a nonexistent sandbox ID.
func (s *Store) ReleaseSandbox(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM sandboxes WHERE id = ? AND status = 'creating'`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	for _, table := range [...]string{"volume_attachments", "sandbox_volumes", "secret_grants", "sandbox_cas"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE sandbox_id = ?`, id); err != nil {
			return fmt.Errorf("release sandbox: delete %s: %w", table, err)
		}
	}
	return tx.Commit()
}
