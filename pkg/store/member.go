package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Member is a node's persisted identity and build capabilities.
type Member struct {
	Name            string         `json:"name"`
	Address         string         `json:"address"`
	Role            string         `json:"role"`
	Version         string         `json:"version"`
	CommandVersions map[string]int `json:"command_versions"`
	Features        map[string]int `json:"-"` // nil means a legacy record, not an empty advertisement
	Cordoned        bool           `json:"cordoned"`
	JoinedAt        time.Time      `json:"joined_at"`
	SchemaVersion   int            `json:"schema_version"` // highest schema supported by the member's build
	Threads         int            `json:"threads"`
	MemoryMB        int            `json:"memory_mb"`
	VCPUBudget      int            `json:"vcpu_budget"`
	MemoryBudgetMB  int            `json:"memory_budget_mb"`
	Down            bool           `json:"down"`
	DownSince       time.Time      `json:"down_since,omitzero"`
}

const (
	FeatureForwardAPI       = "forward.api"
	FeaturePlaceReservation = "place.reservation"
	FeatureThermalQuery     = "thermal.query"
)

// Keep the no-advertisement baseline frozen at v2.8.5. In particular, a
// future feature must not become enabled merely by updating the ingress.
var v285MemberFeatures = map[string]int{
	FeatureForwardAPI:       1,
	FeaturePlaceReservation: 1,
	FeatureThermalQuery:     1,
}

func (m Member) SupportsFeature(feature string, version int) bool {
	return supportsMemberFeature(m.Version, feature, version, m.Features != nil, m.Features[feature])
}

func supportsMemberFeature(build, feature string, required int, advertised bool, have int) bool {
	if !advertised {
		// Only infer support from releases whose member protocol is known.
		switch build {
		case "v2.8.5":
		case "v2.8.4":
			if feature == FeaturePlaceReservation {
				return false
			}
		case "v2.8.2", "v2.8.3":
			if feature != FeatureForwardAPI {
				return false
			}
		default:
			return false
		}
		have = v285MemberFeatures[feature]
	}
	return have >= required
}

const memberFeaturePrefix = "feature/"

func splitMemberFeatures(versions map[string]int) map[string]int {
	var features map[string]int
	for key, version := range versions {
		name, ok := strings.CutPrefix(key, memberFeaturePrefix)
		if !ok {
			continue
		}
		if features == nil {
			features = make(map[string]int)
		}
		if name != "" {
			features[name] = -version
		}
		delete(versions, key)
	}
	return features
}

type memberArgs struct {
	Name, Address, Role, Version string
	CommandVersions              map[string]int
	Cordoned                     bool
	JoinedAt                     time.Time
	SchemaVersion                int
}

func newMemberArgs(m Member) memberArgs {
	versions := m.CommandVersions
	if m.Features != nil {
		// Old replicas must apply and snapshot the exact same member row.
		// Use the existing integer map on the wire: legacy gates and joins
		// cannot mistake namespaced, nonpositive values for required command
		// versions (a missing command maps to zero).
		versions = make(map[string]int, len(m.CommandVersions)+len(m.Features)+1)
		for typ, version := range m.CommandVersions {
			versions[typ] = version
		}
		versions[memberFeaturePrefix] = 0 // distinguishes an empty advertisement from none
		for feature, version := range m.Features {
			versions[memberFeaturePrefix+feature] = -version
		}
	}
	return memberArgs{
		Name: m.Name, Address: m.Address, Role: m.Role, Version: m.Version,
		CommandVersions: versions, Cordoned: m.Cordoned, JoinedAt: m.JoinedAt.UTC(), SchemaVersion: m.SchemaVersion,
	}
}

// UpsertMember records a member's identity and capabilities. Re-advertising
// a build must not undo a cordon or reset the time the member joined.
func (s *Store) UpsertMember(ctx context.Context, m Member) error {
	return s.propose(ctx, cmdUpsertMember, commandV1, newMemberArgs(m), nil)
}

// EnrollMember claims a new member name and address atomically. Competing
// join handlers must not both be able to issue a certificate for that name.
func (s *Store) EnrollMember(ctx context.Context, m Member) error {
	return s.propose(ctx, cmdEnrollMember, commandV1, newMemberArgs(m), nil)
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
	return memberUpdated(res, err, a.Name)
}

const (
	cmdSetMemberCapacity = "member.capacity"
	cmdSetMemberDown     = "member.down"
)

type memberCapacityArgs struct {
	Name                       string
	Threads, MemoryMB          int
	VCPUBudget, MemoryBudgetMB int
}

func (s *Store) SetMemberCapacity(ctx context.Context, name string, threads, memMB, vcpuBudget, memBudgetMB int) error {
	return s.propose(ctx, cmdSetMemberCapacity, commandV1, memberCapacityArgs{
		Name: name, Threads: threads, MemoryMB: memMB, VCPUBudget: vcpuBudget, MemoryBudgetMB: memBudgetMB,
	}, nil)
}

func applySetMemberCapacity(ctx context.Context, tx *sql.Tx, _ CommandHeader, a memberCapacityArgs) error {
	res, err := tx.ExecContext(ctx, `UPDATE members SET threads = ?, memory_mb = ?, vcpu_budget = ?, memory_budget_mb = ?
		WHERE name = ?`, a.Threads, a.MemoryMB, a.VCPUBudget, a.MemoryBudgetMB, a.Name)
	return memberUpdated(res, err, a.Name)
}

type memberDownArgs struct {
	Name string
	Down bool
}

func (s *Store) SetMemberDown(ctx context.Context, name string, down bool) error {
	return s.propose(ctx, cmdSetMemberDown, commandV1, memberDownArgs{Name: name, Down: down}, nil)
}

func applySetMemberDown(ctx context.Context, tx *sql.Tx, _ CommandHeader, a memberDownArgs) error {
	res, err := tx.ExecContext(ctx, `UPDATE members SET down = ?,
		down_since = CASE WHEN ? THEN COALESCE(down_since, ?) ELSE NULL END WHERE name = ?`,
		a.Down, a.Down, now(ctx), a.Name)
	return memberUpdated(res, err, a.Name)
}

func memberUpdated(res sql.Result, err error, name string) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return wrap(ErrNotFound, "member %q not found", name)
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
	// Membership must stay readable while mixed-version replicas advertise
	// support for the migration itself.
	db, err := schemaVersion(ctx, s.db, len(migrations))
	if err != nil {
		return nil, err
	}
	extra := "0, 0, 0, 0, 0, NULL"
	if db >= placementSchemaVersion {
		extra = "threads, memory_mb, vcpu_budget, memory_budget_mb, down, down_since"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, address, role, version, command_versions,
		cordoned, joined_at, schema_version, `+extra+` FROM members ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []Member
	for rows.Next() {
		var m Member
		var versions []byte
		var downSince sql.NullTime
		if err := rows.Scan(&m.Name, &m.Address, &m.Role, &m.Version, &versions, &m.Cordoned, &m.JoinedAt, &m.SchemaVersion,
			&m.Threads, &m.MemoryMB, &m.VCPUBudget, &m.MemoryBudgetMB, &m.Down, &downSince); err != nil {
			return nil, err
		}
		m.DownSince = downSince.Time
		if err := json.Unmarshal(versions, &m.CommandVersions); err != nil {
			return nil, fmt.Errorf("store: read member %q command versions: %w", m.Name, err)
		}
		m.Features = splitMemberFeatures(m.CommandVersions)
		members = append(members, m)
	}
	return members, rows.Err()
}

// ServingMemberSupports checks a point lookup without decoding the full command
// registry on every forwarded API call. Down is returned from the same row.
func (s *Store) ServingMemberSupports(ctx context.Context, node, feature string, version int) (supported, down bool, err error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	db, err := schemaVersion(ctx, s.db, len(migrations))
	if err != nil {
		return false, false, err
	}
	downColumn := "0"
	if db >= placementSchemaVersion {
		downColumn = "down"
	}
	var build string
	var encoded sql.NullInt64
	// The marker is zero, so MIN returns the encoded feature version if
	// present, zero if explicitly absent, and NULL for a legacy row.
	err = s.db.QueryRowContext(ctx, `SELECT version, `+downColumn+`,
		(SELECT MIN(value) FROM json_each(command_versions) WHERE key IN (?, ?))
		FROM members WHERE name = ? AND role = 'member'`, memberFeaturePrefix, memberFeaturePrefix+feature, node).
		Scan(&build, &down, &encoded)
	if err != nil {
		return false, false, noRows(err, "member %q not found", node)
	}
	return supportsMemberFeature(build, feature, version, encoded.Valid, -int(encoded.Int64)), down, nil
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
	return s.propose(ctx, cmdStampNode, commandV2, node, nil)
}

func applyStampNode(ctx context.Context, tx *sql.Tx, _ CommandHeader, node string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sandboxes SET node = ? WHERE node = ''`, node); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE volumes_v2 SET node = ? WHERE node = ''`, node)
	return err
}

func applyStampNodeWithAssets(ctx context.Context, tx *sql.Tx, h CommandHeader, node string) error {
	if err := applyStampNode(ctx, tx, h, node); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE images SET node = ? WHERE node = '' AND source != 'built-in'`, node); err != nil {
		return err
	}
	return stampSnapshotNodes(ctx, tx, node)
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
