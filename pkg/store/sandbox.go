package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type Sandbox struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Node       string          `json:"-"`
	TemplateID string          `json:"template_id"`
	EngineID   string          `json:"engine_id"`
	Status     string          `json:"status"`
	IP         string          `json:"ip"`
	EngineMeta json.RawMessage `json:"engine_meta"`
	NetPolicy  json.RawMessage `json:"net_policy,omitempty"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  time.Time       `json:"created_at"`
	StoppedAt  *time.Time      `json:"stopped_at,omitempty"`
	KeepHot    bool            `json:"keep_hot"`
	// HasInit: the sandbox runs an --init command at every boot, so apps it
	// starts come back after an idle stop (which powers the VM off).
	HasInit        bool    `json:"has_init"`
	ShellTokenHash string  `json:"-"` // never expose in API responses
	CPUs           float64 `json:"cpus"`
	MemoryMB       int     `json:"memory_mb"`
	DiskSizeMB     int     `json:"disk_size_mb"`
	Image          string  `json:"image"`
	// Labels is operator-controlled metadata for fleet enumeration
	// (e.g. {"pool": "workers", "env": "prod"}). Persisted as JSON in
	// the labels column. Empty/nil maps round-trip as the SQL default
	// '{}'. Filtering uses exact match on both key and value; see
	// ListSandboxesWithFilter. G1.6 of PLAN-bhatti-v2.md.
	Labels map[string]string `json:"labels,omitempty"`
}

// SecretRecord tracks an encrypted secret.

const sandboxCols = `id, name, template_id, engine_id, status, ip, engine_meta_json, created_by, created_at, stopped_at, keep_hot, COALESCE(shell_token_hash,''), COALESCE(cpus,1), COALESCE(memory_mb,1024), COALESCE(disk_size_mb,0), COALESCE(image,'minimal'), COALESCE(labels,'{}'), COALESCE(net_policy,''), has_init, node`

func (s *Store) CreateSandbox(ctx context.Context, sb Sandbox) error {
	if sb.EngineMeta == nil {
		sb.EngineMeta = json.RawMessage("{}")
	}
	keepHot := 0
	if sb.KeepHot {
		keepHot = 1
	}
	hasInit := 0
	if sb.HasInit {
		hasInit = 1
	}
	labelsJSON, err := marshalLabels(sb.Labels)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO sandboxes
		(id, name, template_id, engine_id, status, ip, engine_meta_json, created_by, created_at, keep_hot, cpus, memory_mb, disk_size_mb, image, labels, net_policy, has_init, node)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sb.ID, sb.Name, sb.TemplateID, sb.EngineID, sb.Status, sb.IP, string(sb.EngineMeta), sb.CreatedBy, sb.CreatedAt, keepHot, sb.CPUs, sb.MemoryMB, sb.DiskSizeMB, sb.Image, labelsJSON, string(sb.NetPolicy), hasInit, sb.Node)
	return classify(err)
}

// marshalLabels serialises a labels map. An empty/nil map becomes "{}"
// so the column's NOT NULL constraint is satisfied.
func marshalLabels(labels map[string]string) (string, error) {
	if len(labels) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(labels)
	if err != nil {
		return "", fmt.Errorf("marshal labels: %w", err)
	}
	return string(b), nil
}

// GetSandbox returns a sandbox scoped to a user, matching by ID first then by name.
// Use GetSandboxByID for internal/unscoped access.
func (s *Store) GetSandbox(ctx context.Context, userID, idOrName string) (*Sandbox, error) {
	// Try exact ID match first (deterministic, always unique)
	row := s.db.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE id = ? AND created_by = ? AND status != 'creating'`, idOrName, userID)
	sb, err := scanSandbox(row)
	if !errors.Is(err, ErrNotFound) {
		return sb, err
	}
	// Fall back to name match
	row = s.db.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE name = ? AND created_by = ? AND status != 'creating'`, idOrName, userID)
	return scanSandbox(row)
}

// GetActiveSandboxByName returns a committed, non-destroyed sandbox by name.
// Returns ErrNotFound if no active sandbox with that name exists.
func (s *Store) GetActiveSandboxByName(ctx context.Context, userID, name string) (*Sandbox, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE name = ? AND created_by = ? AND status != 'destroyed' AND status != 'creating'`, name, userID)
	return scanSandbox(row)
}

// GetSandboxByID returns a committed sandbox by ID, regardless of owner.
func (s *Store) GetSandboxByID(ctx context.Context, id string) (*Sandbox, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE id = ? AND status != 'creating'`, id)
	return scanSandbox(row)
}

// GetSandboxByEngineID looks up a committed sandbox by its engine ID.
func (s *Store) GetSandboxByEngineID(ctx context.Context, engineID string) (*Sandbox, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE engine_id = ? AND status != 'creating'`, engineID)
	return scanSandbox(row)
}

func (s *Store) GetNodeSandboxByID(ctx context.Context, node, id string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes
		WHERE id = ? AND node IN ('', ?) AND status != 'creating'`, id, node))
}

func (s *Store) GetNodeSandboxByEngineID(ctx context.Context, node, engineID string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRowContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes
		WHERE engine_id = ? AND node IN ('', ?) AND status != 'creating'`, engineID, node))
}

// ListSandboxes returns sandboxes for a user.
func (s *Store) ListSandboxes(ctx context.Context, userID string) ([]Sandbox, error) {
	return s.listSandboxes(ctx, `WHERE created_by = ? AND status != 'creating'`, userID)
}

func (s *Store) listSandboxes(ctx context.Context, where string, args ...any) ([]Sandbox, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sandboxCols+` FROM sandboxes `+where+` ORDER BY created_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sandbox
	for rows.Next() {
		sb, err := scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sb)
	}
	return out, rows.Err()
}

// ListSandboxesWithFilter returns sandboxes for a user, optionally
// filtered by labels. AND semantics: a sandbox matches only if every
// (key, value) pair in filter is present on the sandbox. Empty/nil
// filter is equivalent to ListSandboxes.
//
// Filtering is done in Go after the SQL fetch. For our scale (hundreds
// of sandboxes per user at most), the wire transfer + in-memory walk
// is cheaper than rewriting the query with json_extract per filter
// dimension. If this becomes a bottleneck, the next optimisation is
// a JSON1 WHERE clause; the wire shape stays the same.
func (s *Store) ListSandboxesWithFilter(ctx context.Context, userID string, filter map[string]string) ([]Sandbox, error) {
	all, err := s.ListSandboxes(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(filter) == 0 {
		return all, nil
	}
	out := all[:0]
	for _, sb := range all {
		if labelsMatch(sb.Labels, filter) {
			out = append(out, sb)
		}
	}
	return out, nil
}

// labelsMatch returns true if every (k,v) in filter is present in
// labels with the same value. Filter keys missing from labels never
// match; extra labels on the sandbox don't break the match.
func labelsMatch(labels, filter map[string]string) bool {
	for k, v := range filter {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// ListAllSandboxes returns the committed rows across owners for admin reads.
func (s *Store) ListAllSandboxes(ctx context.Context) ([]Sandbox, error) {
	return s.listSandboxes(ctx, `WHERE status != 'creating'`)
}

// ListNodeSandboxes treats rows from before node names as belonging to self.
func (s *Store) ListNodeSandboxes(ctx context.Context, node string) ([]Sandbox, error) {
	return s.listSandboxes(ctx, `WHERE node IN ('', ?) AND status != 'creating'`, node)
}

func (s *Store) ListNodeCreatingSandboxes(ctx context.Context, node string) ([]Sandbox, error) {
	return s.listSandboxes(ctx, `WHERE node IN ('', ?) AND status = 'creating'`, node)
}

// CountUserSandboxes returns the number of non-destroyed sandboxes for a user.
func (s *Store) CountUserSandboxes(ctx context.Context, userID string) (int, error) {
	return countUserSandboxes(ctx, s.db, userID)
}

// CountUserCommittedSandboxes is the externally visible count: reservations
// consume quota but are not yet visible to the user.
func (s *Store) CountUserCommittedSandboxes(ctx context.Context, userID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sandboxes
		WHERE created_by = ? AND status != 'destroyed' AND status != 'creating'`, userID).Scan(&count)
	return count, err
}

func countUserSandboxes(ctx context.Context, db rowQuerier, userID string) (int, error) {
	var count int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sandboxes WHERE created_by = ? AND status != 'destroyed'`, userID).Scan(&count)
	return count, err
}

// UpdateSandboxStatus also drops a pending keep_hot restart unless the new
// status is "stopped": a sandbox that is running again (or gone) needs none.
func (s *Store) UpdateSandboxStatus(ctx context.Context, id, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET status = ?, restart_pending = CASE WHEN ? = 'stopped' THEN restart_pending ELSE 0 END WHERE id = ?`, status, status, id)
	return err
}

func (s *Store) UpdateSandboxEngine(ctx context.Context, id, engineID, ip string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET engine_id = ?, ip = ? WHERE id = ?`, engineID, ip, id)
	return err
}

// RenameSandbox updates the user-visible name of a sandbox, scoped to the
// owning user. The partial unique index idx_sandboxes_user_name (see
// store.go) enforces per-user name uniqueness among non-destroyed sandboxes;
// a taken name is ErrConflict. ErrNotFound if no row matches the (id, userID)
// pair — same semantics as DeleteSandbox.
func (s *Store) RenameSandbox(ctx context.Context, userID, id, newName string) error {
	res, err := s.db.ExecContext(
		ctx, `UPDATE sandboxes SET name = ? WHERE id = ? AND created_by = ?`,
		newName, id, userID,
	)
	if err != nil {
		return classify(err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "sandbox %q not found", id)
	}
	return nil
}

// UpdateSandboxHasInit records whether the sandbox runs an --init command at
// boot (the engine's boot config is the source of truth).
func (s *Store) UpdateSandboxHasInit(ctx context.Context, id string, hasInit bool) error {
	v := 0
	if hasInit {
		v = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET has_init = ? WHERE id = ?`, v, id)
	return err
}

// UpdateSandboxKeepHot also drops a pending restart when keep_hot turns off:
// the owner no longer wants it kept up.
func (s *Store) UpdateSandboxKeepHot(ctx context.Context, id string, keepHot bool) error {
	v := 0
	if keepHot {
		v = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET keep_hot = ?, restart_pending = restart_pending * ? WHERE id = ?`, v, v, id)
	return err
}

// UpdateSandboxLabels merges labels for a sandbox: keys in `set` are
// inserted or overwritten, keys in `remove` are deleted. Other existing
// labels are preserved (no full replace). The store's immediate transaction
// reserves the writer before reading, so concurrent merges cannot overwrite
// each other's changes.
//
// Empty set + empty remove is a no-op (still does one round-trip to
// validate ownership; ErrNotFound if the (id, userID) pair is
// absent).
func (s *Store) UpdateSandboxLabels(ctx context.Context, userID, id string, set map[string]string, remove []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var labelsJSON string
	err = tx.QueryRowContext(
		ctx, `SELECT COALESCE(labels, '{}') FROM sandboxes WHERE id = ? AND created_by = ?`,
		id, userID,
	).Scan(&labelsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return wrap(ErrNotFound, "sandbox %q not found", id)
	}
	if err != nil {
		return err
	}

	labels := map[string]string{}
	if labelsJSON != "" && labelsJSON != "{}" {
		if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
			return fmt.Errorf("parse existing labels: %w", err)
		}
	}
	for k, v := range set {
		labels[k] = v
	}
	for _, k := range remove {
		delete(labels, k)
	}

	out, err := marshalLabels(labels)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx, `UPDATE sandboxes SET labels = ? WHERE id = ? AND created_by = ?`,
		out, id, userID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// StopSandbox records a stop the owner asked for (or one already confirmed
// as deliberate): it also drops any pending keep_hot restart.
func (s *Store) StopSandbox(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET status = 'stopped', stopped_at = ?, restart_pending = 0 WHERE id = ?`, now(ctx), id)
	return err
}

// StopSandboxUnexpected records a stop nobody asked for — the VM crashed, or
// went down with the daemon or host. A keep_hot sandbox is marked
// restart_pending so the next daemon start boots it even if this daemon
// exits before its restart ran.
func (s *Store) StopSandboxUnexpected(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET status = 'stopped', stopped_at = ?, restart_pending = keep_hot WHERE id = ?`, now(ctx), id)
	return err
}

// ClearRestartPending drops the marker: the restart ran, or was given up on.
func (s *Store) ClearRestartPending(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sandboxes SET restart_pending = 0 WHERE id = ?`, id)
	return err
}

// ListRestartPending returns this node's stopped keep_hot sandboxes that
// went down without being asked and have not been restarted since.
func (s *Store) ListRestartPending(ctx context.Context, node string) ([]Sandbox, error) {
	return s.listSandboxes(ctx, `WHERE node IN ('', ?) AND restart_pending = 1 AND keep_hot = 1 AND status = 'stopped'`, node)
}

// DeleteSandbox removes a sandbox scoped to a user.
func (s *Store) DeleteSandbox(ctx context.Context, userID, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sandboxes WHERE id = ? AND created_by = ?`, id, userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "sandbox %q not found", id)
	}
	return nil
}

// DeleteSandboxByID removes a sandbox by ID regardless of owner. For internal cleanup.
func (s *Store) DeleteSandboxByID(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sandboxes WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "sandbox %q not found", id)
	}
	return nil
}

func scanSandbox(s scanner) (*Sandbox, error) {
	var sb Sandbox
	var metaJSON, labelsJSON, netPolicy string
	var stoppedAt sql.NullTime
	var keepHot, hasInit int
	err := s.Scan(&sb.ID, &sb.Name, &sb.TemplateID, &sb.EngineID, &sb.Status, &sb.IP, &metaJSON, &sb.CreatedBy, &sb.CreatedAt, &stoppedAt, &keepHot, &sb.ShellTokenHash, &sb.CPUs, &sb.MemoryMB, &sb.DiskSizeMB, &sb.Image, &labelsJSON, &netPolicy, &hasInit, &sb.Node)
	if err != nil {
		return nil, classify(err)
	}
	sb.EngineMeta = json.RawMessage(metaJSON)
	if netPolicy != "" {
		sb.NetPolicy = json.RawMessage(netPolicy)
	}
	if stoppedAt.Valid {
		sb.StoppedAt = &stoppedAt.Time
	}
	sb.KeepHot = keepHot != 0
	sb.HasInit = hasInit != 0
	if labelsJSON != "" && labelsJSON != "{}" {
		if err := json.Unmarshal([]byte(labelsJSON), &sb.Labels); err != nil {
			return nil, fmt.Errorf("parse sandbox labels: %w", err)
		}
	}
	return &sb, nil
}

// SetShellToken stores the SHA-256 hash of the shell token.
func (s *Store) SetShellToken(ctx context.Context, sandboxID, hash string) error {
	_, err := s.db.ExecContext(
		ctx, `UPDATE sandboxes SET shell_token_hash = ? WHERE id = ?`,
		hash, sandboxID)
	return err
}

// ClearShellToken clears the shell token hash (revokes shell access).
func (s *Store) ClearShellToken(ctx context.Context, sandboxID string) error {
	_, err := s.db.ExecContext(
		ctx, `UPDATE sandboxes SET shell_token_hash = '' WHERE id = ?`,
		sandboxID)
	return err
}

// ==========================================================================
// v0.3 Persistent Volumes
// ==========================================================================

// CreatePersistentVolume inserts a new persistent volume record.
