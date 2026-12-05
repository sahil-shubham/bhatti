package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type Volume struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// SandboxVolume records a volume mounted to a sandbox (legacy v0.1/v0.2).
type SandboxVolume struct {
	SandboxID  string `json:"sandbox_id"`
	VolumeName string `json:"volume_name"`
	Target     string `json:"target"`
	ReadOnly   bool   `json:"readonly"`
}

// PersistentVolume is a v0.3 persistent ext4 volume with its own lifecycle.
type PersistentVolume struct {
	ID          string             `json:"id"`
	UserID      string             `json:"user_id"`
	Name        string             `json:"name"`
	Node        string             `json:"-"`
	SizeMB      int                `json:"size_mb"`
	Status      string             `json:"status"` // "creating" or "ready"
	FilePath    string             `json:"-"`
	Attachments []VolumeAttachment `json:"attachments"`
	CreatedAt   time.Time          `json:"created_at"`
}

// VolumeBackup records a backup of a persistent volume to S3.
type VolumeBackup struct {
	ID              string    `json:"id"`
	VolumeName      string    `json:"volume_name"`
	UserID          string    `json:"user_id"`
	S3Key           string    `json:"s3_key"`
	SizeBytes       int64     `json:"size_bytes"`
	SHA256          string    `json:"sha256"`
	ConsistencyMode string    `json:"consistency_mode"` // "frozen", "sync_only", "detached", or "unverified" for historical backups
	CreatedAt       time.Time `json:"created_at"`
}

// VolumeAttachment records a volume attached to a sandbox.
type VolumeAttachment struct {
	SandboxID string `json:"sandbox_id"`
	Mount     string `json:"mount"`
	ReadOnly  bool   `json:"read_only"`
}

func (s *Store) CreateVolume(ctx context.Context, name string) error {
	return s.propose(ctx, cmdCreateVolume, commandV1, name, nil)
}

func applyCreateVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, name string) error {
	_, err := tx.ExecContext(
		ctx, `INSERT OR IGNORE INTO volumes (name, created_at) VALUES (?, ?)`,
		name, now(ctx),
	)
	return err
}

// GetVolume retrieves a volume by name.
func (s *Store) GetVolume(ctx context.Context, name string) (*Volume, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var v Volume
	err := s.db.QueryRowContext(ctx, `SELECT name, created_at FROM volumes WHERE name = ?`, name).
		Scan(&v.Name, &v.CreatedAt)
	if err != nil {
		return nil, noRows(err, "volume %q not found", name)
	}
	return &v, nil
}

// ListVolumes returns all tracked volumes.
func (s *Store) ListVolumes(ctx context.Context) ([]Volume, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT name, created_at FROM volumes ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Volume
	for rows.Next() {
		var v Volume
		if err := rows.Scan(&v.Name, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeleteVolume removes a volume record. Fails if any sandbox is using it.
func (s *Store) DeleteVolume(ctx context.Context, name string) error {
	return s.propose(ctx, cmdDeleteVolume, commandV1, name, nil)
}

func applyDeleteVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, name string) error {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sandbox_volumes WHERE volume_name = ?`, name).Scan(&count); err != nil {
		return fmt.Errorf("store: count volume mounts: %w", err)
	}
	if count < 0 {
		return fmt.Errorf("store: count volume mounts: invalid count %d", count)
	}
	if count > 0 {
		return wrap(ErrInUse, "volume %q is in use by %d sandbox(es)", name, count)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM volumes WHERE name = ?`, name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "volume %q not found", name)
	}
	return nil
}

// AttachVolume records a volume mount for a sandbox.
func (s *Store) AttachVolume(ctx context.Context, sandboxID, volumeName, target string, readonly bool) error {
	return s.propose(ctx, cmdAttachVolume, commandV1, attachVolumeArgs{
		SandboxID: sandboxID, VolumeName: volumeName, Target: target, ReadOnly: readonly,
	}, nil)
}

type attachVolumeArgs struct {
	SandboxID, VolumeName, Target string
	ReadOnly                      bool
}

func applyAttachVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, a attachVolumeArgs) error {
	ro := 0
	if a.ReadOnly {
		ro = 1
	}
	_, err := tx.ExecContext(
		ctx, `INSERT OR REPLACE INTO sandbox_volumes (sandbox_id, volume_name, target, readonly) VALUES (?, ?, ?, ?)`,
		a.SandboxID, a.VolumeName, a.Target, ro,
	)
	return err
}

// GetSandboxVolumes returns all volume mounts for a sandbox.
func (s *Store) GetSandboxVolumes(ctx context.Context, sandboxID string) ([]SandboxVolume, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(
		ctx, `SELECT sandbox_id, volume_name, target, readonly FROM sandbox_volumes WHERE sandbox_id = ?`,
		sandboxID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SandboxVolume
	for rows.Next() {
		var sv SandboxVolume
		var ro int
		if err := rows.Scan(&sv.SandboxID, &sv.VolumeName, &sv.Target, &ro); err != nil {
			return nil, err
		}
		sv.ReadOnly = ro != 0
		out = append(out, sv)
	}
	return out, rows.Err()
}

// DetachVolumes removes all volume mount records for a sandbox (called on destroy).
func (s *Store) DetachVolumes(ctx context.Context, sandboxID string) error {
	return s.propose(ctx, cmdDetachVolumes, commandV1, sandboxID, nil)
}

func applyDetachVolumes(ctx context.Context, tx *sql.Tx, _ CommandHeader, sandboxID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sandbox_volumes WHERE sandbox_id = ?`, sandboxID)
	return err
}

// CreatePersistentVolume is not idempotent, for race coordination: a name the
// user already holds is ErrConflict.
func (s *Store) CreatePersistentVolume(ctx context.Context, v PersistentVolume) error {
	return s.propose(ctx, cmdCreatePersistentVolume, commandV1, createPersistentVolumeArgs{
		ID: v.ID, UserID: v.UserID, Name: v.Name, SizeMB: v.SizeMB, FilePath: v.FilePath,
		Status: v.Status, CreatedAt: commandSQLiteTime(v.CreatedAt), Node: v.Node,
	}, nil)
}

type createPersistentVolumeArgs struct {
	ID, UserID, Name, FilePath, Status, CreatedAt, Node string
	SizeMB                                              int
}

func applyCreatePersistentVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, v createPersistentVolumeArgs) error {
	_, err := tx.ExecContext(
		ctx, `INSERT INTO volumes_v2 (id, user_id, name, size_mb, file_path, status, created_at, node)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, v.UserID, v.Name, v.SizeMB, v.FilePath, v.Status, v.CreatedAt, v.Node,
	)
	return classify(err)
}

const persistentVolumeCols = `id, user_id, name, size_mb, file_path, status, created_at, node`

func scanPersistentVolume(row scanner, v *PersistentVolume) error {
	return row.Scan(&v.ID, &v.UserID, &v.Name, &v.SizeMB, &v.FilePath, &v.Status, &v.CreatedAt, &v.Node)
}

// GetPersistentVolume retrieves a persistent volume by user and name, including attachments.
func (s *Store) GetPersistentVolume(ctx context.Context, userID, name string) (*PersistentVolume, error) {
	return s.getPersistentVolume(ctx, userID, name, true)
}

// InspectPersistentVolume does not disclose a sandbox that has not committed.
// Attachment checks and backups still need to see it to protect the disk.
func (s *Store) InspectPersistentVolume(ctx context.Context, userID, name string) (*PersistentVolume, error) {
	return s.getPersistentVolume(ctx, userID, name, false)
}

func (s *Store) getPersistentVolume(ctx context.Context, userID, name string, includeReservations bool) (*PersistentVolume, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var v PersistentVolume
	err := scanPersistentVolume(s.db.QueryRowContext(ctx,
		`SELECT `+persistentVolumeCols+` FROM volumes_v2 WHERE user_id = ? AND name = ?`, userID, name), &v)
	if err != nil {
		return nil, noRows(err, "volume %q not found", name)
	}
	query := `SELECT sandbox_id, mount, read_only FROM volume_attachments WHERE volume_id = ?`
	if !includeReservations {
		query += ` AND NOT EXISTS (SELECT 1 FROM sandboxes WHERE id = volume_attachments.sandbox_id AND status = 'creating')`
	}
	rows, err := s.db.QueryContext(ctx, query, v.ID)
	if err != nil {
		return nil, fmt.Errorf("store: list volume attachments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a VolumeAttachment
		var ro int
		if err := rows.Scan(&a.SandboxID, &a.Mount, &ro); err != nil {
			return nil, fmt.Errorf("store: scan volume attachment: %w", err)
		}
		a.ReadOnly = ro != 0
		v.Attachments = append(v.Attachments, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list volume attachments: %w", err)
	}
	return &v, nil
}

// IsRecordedVolumeFile skips attachment reads, so a bad attachment cannot
// make cleanup delete a volume. Keep a foreign owner's recorded path too:
// a same-name foreign row with a different path does not own this file.
func (s *Store) IsRecordedVolumeFile(ctx context.Context, node, userID, name, filePath string) (bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM volumes_v2
		WHERE user_id = ? AND name = ? AND (node IN ('', ?) OR file_path = ?)`, userID, name, node, filePath).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: check persistent volume existence: %w", err)
	}
	return true, nil
}

// ListPersistentVolumes returns all persistent volumes for a user.
func (s *Store) ListPersistentVolumes(ctx context.Context, userID string) ([]PersistentVolume, error) {
	return s.listPersistentVolumes(ctx, `WHERE user_id = ?`, userID)
}

func (s *Store) ListNodeVolumesByName(ctx context.Context, node, name string) ([]PersistentVolume, error) {
	return s.listPersistentVolumes(ctx, `WHERE node IN ('', ?) AND name = ?
		AND EXISTS (SELECT 1 FROM users WHERE id = volumes_v2.user_id)`, node, name)
}

func (s *Store) listPersistentVolumes(ctx context.Context, where string, args ...any) ([]PersistentVolume, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT `+persistentVolumeCols+` FROM volumes_v2 `+where+` ORDER BY created_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PersistentVolume
	for rows.Next() {
		var v PersistentVolume
		if err := scanPersistentVolume(rows, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeletePersistentVolume removes a persistent volume record. Fails if any attachments exist.
func (s *Store) DeletePersistentVolume(ctx context.Context, userID, name string) error {
	return s.propose(ctx, cmdDeletePersistentVolume, commandV1, ownedNameArgs{UserID: userID, Name: name}, nil)
}

// DeletePersistentVolumeByID cannot delete a replacement that claimed the
// name after the request resolved the volume's owner.
func (s *Store) DeletePersistentVolumeByID(ctx context.Context, userID, name, id string) error {
	return s.propose(ctx, cmdDeletePersistentVolume, commandV2, routedVolumeArgs{UserID: userID, Name: name, ID: id}, nil)
}

type routedVolumeArgs struct{ UserID, Name, ID string }

func applyDeletePersistentVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, a ownedNameArgs) error {
	return deletePersistentVolume(ctx, tx, a.UserID, a.Name, "")
}

func applyDeletePersistentVolumeByID(ctx context.Context, tx *sql.Tx, _ CommandHeader, a routedVolumeArgs) error {
	return deletePersistentVolume(ctx, tx, a.UserID, a.Name, a.ID)
}

func deletePersistentVolume(ctx context.Context, tx *sql.Tx, userID, name, id string) error {
	var volID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM volumes_v2 WHERE user_id = ? AND name = ? AND (? = '' OR id = ?)`,
		userID, name, id, id).Scan(&volID)
	if err != nil {
		return noRows(err, "volume %q not found", name)
	}

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM volume_attachments WHERE volume_id = ?`, volID).Scan(&count); err != nil {
		return fmt.Errorf("store: count volume attachments: %w", err)
	}
	if count < 0 {
		return fmt.Errorf("store: count volume attachments: invalid count %d", count)
	}
	if count > 0 {
		return wrap(ErrVolumeAttached, "volume %q has %d active attachment(s)", name, count)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM volumes_v2 WHERE id = ?`, volID); err != nil {
		return fmt.Errorf("store: delete persistent volume: %w", err)
	}
	return nil
}

// AttachPersistentVolume attaches a persistent volume to a sandbox with concurrency checks.
func (s *Store) AttachPersistentVolume(ctx context.Context, userID, name, sandboxID, mount string, readOnly bool) error {
	return s.propose(ctx, cmdAttachPersistentVolume, commandV1, attachPersistentVolumeArgs{
		UserID: userID, Name: name, SandboxID: sandboxID, Mount: mount, ReadOnly: readOnly,
	}, nil)
}

// AttachPlacedVolume verifies ownership in the attachment transaction, since
// a same-name volume can be deleted and re-created on a different member.
func (s *Store) AttachPlacedVolume(ctx context.Context, userID, name, sandboxID, mount string, readOnly bool) error {
	return s.propose(ctx, cmdAttachPersistentVolume, commandV2, attachPersistentVolumeArgs{
		UserID: userID, Name: name, SandboxID: sandboxID, Mount: mount, ReadOnly: readOnly,
	}, nil)
}

type attachPersistentVolumeArgs struct {
	UserID, Name, SandboxID, Mount string
	ReadOnly                       bool
}

func applyAttachPersistentVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, a attachPersistentVolumeArgs) error {
	return attachPersistentVolume(ctx, tx, a, false)
}

func applyAttachPlacedVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, a attachPersistentVolumeArgs) error {
	return attachPersistentVolume(ctx, tx, a, true)
}

func attachPersistentVolume(ctx context.Context, tx *sql.Tx, a attachPersistentVolumeArgs, placed bool) error {
	userID, name, readOnly := a.UserID, a.Name, a.ReadOnly
	var volID, status string
	err := tx.QueryRowContext(ctx, `SELECT id, status FROM volumes_v2 WHERE user_id = ? AND name = ?`,
		userID, name).Scan(&volID, &status)
	if err != nil {
		return noRows(err, "volume %q not found", name)
	}
	if status == "creating" {
		return fmt.Errorf("volume %q is being created, retry shortly", name)
	}
	if placed {
		var local bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM sandboxes s JOIN volumes_v2 v ON v.id = ?
			WHERE s.id = ? AND s.created_by = ? AND s.status = 'creating'
			AND s.node = COALESCE(NULLIF(v.node, ''), `+originalMemberSQL+`))`,
			volID, a.SandboxID, a.UserID).Scan(&local)
		if err != nil {
			return err
		}
		if !local {
			return wrap(ErrVolumeWrongNode, "volume %q is on a different node", name)
		}
	}

	var rwCount, roCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM volume_attachments WHERE volume_id = ? AND read_only = 0`,
		volID).Scan(&rwCount); err != nil {
		return fmt.Errorf("store: count read-write attachments: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM volume_attachments WHERE volume_id = ? AND read_only = 1`,
		volID).Scan(&roCount); err != nil {
		return fmt.Errorf("store: count read-only attachments: %w", err)
	}
	if rwCount < 0 || roCount < 0 {
		return fmt.Errorf("store: count volume attachments: invalid counts rw=%d ro=%d", rwCount, roCount)
	}

	if !readOnly {
		if rwCount > 0 || roCount > 0 {
			return wrap(ErrVolumeAttached, "volume %q already attached (rw=%d, ro=%d)", name, rwCount, roCount)
		}
	} else {
		if rwCount > 0 {
			return wrap(ErrVolumeAttached, "volume %q has a read-write attachment, cannot attach read-only", name)
		}
	}

	ro := 0
	if readOnly {
		ro = 1
	}
	_, err = tx.ExecContext(
		ctx, `INSERT INTO volume_attachments (volume_id, sandbox_id, mount, read_only, attached_at) VALUES (?, ?, ?, ?, ?)`,
		volID, a.SandboxID, a.Mount, ro, now(ctx).Format(time.DateTime))
	if err != nil {
		return classify(err)
	}
	return nil
}

// DetachPersistentVolume removes a specific volume attachment.
func (s *Store) DetachPersistentVolume(ctx context.Context, userID, name, sandboxID string) error {
	return s.propose(ctx, cmdDetachPersistentVolume, commandV1, detachPersistentVolumeArgs{UserID: userID, Name: name, SandboxID: sandboxID}, nil)
}

type detachPersistentVolumeArgs struct{ UserID, Name, SandboxID string }

func applyDetachPersistentVolume(ctx context.Context, tx *sql.Tx, _ CommandHeader, a detachPersistentVolumeArgs) error {
	var volID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM volumes_v2 WHERE user_id = ? AND name = ?`,
		a.UserID, a.Name).Scan(&volID)
	if err != nil {
		return noRows(err, "volume %q not found", a.Name)
	}
	if _, err := tx.ExecContext(
		ctx, `DELETE FROM volume_attachments WHERE volume_id = ? AND sandbox_id = ?`,
		volID, a.SandboxID); err != nil {
		return err
	}
	return nil
}

// DetachAllPersistentVolumesForSandbox removes all persistent volume attachments for a sandbox.
func (s *Store) DetachAllPersistentVolumesForSandbox(ctx context.Context, sandboxID string) error {
	return s.propose(ctx, cmdDetachAllPersistentVolumesForSandbox, commandV1, sandboxID, nil)
}

func applyDetachAllPersistentVolumesForSandbox(ctx context.Context, tx *sql.Tx, _ CommandHeader, sandboxID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM volume_attachments WHERE sandbox_id = ?`, sandboxID)
	return err
}

// AttachedPersistentVolumesForSandbox returns all persistent volumes attached
// to a sandbox, with their file paths and mount info. Used during recovery to
// rebuild the VM's volume list so resume can hard-link them into the jail.
func (s *Store) AttachedPersistentVolumesForSandbox(ctx context.Context, sandboxID string) ([]struct {
	VolumeName string
	FilePath   string
	Mount      string
	ReadOnly   bool
}, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(
		ctx, `SELECT v.name, v.file_path, va.mount, va.read_only
		 FROM volume_attachments va
		 JOIN volumes_v2 v ON v.id = va.volume_id
		 WHERE va.sandbox_id = ?
		 ORDER BY va.rowid`, sandboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []struct {
		VolumeName string
		FilePath   string
		Mount      string
		ReadOnly   bool
	}
	for rows.Next() {
		var v struct {
			VolumeName string
			FilePath   string
			Mount      string
			ReadOnly   bool
		}
		var ro int
		if err := rows.Scan(&v.VolumeName, &v.FilePath, &v.Mount, &ro); err != nil {
			return nil, err
		}
		v.ReadOnly = ro != 0
		out = append(out, v)
	}
	return out, rows.Err()
}

// DetachOrphanedPersistentVolumes cleans attachments to this node's volumes.
func (s *Store) DetachOrphanedPersistentVolumes(ctx context.Context, node string) (int64, error) {
	var n int64
	err := s.propose(ctx, cmdDetachOrphanedPersistentVolumes, commandV1, node, &n)
	return n, err
}

func applyDetachOrphanedPersistentVolumes(ctx context.Context, tx *sql.Tx, _ CommandHeader, node string) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM volume_attachments AS a
		WHERE EXISTS (SELECT 1 FROM volumes_v2 AS v WHERE v.id = a.volume_id AND v.node IN ('', ?))
		AND NOT EXISTS (
			SELECT 1 FROM sandboxes AS s WHERE s.id = a.sandbox_id AND s.status NOT IN ('destroyed', 'unknown')
		)`, node)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// UpdatePersistentVolumeSize updates the size_mb field after a resize.
func (s *Store) UpdatePersistentVolumeSize(ctx context.Context, userID, name string, sizeMB int) error {
	return s.propose(ctx, cmdUpdatePersistentVolumeSize, commandV1, persistentVolumeSizeArgs{UserID: userID, Name: name, SizeMB: sizeMB}, nil)
}

// UpdatePersistentVolumeSizeByID records a resize against the disk that was
// actually resized, not a newer registration with the same name.
func (s *Store) UpdatePersistentVolumeSizeByID(ctx context.Context, userID, name, id string, sizeMB int) error {
	return s.propose(ctx, cmdUpdatePersistentVolumeSize, commandV2, routedVolumeSizeArgs{
		routedVolumeArgs: routedVolumeArgs{UserID: userID, Name: name, ID: id}, SizeMB: sizeMB,
	}, nil)
}

type routedVolumeSizeArgs struct {
	routedVolumeArgs
	SizeMB int
}

type persistentVolumeSizeArgs struct {
	UserID, Name string
	SizeMB       int
}

func applyUpdatePersistentVolumeSize(ctx context.Context, tx *sql.Tx, _ CommandHeader, a persistentVolumeSizeArgs) error {
	return updatePersistentVolumeSize(ctx, tx, a.UserID, a.Name, "", a.SizeMB)
}

func applyUpdatePersistentVolumeSizeByID(ctx context.Context, tx *sql.Tx, _ CommandHeader, a routedVolumeSizeArgs) error {
	return updatePersistentVolumeSize(ctx, tx, a.UserID, a.Name, a.ID, a.SizeMB)
}

func updatePersistentVolumeSize(ctx context.Context, tx *sql.Tx, userID, name, id string, sizeMB int) error {
	res, err := tx.ExecContext(ctx, `UPDATE volumes_v2 SET size_mb = ? WHERE user_id = ? AND name = ? AND (? = '' OR id = ?)`,
		sizeMB, userID, name, id, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "volume %q not found", name)
	}
	return nil
}

// UpdatePersistentVolumeStatus updates the status field (e.g., "creating" → "ready").
func (s *Store) UpdatePersistentVolumeStatus(ctx context.Context, userID, name, status string) error {
	return s.propose(ctx, cmdUpdatePersistentVolumeStatus, commandV1, persistentVolumeStatusArgs{UserID: userID, Name: name, Status: status}, nil)
}

type persistentVolumeStatusArgs struct{ UserID, Name, Status string }

func applyUpdatePersistentVolumeStatus(ctx context.Context, tx *sql.Tx, _ CommandHeader, a persistentVolumeStatusArgs) error {
	_, err := tx.ExecContext(ctx, `UPDATE volumes_v2 SET status = ? WHERE user_id = ? AND name = ?`,
		a.Status, a.UserID, a.Name)
	return err
}

// UserVolumeStorageUsed returns the total size_mb of all persistent volumes for a user.
func (s *Store) UserVolumeStorageUsed(ctx context.Context, userID string) (int, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var total sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT SUM(size_mb) FROM volumes_v2 WHERE user_id = ?`, userID).Scan(&total); err != nil {
		return 0, fmt.Errorf("store: sum volume storage: %w", err)
	}
	if total.Valid && (total.Int64 < 0 || int64(int(total.Int64)) != total.Int64) {
		return 0, fmt.Errorf("store: sum volume storage: invalid total %d", total.Int64)
	}
	if !total.Valid {
		return 0, nil
	}
	return int(total.Int64), nil
}

// ==========================================================================
// v0.3 Images
// ==========================================================================

func (s *Store) CreateVolumeBackup(ctx context.Context, b VolumeBackup) error {
	return s.propose(ctx, cmdCreateVolumeBackup, commandV1, createVolumeBackupArgs{
		ID: b.ID, UserID: b.UserID, VolumeName: b.VolumeName, S3Key: b.S3Key,
		SHA256: b.SHA256, ConsistencyMode: b.ConsistencyMode, SizeBytes: b.SizeBytes,
		CreatedAt: commandSQLiteTime(b.CreatedAt),
	}, nil)
}

type createVolumeBackupArgs struct {
	ID, UserID, VolumeName, S3Key, SHA256, ConsistencyMode, CreatedAt string
	SizeBytes                                                         int64
}

func applyCreateVolumeBackup(ctx context.Context, tx *sql.Tx, _ CommandHeader, b createVolumeBackupArgs) error {
	if b.ConsistencyMode == "" {
		b.ConsistencyMode = "unverified"
	}
	_, err := tx.ExecContext(
		ctx, `INSERT INTO volume_backups (id, volume_name, user_id, s3_key, size_bytes, sha256, consistency_mode, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.VolumeName, b.UserID, b.S3Key, b.SizeBytes, b.SHA256, b.ConsistencyMode, b.CreatedAt)
	return classify(err)
}

// ListVolumeBackups returns backups for a volume, newest first.
func (s *Store) ListVolumeBackups(ctx context.Context, userID, volumeName string) ([]VolumeBackup, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(
		ctx, `SELECT id, volume_name, user_id, s3_key, size_bytes, sha256, consistency_mode, created_at
		 FROM volume_backups WHERE user_id = ? AND volume_name = ?
		 ORDER BY created_at DESC`, userID, volumeName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VolumeBackup
	for rows.Next() {
		var b VolumeBackup
		if err := rows.Scan(&b.ID, &b.VolumeName, &b.UserID, &b.S3Key, &b.SizeBytes, &b.SHA256, &b.ConsistencyMode, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetVolumeBackup returns a single backup by ID.
func (s *Store) GetVolumeBackup(ctx context.Context, userID, backupID string) (*VolumeBackup, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var b VolumeBackup
	err := s.db.QueryRowContext(
		ctx, `SELECT id, volume_name, user_id, s3_key, size_bytes, sha256, consistency_mode, created_at
		 FROM volume_backups WHERE id = ? AND user_id = ?`, backupID, userID).Scan(
		&b.ID, &b.VolumeName, &b.UserID, &b.S3Key, &b.SizeBytes, &b.SHA256, &b.ConsistencyMode, &b.CreatedAt)
	if err != nil {
		return nil, noRows(err, "backup %q not found", backupID)
	}
	return &b, nil
}

// DeleteVolumeBackup removes a backup record.
func (s *Store) DeleteVolumeBackup(ctx context.Context, userID, backupID string) error {
	return s.propose(ctx, cmdDeleteVolumeBackup, commandV1, ownedIDArgs{UserID: userID, ID: backupID}, nil)
}

func applyDeleteVolumeBackup(ctx context.Context, tx *sql.Tx, _ CommandHeader, a ownedIDArgs) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM volume_backups WHERE id = ? AND user_id = ?`, a.ID, a.UserID)
	return err
}

// OldestVolumeBackups returns the oldest backups beyond the retention count.
func (s *Store) OldestVolumeBackups(ctx context.Context, userID, volumeName string, keepCount int) ([]VolumeBackup, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(
		ctx, `SELECT id, volume_name, user_id, s3_key, size_bytes, sha256, consistency_mode, created_at
		 FROM volume_backups WHERE user_id = ? AND volume_name = ?
		 ORDER BY created_at DESC LIMIT -1 OFFSET ?`, userID, volumeName, keepCount)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VolumeBackup
	for rows.Next() {
		var b VolumeBackup
		if err := rows.Scan(&b.ID, &b.VolumeName, &b.UserID, &b.S3Key, &b.SizeBytes, &b.SHA256, &b.ConsistencyMode, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
