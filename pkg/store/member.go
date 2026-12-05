package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Member is a node's persisted identity and build capabilities.
type Member struct {
	Name            string         `json:"name"`
	Address         string         `json:"address"`
	Role            string         `json:"role"`
	Version         string         `json:"version"`
	CommandVersions map[string]int `json:"command_versions"`
	Cordoned        bool           `json:"cordoned"`
	JoinedAt        time.Time      `json:"joined_at"`
	SchemaVersion   int            `json:"schema_version"` // highest schema supported by the member's build
}

type memberArgs struct {
	Name, Address, Role, Version string
	CommandVersions              map[string]int
	Cordoned                     bool
	JoinedAt                     time.Time
	SchemaVersion                int
}

// UpsertMember records a member's identity and capabilities. Re-advertising
// a build must not undo a cordon or reset the time the member joined.
func (s *Store) UpsertMember(ctx context.Context, m Member) error {
	m.JoinedAt = m.JoinedAt.UTC()
	return s.propose(ctx, cmdUpsertMember, commandV1, memberArgs(m), nil)
}

// EnrollMember claims a new member name and address atomically. Competing
// join handlers must not both be able to issue a certificate for that name.
func (s *Store) EnrollMember(ctx context.Context, m Member) error {
	m.JoinedAt = m.JoinedAt.UTC()
	return s.propose(ctx, cmdEnrollMember, commandV1, memberArgs(m), nil)
}

const insertMember = `INSERT INTO members
	(name, address, role, version, command_versions, cordoned, joined_at, schema_version)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

func applyEnrollMember(ctx context.Context, tx *sql.Tx, _ CommandHeader, m memberArgs) error {
	return writeMember(ctx, tx, insertMember, m)
}

func applyUpsertMember(ctx context.Context, tx *sql.Tx, _ CommandHeader, m memberArgs) error {
	return writeMember(ctx, tx, insertMember+` ON CONFLICT(name) DO UPDATE SET
		address = excluded.address, role = excluded.role, version = excluded.version,
		command_versions = excluded.command_versions, schema_version = excluded.schema_version`, m)
}

func writeMember(ctx context.Context, tx *sql.Tx, query string, m memberArgs) error {
	versions, err := json.Marshal(m.CommandVersions)
	if err != nil {
		return err
	}
	joined := m.JoinedAt
	if joined.IsZero() {
		joined = now(ctx)
	}
	_, err = tx.ExecContext(ctx, query, m.Name, m.Address, m.Role, m.Version, string(versions), m.Cordoned, joined, m.SchemaVersion)
	return classify(err)
}

type cordonMemberArgs struct {
	Name     string
	Cordoned bool
}

// SetMemberCordoned updates a member's eligibility for new work.
func (s *Store) SetMemberCordoned(ctx context.Context, name string, cordoned bool) error {
	return s.propose(ctx, cmdSetMemberCordon, commandV1, cordonMemberArgs{Name: name, Cordoned: cordoned}, nil)
}

func applySetMemberCordoned(ctx context.Context, tx *sql.Tx, _ CommandHeader, a cordonMemberArgs) error {
	res, err := tx.ExecContext(ctx, `UPDATE members SET cordoned = ? WHERE name = ?`, a.Cordoned, a.Name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return wrap(ErrNotFound, "member %q not found", a.Name)
	}
	return nil
}

// RemoveMember drops a member from the replica's membership view.
func (s *Store) RemoveMember(ctx context.Context, name string) error {
	return s.propose(ctx, cmdRemoveMember, commandV1, name, nil)
}

func applyRemoveMember(ctx context.Context, tx *sql.Tx, _ CommandHeader, name string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM members WHERE name = ?`, name)
	return err
}

// ListMembers reads this replica's membership view, ordered by member name.
func (s *Store) ListMembers(ctx context.Context) ([]Member, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT name, address, role, version, command_versions,
		cordoned, joined_at, schema_version FROM members ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []Member
	for rows.Next() {
		var m Member
		var versions []byte
		if err := rows.Scan(&m.Name, &m.Address, &m.Role, &m.Version, &versions, &m.Cordoned, &m.JoinedAt, &m.SchemaVersion); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(versions, &m.CommandVersions); err != nil {
			return nil, fmt.Errorf("store: read member %q command versions: %w", m.Name, err)
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

type createJoinTokenArgs struct {
	SecretHash, Role string
	ExpiresAt        time.Time
}

// A fixed-width UTC timestamp makes SQLite text comparison preserve instant
// order even at subsecond boundaries (unlike variable-width RFC3339Nano).
const joinTokenTime = "2006-01-02T15:04:05.000000000Z"

// CreateJoinToken records a join credential by hash; the bearer secret never
// enters the store or its replicated log.
func (s *Store) CreateJoinToken(ctx context.Context, secretHash, role string, expires time.Time) error {
	return s.propose(ctx, cmdCreateJoinToken, commandV1, createJoinTokenArgs{
		SecretHash: secretHash, Role: role, ExpiresAt: expires.UTC(),
	}, nil)
}

func applyCreateJoinToken(ctx context.Context, tx *sql.Tx, _ CommandHeader, a createJoinTokenArgs) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO join_tokens (secret_hash, role, expires_at) VALUES (?, ?, ?)`,
		a.SecretHash, a.Role, a.ExpiresAt.Format(joinTokenTime))
	return classify(err)
}

// ConsumeJoinToken returns the stored role once. Expired, used and unknown
// credentials all return ErrNotFound.
func (s *Store) ConsumeJoinToken(ctx context.Context, secretHash string) (string, error) {
	var role string
	err := s.propose(ctx, cmdConsumeJoinToken, commandV1, secretHash, &role)
	return role, err
}

func applyConsumeJoinToken(ctx context.Context, tx *sql.Tx, _ CommandHeader, secretHash string) (string, error) {
	var role string
	err := tx.QueryRowContext(ctx, `UPDATE join_tokens SET used_at = ?1
		WHERE secret_hash = ?2 AND used_at IS NULL AND expires_at > ?1 RETURNING role`,
		now(ctx).Format(joinTokenTime), secretHash).Scan(&role)
	return role, classify(err)
}

// StampNode assigns existing standalone resources to the first cluster member
// without moving any already-owned resources.
func (s *Store) StampNode(ctx context.Context, node string) error {
	return s.propose(ctx, cmdStampNode, commandV1, node, nil)
}

func applyStampNode(ctx context.Context, tx *sql.Tx, _ CommandHeader, node string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sandboxes SET node = ? WHERE node = ''`, node); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE volumes_v2 SET node = ? WHERE node = ''`, node)
	return err
}

// HasJoinResources reports whether replacing this database with a cluster
// snapshot would leave standalone resources untracked. Include in-flight
// reservations and assets with no current owner. Built-in images can be
// registered again from the installation's tier files.
func (s *Store) HasJoinResources(ctx context.Context) (bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM sandboxes WHERE status != 'destroyed'
		UNION ALL SELECT 1 FROM volumes
		UNION ALL SELECT 1 FROM volumes_v2
		UNION ALL SELECT 1 FROM snapshots
		UNION ALL SELECT 1 FROM images WHERE user_id != '' OR source != 'built-in'
	)`).Scan(&found)
	return found, err
}
