package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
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
	Lease                  time.Duration `json:",omitempty"`
	SiblingNetwork         bool          `json:",omitempty"`
}

type reservationV3Args struct {
	Reservation
	Candidates []string `json:",omitempty"`
}

const cmdExpireReservations = "sandbox.expire_reservations"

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
	if r.Lease > 0 {
		return s.propose(ctx, cmdReserveSandbox, commandV2, r, nil)
	}
	return s.propose(ctx, cmdReserveSandbox, commandV1, r, nil)
}

// ReserveSandboxWithPlacement chooses and reserves a member in one committed
// command. If a peer still needs v2, no proposal is made and supported is false.
func (s *Store) ReserveSandboxWithPlacement(ctx context.Context, r Reservation, candidates []string) (node string, supported bool, err error) {
	key := commandKey{cmdReserveSandbox, commandV3}
	handler, err := s.commandForProposal(key)
	if err != nil {
		var pending *ClusterUpgradePending
		if errors.As(err, &pending) {
			return "", false, nil
		}
		return "", false, err
	}
	r.Node = ""
	err = s.proposeAllowed(ctx, key, handler, reservationV3Args{Reservation: r, Candidates: candidates}, &node)
	return node, true, err
}

func applyReservePlacedSandbox(ctx context.Context, tx *sql.Tx, _ CommandHeader, r Reservation) error {
	return reserveOnMember(ctx, tx, r)
}

func applyReserveWithPlacement(ctx context.Context, tx *sql.Tx, _ CommandHeader, r reservationV3Args) (string, error) {
	if err := checkSandboxReservation(ctx, tx, r.Reservation); err != nil {
		return "", err
	}
	var pinned string
	if r.SiblingNetwork {
		// A sibling boot may pin the user after the ingress picked its
		// candidates. Unstamped pins belong to the original member.
		var first, last sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT MIN(owner), MAX(owner) FROM (
			SELECT CASE WHEN node = '' THEN `+originalMemberSQL+` ELSE node END AS owner
			FROM sandboxes WHERE created_by = ? AND `+siblingSandboxSQL+`)`, r.UserID).Scan(&first, &last)
		if err != nil {
			return "", err
		}
		if first != last {
			return "", &SandboxCapacityUnavailable{}
		}
		pinned = first.String
	}

	var best placementCandidate
	for _, node := range r.Candidates {
		if pinned != "" && node != pinned {
			continue
		}
		load, err := fittingMemberLoad(ctx, tx, node, r.CPUs, r.MemoryMB)
		if err != nil {
			return "", err
		}
		if load.threads == 0 {
			continue
		}
		choice := placementCandidate{node, load.used.cpuFractionAfter(r.CPUs, load.threads), load.freeMemory}
		if best.name == "" || comparePlacement(best, choice) > 0 {
			best = choice
		}
	}
	if best.name == "" {
		return "", &SandboxCapacityUnavailable{}
	}
	r.Node = best.name
	return best.name, insertPlacedReservation(ctx, tx, r.Reservation)
}

// CheckSandboxReservation reads name and quota when placement cannot reach
// reserve apply. Apply remains authoritative for any boot that may proceed.
func (s *Store) CheckSandboxReservation(ctx context.Context, r Reservation) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	return checkSandboxReservation(ctx, s.db, r)
}

func checkSandboxReservation(ctx context.Context, db rowQuerier, r Reservation) error {
	var id, status string
	err := db.QueryRowContext(ctx, `SELECT id, status FROM sandboxes
		WHERE created_by = ? AND name = ? AND status NOT IN ('destroyed', 'destroying')`, r.UserID, r.Name).Scan(&id, &status)
	if err == nil {
		return &SandboxNameConflict{Name: r.Name, ID: id, Creating: status == "creating"}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check sandbox name: %w", err)
	}
	count, err := countUserSandboxes(ctx, db, r.UserID)
	if err != nil {
		return fmt.Errorf("count sandboxes: %w", err)
	}
	if count >= r.MaxSandboxes {
		return &SandboxQuotaExceeded{Count: count, Max: r.MaxSandboxes}
	}
	return nil
}

func applyReserveSandbox(ctx context.Context, tx *sql.Tx, _ CommandHeader, r Reservation) error {
	if err := checkSandboxReservation(ctx, tx, r); err != nil {
		return err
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
	_, err := tx.ExecContext(ctx, `INSERT INTO sandboxes
		(id, name, engine_id, status, created_by, created_at, node, cpus, memory_mb)
		VALUES (?, ?, ?, 'creating', ?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.EngineID, r.UserID, now(ctx), r.Node, r.CPUs, r.MemoryMB)
	if err != nil {
		return classify(err)
	}
	return nil
}

const memberSandboxOwnerSQL = `node = ? OR (node = '' AND ? = ` + originalMemberSQL + `)`

type fittingMember struct {
	used                NodeLoad
	threads, freeMemory int
}

// A zero thread count means this member cannot take the reservation.
func fittingMemberLoad(ctx context.Context, tx *sql.Tx, node string, cpus float64, memoryMB int) (fittingMember, error) {
	var m fittingMember
	var vcpuBudget, memoryBudget int
	err := tx.QueryRowContext(ctx, `SELECT threads, vcpu_budget, memory_budget_mb FROM members
		WHERE name = ? AND role = 'member' AND threads > 0 AND NOT cordoned AND NOT down`,
		node).Scan(&m.threads, &vcpuBudget, &memoryBudget)
	if errors.Is(err, sql.ErrNoRows) {
		return fittingMember{}, nil
	}
	if err != nil {
		return fittingMember{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT `+nodeAllocationSQL+` FROM sandboxes
		WHERE (`+memberSandboxOwnerSQL+`) AND `+nodeActiveSQL, node, node).Scan(&m.used.VCPUs, &m.used.MemoryMB); err != nil {
		return fittingMember{}, fmt.Errorf("count node capacity: %w", err)
	}
	if !m.used.fits(cpus, memoryMB, vcpuBudget, memoryBudget) {
		return fittingMember{}, nil
	}
	m.freeMemory = memoryBudget - m.used.MemoryMB
	return m, nil
}

func reserveOnMember(ctx context.Context, tx *sql.Tx, r Reservation) error {
	if err := checkSandboxReservation(ctx, tx, r); err != nil {
		return err
	}
	load, err := fittingMemberLoad(ctx, tx, r.Node, r.CPUs, r.MemoryMB)
	if err != nil {
		return err
	}
	if load.threads == 0 {
		return &SandboxCapacityUnavailable{}
	}

	if r.SiblingNetwork {
		// In-flight boots must participate or concurrent first requests can
		// establish the same user's sibling network on different members.
		var other bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sandboxes
			WHERE created_by = ? AND NOT (`+memberSandboxOwnerSQL+`) AND `+siblingSandboxSQL+`)`,
			r.UserID, r.Node, r.Node).Scan(&other)
		if err != nil {
			return err
		}
		if other {
			return &SandboxCapacityUnavailable{}
		}
	}
	return insertPlacedReservation(ctx, tx, r)
}

func insertPlacedReservation(ctx context.Context, tx *sql.Tx, r Reservation) error {
	policy := ""
	if r.SiblingNetwork {
		policy = `{"siblings":"allow"}`
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO sandboxes
		(id, name, engine_id, status, created_by, created_at, node, cpus, memory_mb, lease_expires, net_policy)
		VALUES (?, ?, ?, 'creating', ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.EngineID, r.UserID, now(ctx), r.Node, r.CPUs, r.MemoryMB,
		now(ctx).Add(r.Lease).Format(joinTokenTime), policy)
	return classify(err)
}

// SandboxReservationPending checks the specific reservation a caller lost to.
// A read avoids competing with that boot's commit for SQLite's writer lock.
func (s *Store) SandboxReservationPending(ctx context.Context, id string) (bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sandboxes WHERE id = ? AND status = 'creating')`, id).Scan(&pending)
	return pending, err
}

// GetSandboxReservation reads a boot reservation on its authenticated owner.
func (s *Store) GetSandboxReservation(ctx context.Context, id, node, userID string) (Reservation, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	r := Reservation{ID: id, Node: node, UserID: userID}
	err := s.db.QueryRowContext(ctx, `SELECT name, engine_id, cpus, memory_mb FROM sandboxes
		WHERE id = ? AND node = ? AND created_by = ? AND status = 'creating'`,
		id, node, userID).Scan(&r.Name, &r.EngineID, &r.CPUs, &r.MemoryMB)
	return r, noRows(err, "sandbox reservation %q not found", id)
}

// CommitSandbox publishes the boot result and sets sb.CreatedAt to the time
// it became visible, as the pre-reservation insert did. The admitted owner,
// name and resources stay the same.
func (s *Store) CommitSandbox(ctx context.Context, sb *Sandbox) error {
	var createdAt time.Time
	if err := s.propose(ctx, cmdCommitSandbox, commandV1, newSandboxBootArgs(sb), &createdAt); err != nil {
		return err
	}
	sb.CreatedAt = createdAt
	return nil
}

func applyCommitSandbox(ctx context.Context, tx *sql.Tx, _ CommandHeader, sb sandboxBootArgs) (time.Time, error) {
	labelsJSON, err := marshalLabels(sb.Labels)
	if err != nil {
		return time.Time{}, err
	}
	meta := string(sb.EngineMeta)
	if meta == "" {
		meta = "{}"
	}
	createdAt := now(ctx)
	res, err := tx.ExecContext(ctx, `UPDATE sandboxes SET template_id = ?, engine_id = ?,
		status = ?, ip = ?, engine_meta_json = ?, created_at = ?, keep_hot = ?,
		disk_size_mb = ?, image = ?, labels = ?, net_policy = ?, has_init = ?
		WHERE id = ? AND status = 'creating'`, sb.TemplateID, sb.EngineID, sb.Status, sb.IP,
		meta, createdAt, sb.KeepHot, sb.DiskSizeMB, sb.Image, labelsJSON, string(sb.NetPolicy), sb.HasInit, sb.ID)
	if err != nil {
		return time.Time{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return time.Time{}, wrap(ErrNotFound, "sandbox reservation %q not found", sb.ID)
	}
	return createdAt, nil
}

// ReleaseSandbox only removes an uncommitted row. Its attachments and boot
// credentials go in the same transaction so neither a second create nor a
// crash can leave them behind under a nonexistent sandbox ID.
func (s *Store) ReleaseSandbox(ctx context.Context, id string) error {
	return s.propose(ctx, cmdReleaseSandbox, commandV1, id, nil)
}

func applyReleaseSandbox(ctx context.Context, tx *sql.Tx, _ CommandHeader, id string) error {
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
	return nil
}

const expiredReservationSQL = `status = 'creating'
	AND (lease_expires <= ? OR node IN (SELECT name FROM members WHERE down))`

// HasExpiredReservations avoids churning the Raft log when no boot needs reaping.
func (s *Store) HasExpiredReservations(ctx context.Context) (bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	db, err := schemaVersion(ctx, s.db, len(migrations))
	if err != nil || db < placementSchemaVersion {
		return false, err
	}
	var found bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sandboxes WHERE `+expiredReservationSQL+`)`,
		now(ctx).Format(joinTokenTime)).Scan(&found)
	return found, err
}

func (s *Store) ExpireReservations(ctx context.Context) error {
	return s.propose(ctx, cmdExpireReservations, commandV1, struct{}{}, nil)
}

func applyExpireReservations(ctx context.Context, tx *sql.Tx, _ CommandHeader, _ struct{}) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sandboxes WHERE `+expiredReservationSQL+` ORDER BY id`,
		now(ctx).Format(joinTokenTime))
	if err != nil {
		return err
	}
	defer rows.Close()
	var expired []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		expired = append(expired, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range expired {
		if err := applyReleaseSandbox(ctx, tx, CommandHeader{}, id); err != nil {
			return err
		}
	}
	return nil
}
