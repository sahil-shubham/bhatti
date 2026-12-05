package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

type SnapshotRecord struct {
	ID            string    `json:"id"`
	UserID        string    `json:"user_id"`
	Name          string    `json:"name"`
	SourceSandbox string    `json:"source_sandbox"`
	Node          string    `json:"-"`
	MemPath       string    `json:"-"`
	VMPath        string    `json:"-"`
	RootfsPath    string    `json:"-"`
	ConfigPath    string    `json:"-"`
	ManifestJSON  string    `json:"-"`
	SizeMB        int       `json:"size_mb"`
	CreatedAt     time.Time `json:"created_at"`

	// SourceRecordedAt is when the snapshot recorded Source and Substitution.
	// CreateSnapshot sets it on every snapshot taken or imported since they
	// were recorded — including one that recorded nothing (no grants, no CA,
	// an imported source) — so it, not their emptiness, says whether they are
	// the snapshot's own. nil: the snapshot predates them, and what its source
	// looked like is unknown but for the live source, if there still is one.
	SourceRecordedAt *time.Time `json:"-"`
	// Source is what the source sandbox's record held when the snapshot was
	// taken: the spec a resume records for the VM it restores, beyond the
	// vCPUs and RAM the engine's manifest carries. Zero for an imported
	// snapshot, whose source is on another host.
	Source SnapshotSource `json:"-"`
	// Substitution is the credential-substitution state the snapshot's guest
	// carries, kept so every resume can give its sandbox the same even after
	// the source is gone. Host-local by design (secrets are per host): it is
	// not in the manifest, so an export never carries it. GetSnapshot loads
	// it; ListSnapshots does not.
	Substitution SnapshotSubstitution `json:"-"`
}

// SnapshotSource is the part of a sandbox's record a snapshot of it keeps.
type SnapshotSource struct {
	Image      string
	DiskSizeMB int
	HasInit    bool
}

// SnapshotGrant is a secret grant the source held when a snapshot was taken:
// what a resume (or fork) copies into a grant of the new sandbox's own.
type SnapshotGrant struct {
	SecretName  string
	Hosts       []string
	Placeholder string
	ExpiresAt   *time.Time
}

// SnapshotSubstitution is the CA a snapshot's guest trusts (SandboxID is
// unused) and the placeholders in its environment, as live grants.
type SnapshotSubstitution struct {
	CA     *SandboxCA
	Grants []SnapshotGrant
}

const snapshotCols = `id, user_id, name, source_sandbox, mem_path, vm_path,
	rootfs_path, config_path, manifest_json, size_mb, created_at,
	source_image, source_disk_size_mb, source_has_init, source_recorded_at`

// CreateSnapshot records snap and, with it, what it holds in Source and
// Substitution, all or nothing.
func (s *Store) CreateSnapshot(ctx context.Context, snap SnapshotRecord) error {
	return s.propose(ctx, cmdCreateSnapshot, commandV1, snapshotArgs(snap), nil)
}

// CreateSnapshotWithCopy records an owned snapshot and its durable original
// in the same command, so placement never sees a record without a source.
func (s *Store) CreateSnapshotWithCopy(ctx context.Context, snap SnapshotRecord, size int64) error {
	return s.propose(ctx, cmdCreateSnapshot, commandV2, createSnapshotCopyArgs{snapshotArgs(snap), size}, nil)
}

func snapshotArgs(snap SnapshotRecord) createSnapshotArgs {
	a := createSnapshotArgs{
		ID: snap.ID, UserID: snap.UserID, Name: snap.Name, SourceSandbox: snap.SourceSandbox,
		MemPath: snap.MemPath, VMPath: snap.VMPath, RootfsPath: snap.RootfsPath, ConfigPath: snap.ConfigPath,
		ManifestJSON: snap.ManifestJSON, SizeMB: snap.SizeMB, CreatedAt: snap.CreatedAt.UTC(),
		Source: snap.Source,
	}
	if ca := snap.Substitution.CA; ca != nil {
		a.CA = &snapshotCAArgs{CertPEM: ca.CertPEM, KeyEnc: ca.KeyEnc, CreatedAt: ca.CreatedAt.UTC()}
	}
	if grants := snap.Substitution.Grants; len(grants) != 0 {
		a.Grants = make([]snapshotGrantArgs, len(grants))
		for i, g := range grants {
			a.Grants[i] = snapshotGrantArgs{
				SecretName: g.SecretName, Hosts: g.Hosts, Placeholder: g.Placeholder, ExpiresAt: utcGrantTime(g.ExpiresAt),
			}
		}
	}
	return a
}

type createSnapshotArgs struct {
	ID, UserID, Name, SourceSandbox                       string
	MemPath, VMPath, RootfsPath, ConfigPath, ManifestJSON string
	SizeMB                                                int
	CreatedAt                                             time.Time
	Source                                                SnapshotSource
	CA                                                    *snapshotCAArgs
	Grants                                                []snapshotGrantArgs
}

type createSnapshotCopyArgs struct {
	Record createSnapshotArgs
	Size   int64
}

func applyCreateSnapshotWithCopy(ctx context.Context, tx *sql.Tx, h CommandHeader, a createSnapshotCopyArgs) error {
	if h.Proposer == "" {
		return wrap(ErrConflict, "snapshot source must be a member")
	}
	if err := applyCreateSnapshot(ctx, tx, h, a.Record); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET node = ? WHERE id = ?`, h.Proposer, a.Record.ID); err != nil {
		return err
	}
	at := now(ctx).Format(snapshotCopyTime)
	_, err := tx.ExecContext(ctx, `INSERT INTO snapshot_copies (snapshot_id, node, state, size, created_at, updated_at)
		VALUES (?, ?, 'ready', ?, ?, ?)`, a.Record.ID, h.Proposer, a.Size, at, at)
	return err
}

type snapshotCAArgs struct {
	CertPEM   string
	KeyEnc    []byte
	CreatedAt time.Time
}

type snapshotGrantArgs struct {
	SecretName, Placeholder string
	Hosts                   []string
	ExpiresAt               *string
}

func applyCreateSnapshot(ctx context.Context, tx *sql.Tx, _ CommandHeader, snap createSnapshotArgs) error {
	hasInit := 0
	if snap.Source.HasInit {
		hasInit = 1
	}
	recordedAt := now(ctx)
	if _, err := tx.ExecContext(
		ctx, `INSERT INTO snapshots (`+snapshotCols+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		snap.ID, snap.UserID, snap.Name, snap.SourceSandbox,
		snap.MemPath, snap.VMPath, snap.RootfsPath, snap.ConfigPath,
		snap.ManifestJSON, snap.SizeMB, snap.CreatedAt.Format("2006-01-02T15:04:05.000000000Z"),
		snap.Source.Image, snap.Source.DiskSizeMB, hasInit, recordedAt,
	); err != nil {
		return classify(err)
	}
	if ca := snap.CA; ca != nil {
		created := ca.CreatedAt
		if created.IsZero() {
			created = recordedAt
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_cas (snapshot_id, user_id, cert_pem, key_enc, created_at)
			VALUES (?, ?, ?, ?, ?)`, snap.ID, snap.UserID, ca.CertPEM, ca.KeyEnc, created); err != nil {
			return fmt.Errorf("record snapshot CA: %w", err)
		}
	}
	for _, g := range snap.Grants {
		hosts := g.Hosts
		if hosts == nil {
			hosts = []string{}
		}
		hostsJSON, err := json.Marshal(hosts)
		if err != nil {
			return fmt.Errorf("marshal snapshot grant hosts: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_grants (snapshot_id, user_id, secret_name, hosts_json, placeholder, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)`, snap.ID, snap.UserID, g.SecretName, string(hostsJSON), g.Placeholder, g.ExpiresAt); err != nil {
			return fmt.Errorf("record snapshot grant: %w", err)
		}
	}
	return nil
}

func scanSnapshot(row scanner) (*SnapshotRecord, error) {
	var snap SnapshotRecord
	var hasInit int
	var recordedAt sql.NullTime
	// The DATETIME decoder accepts both RFC3339 and the legacy time.Time.String representation.
	if err := row.Scan(
		&snap.ID, &snap.UserID, &snap.Name, &snap.SourceSandbox,
		&snap.MemPath, &snap.VMPath, &snap.RootfsPath, &snap.ConfigPath,
		&snap.ManifestJSON, &snap.SizeMB, &snap.CreatedAt,
		&snap.Source.Image, &snap.Source.DiskSizeMB, &hasInit, &recordedAt,
		&snap.Node,
	); err != nil {
		return nil, err
	}
	snap.Source.HasInit = hasInit != 0
	if recordedAt.Valid {
		t := recordedAt.Time.UTC()
		snap.SourceRecordedAt = &t
	}
	return &snap, nil
}

func snapshotQuery(ctx context.Context, db rowQuerier) (string, error) {
	available, err := snapshotCopiesAvailable(ctx, db)
	if err != nil {
		return "", err
	}
	if !available {
		return `SELECT ` + snapshotCols + `, '' FROM snapshots WHERE user_id = ?`, nil
	}
	return `SELECT ` + snapshotCols + `, node FROM snapshots WHERE user_id = ?
		AND NOT EXISTS (SELECT 1 FROM snapshot_copies WHERE snapshot_id = snapshots.id AND state = 'deleting')`, nil
}

// GetSnapshot retrieves a snapshot by user and name, with its Substitution.
func (s *Store) GetSnapshot(ctx context.Context, userID, name string) (*SnapshotRecord, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	query, err := snapshotQuery(ctx, s.db)
	if err != nil {
		return nil, err
	}
	snap, err := scanSnapshot(s.db.QueryRowContext(ctx, query+` AND name = ?`, userID, name))
	if err != nil {
		return nil, noRows(err, "snapshot %q not found", name)
	}
	if snap.Substitution, err = snapshotSubstitution(ctx, s.db, snap.ID); err != nil {
		return nil, err
	}
	return snap, nil
}

func snapshotSubstitution(ctx context.Context, db *sql.DB, snapshotID string) (SnapshotSubstitution, error) {
	var sub SnapshotSubstitution
	var ca SandboxCA
	err := db.QueryRowContext(ctx, `SELECT user_id, cert_pem, key_enc, created_at FROM snapshot_cas WHERE snapshot_id = ?`, snapshotID).
		Scan(&ca.UserID, &ca.CertPEM, &ca.KeyEnc, &ca.CreatedAt)
	switch {
	case err == nil:
		ca.CreatedAt = ca.CreatedAt.UTC()
		sub.CA = &ca
	case !errors.Is(err, sql.ErrNoRows):
		return sub, fmt.Errorf("get snapshot CA: %w", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT secret_name, hosts_json, placeholder, expires_at FROM snapshot_grants
		WHERE snapshot_id = ? ORDER BY secret_name, placeholder`, snapshotID)
	if err != nil {
		return sub, fmt.Errorf("get snapshot grants: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var g SnapshotGrant
		var hostsJSON string
		var expiresAt sql.NullTime
		if err := rows.Scan(&g.SecretName, &hostsJSON, &g.Placeholder, &expiresAt); err != nil {
			return sub, fmt.Errorf("scan snapshot grant: %w", err)
		}
		if err := json.Unmarshal([]byte(hostsJSON), &g.Hosts); err != nil {
			return sub, fmt.Errorf("parse snapshot grant hosts: %w", err)
		}
		if expiresAt.Valid {
			t := expiresAt.Time.UTC()
			g.ExpiresAt = &t
		}
		sub.Grants = append(sub.Grants, g)
	}
	if err := rows.Err(); err != nil {
		return sub, fmt.Errorf("iterate snapshot grants: %w", err)
	}
	return sub, nil
}

// ListSnapshots returns all snapshots for a user, without their Substitution.
func (s *Store) ListSnapshots(ctx context.Context, userID string) ([]SnapshotRecord, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	query, err := snapshotQuery(ctx, s.db)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SnapshotRecord
	for rows.Next() {
		snap, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *snap)
	}
	// Old and new timestamp encodings cannot be ordered as one SQL text column.
	sort.SliceStable(out, func(i, j int) bool { return out[j].CreatedAt.Before(out[i].CreatedAt) })
	return out, rows.Err()
}

// DeleteSnapshot removes a snapshot record and the CA and grants it kept.
func (s *Store) DeleteSnapshot(ctx context.Context, userID, name string) error {
	return s.propose(ctx, cmdDeleteSnapshot, commandV1, ownedNameArgs{UserID: userID, Name: name}, nil)
}

func applyDeleteSnapshot(ctx context.Context, tx *sql.Tx, _ CommandHeader, a ownedNameArgs) error {
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM snapshots WHERE user_id = ? AND name = ?`, a.UserID, a.Name).Scan(&id); err != nil {
		return noRows(err, "snapshot %q not found", a.Name)
	}
	return deleteSnapshotRecord(ctx, tx, id)
}

func deleteSnapshotRecord(ctx context.Context, tx *sql.Tx, id string) error {
	for _, stmt := range []string{
		`DELETE FROM snapshot_cas WHERE snapshot_id = ?`,
		`DELETE FROM snapshot_grants WHERE snapshot_id = ?`,
		`DELETE FROM snapshots WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
			return err
		}
	}
	return nil
}

// ==========================================================================
// v0.3 Tasks (async operations)
// ==========================================================================
