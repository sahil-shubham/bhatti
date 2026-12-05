package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type User struct {
	ID                    string    `json:"id"`
	Name                  string    `json:"name"`
	APIKeyHash            string    `json:"-"` // never serialized
	MaxSandboxes          int       `json:"max_sandboxes"`
	MaxCPUsPerSandbox     int       `json:"max_cpus_per_sandbox"`
	MaxMemoryMBPerSandbox int       `json:"max_memory_mb_per_sandbox"`
	SubnetIndex           int       `json:"subnet_index"`
	MaxVolumeStorageMB    int       `json:"max_volume_storage_mb"`
	MaxImages             int       `json:"max_images"`
	MaxSnapshots          int       `json:"max_snapshots"`
	CreatedAt             time.Time `json:"created_at"`
}

func (s *Store) CreateUser(ctx context.Context, u User) error {
	a := newUserArgs(u)
	a.SubnetIndex, a.CreatedAt = u.SubnetIndex, commandSQLiteTime(u.CreatedAt)
	return s.propose(ctx, cmdCreateUser, commandV1, a, nil)
}

type userArgs struct {
	ID, Name, APIKeyHash, CreatedAt                        string
	MaxSandboxes, MaxCPUsPerSandbox, MaxMemoryMBPerSandbox int
	SubnetIndex                                            int
}

func newUserArgs(u User) userArgs {
	return userArgs{
		ID: u.ID, Name: u.Name, APIKeyHash: u.APIKeyHash, MaxSandboxes: u.MaxSandboxes,
		MaxCPUsPerSandbox: u.MaxCPUsPerSandbox, MaxMemoryMBPerSandbox: u.MaxMemoryMBPerSandbox,
	}
}

func applyCreateUser(ctx context.Context, tx *sql.Tx, _ CommandHeader, u userArgs) error {
	_, err := tx.ExecContext(
		ctx, `INSERT INTO users (id, name, api_key_hash, max_sandboxes, max_cpus_per_sandbox, max_memory_mb_per_sandbox, subnet_index, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Name, u.APIKeyHash, u.MaxSandboxes, u.MaxCPUsPerSandbox, u.MaxMemoryMBPerSandbox, u.SubnetIndex, u.CreatedAt,
	)
	return classify(err)
}

const userSelectCols = `id, name, api_key_hash, max_sandboxes, max_cpus_per_sandbox, max_memory_mb_per_sandbox, subnet_index, COALESCE(max_volume_storage_mb, 20480), COALESCE(max_images, 10), COALESCE(max_snapshots, 5), created_at`

func scanUser(s scanner) (*User, error) {
	var u User
	err := s.Scan(&u.ID, &u.Name, &u.APIKeyHash, &u.MaxSandboxes, &u.MaxCPUsPerSandbox,
		&u.MaxMemoryMBPerSandbox, &u.SubnetIndex, &u.MaxVolumeStorageMB, &u.MaxImages,
		&u.MaxSnapshots, &u.CreatedAt)
	if err != nil {
		return nil, classify(err)
	}
	return &u, nil
}

// GetUserByKeyHash looks up a user by the SHA-256 hash of their API key.
func (s *Store) GetUserByKeyHash(ctx context.Context, hash string) (*User, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	row := s.db.QueryRowContext(ctx, `SELECT `+userSelectCols+` FROM users WHERE api_key_hash = ?`, hash)
	return scanUser(row)
}

// GetUser looks up a user by ID.
func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	row := s.db.QueryRowContext(ctx, `SELECT `+userSelectCols+` FROM users WHERE id = ?`, id)
	return scanUser(row)
}

// ListUsers returns all users.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT `+userSelectCols+` FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// DeleteUser removes a user. Fails if the user has active sandboxes or secrets.
func (s *Store) DeleteUser(ctx context.Context, id string) error {
	return s.propose(ctx, cmdDeleteUser, commandV1, id, nil)
}

func applyDeleteUser(ctx context.Context, tx *sql.Tx, _ CommandHeader, id string) error {
	count, err := countUserSandboxes(ctx, tx, id)
	if err != nil {
		return fmt.Errorf("store: count user sandboxes: %w", err)
	}
	if count < 0 {
		return fmt.Errorf("store: count user sandboxes: invalid count %d", count)
	}
	if count > 0 {
		return wrap(ErrInUse, "user has %d active sandbox(es) — destroy them first", count)
	}
	var secrets int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM secrets WHERE user_id = ?`, id).Scan(&secrets); err != nil {
		return fmt.Errorf("store: count user secrets: %w", err)
	}
	if secrets > 0 {
		return wrap(ErrInUse, "user has %d secret(s) — delete them first", secrets)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "user %q not found", id)
	}
	return nil
}

// CreateUserWithSubnet allocates the subnet under the same SQLite write lock
// as the insert, so another writer cannot observe and reuse the same maximum.
func (s *Store) CreateUserWithSubnet(ctx context.Context, u User) (int, error) {
	var subnet int
	err := s.propose(ctx, cmdCreateUserWithSubnet, commandV1, newUserArgs(u), &subnet)
	return subnet, err
}

func applyCreateUserWithSubnet(ctx context.Context, tx *sql.Tx, hdr CommandHeader, u userArgs) (int, error) {
	var maxIdx int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(subnet_index), 0) FROM users`).Scan(&maxIdx); err != nil {
		return 0, fmt.Errorf("store: next subnet index: %w", err)
	}
	if maxIdx < 0 || maxIdx >= int64(^uint(0)>>1) {
		return 0, fmt.Errorf("store: next subnet index: invalid maximum %d", maxIdx)
	}
	u.SubnetIndex = int(maxIdx) + 1
	u.CreatedAt = commandSQLiteTime(now(ctx))
	if err := applyCreateUser(ctx, tx, hdr, u); err != nil {
		return 0, err
	}
	return u.SubnetIndex, nil
}

// RotateUserKey updates a user's API key hash. Returns error if user not found.
func (s *Store) RotateUserKey(ctx context.Context, id, newKeyHash string) error {
	return s.propose(ctx, cmdRotateUserKey, commandV1, rotateUserKeyArgs{ID: id, Hash: newKeyHash}, nil)
}

type rotateUserKeyArgs struct{ ID, Hash string }

func applyRotateUserKey(ctx context.Context, tx *sql.Tx, _ CommandHeader, a rotateUserKeyArgs) error {
	res, err := tx.ExecContext(ctx, `UPDATE users SET api_key_hash = ? WHERE id = ?`, a.Hash, a.ID)
	if err != nil {
		return classify(err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "user %q not found", a.ID)
	}
	return nil
}

// --- Templates ---

func (s *Store) GetUserByName(ctx context.Context, name string) (*User, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var u User
	err := s.db.QueryRowContext(
		ctx, `SELECT id, name, api_key_hash, max_sandboxes, max_cpus_per_sandbox,
		 max_memory_mb_per_sandbox, subnet_index, created_at
		 FROM users WHERE name = ?`, name).Scan(
		&u.ID, &u.Name, &u.APIKeyHash, &u.MaxSandboxes, &u.MaxCPUsPerSandbox,
		&u.MaxMemoryMBPerSandbox, &u.SubnetIndex, &u.CreatedAt)
	if err != nil {
		return nil, noRows(err, "user %q not found", name)
	}
	return &u, nil
}

// ==========================================================================
// v0.3 Snapshots
// ==========================================================================
