package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type PublishRule struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandbox_id"`
	UserID    string    `json:"user_id"`
	Port      int       `json:"port"`
	Alias     string    `json:"alias"`
	CreatedAt time.Time `json:"created_at"`
}

// CreatePublishRule inserts a new publish rule. Two unique constraints can
// refuse it and both are ErrConflict: the alias is taken, or the sandbox
// already publishes the port. The message says which.
func (s *Store) CreatePublishRule(ctx context.Context, rule PublishRule) error {
	return s.propose(ctx, cmdCreatePublishRule, commandV1, publishRuleArgs{
		ID: rule.ID, SandboxID: rule.SandboxID, UserID: rule.UserID, Alias: rule.Alias, Port: rule.Port,
	}, nil)
}

type publishRuleArgs struct {
	ID, SandboxID, UserID, Alias string
	Port                         int
}

func applyCreatePublishRule(ctx context.Context, tx *sql.Tx, _ CommandHeader, rule publishRuleArgs) error {
	_, err := tx.ExecContext(
		ctx, `INSERT INTO publish_rules (id, sandbox_id, user_id, port, alias, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		rule.ID, rule.SandboxID, rule.UserID, rule.Port, rule.Alias, now(ctx).Format(time.DateTime),
	)
	err = classify(err)
	if !errors.Is(err, ErrConflict) {
		return err
	}
	// The driver names the violated constraint only in its message text, so
	// ask the table which one holds.
	var aliasTaken, portTaken bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publish_rules WHERE alias = ?),
		EXISTS(SELECT 1 FROM publish_rules WHERE sandbox_id = ? AND port = ?)`,
		rule.Alias, rule.SandboxID, rule.Port).Scan(&aliasTaken, &portTaken); err != nil {
		return err
	}
	switch {
	case aliasTaken:
		return wrap(ErrConflict, "alias %q is already taken", rule.Alias)
	case portTaken:
		return wrap(ErrConflict, "port %d is already published for this sandbox", rule.Port)
	}
	return err
}

// GetPublishRuleByAlias looks up a publish rule by its public alias.
func (s *Store) GetPublishRuleByAlias(ctx context.Context, alias string) (*PublishRule, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var r PublishRule
	err := s.db.QueryRowContext(
		ctx, `SELECT id, sandbox_id, user_id, port, alias, created_at
		 FROM publish_rules WHERE alias = ?`, alias,
	).Scan(&r.ID, &r.SandboxID, &r.UserID, &r.Port, &r.Alias, &r.CreatedAt)
	if err != nil {
		return nil, noRows(err, "no publish rule for alias %q", alias)
	}
	return &r, nil
}

// ListPublishRules returns all publish rules for a sandbox.
func (s *Store) ListPublishRules(ctx context.Context, sandboxID string) ([]PublishRule, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(
		ctx, `SELECT id, sandbox_id, user_id, port, alias, created_at
		 FROM publish_rules WHERE sandbox_id = ?`, sandboxID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []PublishRule
	for rows.Next() {
		var r PublishRule
		if err := rows.Scan(&r.ID, &r.SandboxID, &r.UserID, &r.Port, &r.Alias, &r.CreatedAt); err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

// ListUserPublishRules returns all publish rules for sandboxes owned by a user.
func (s *Store) ListUserPublishRules(ctx context.Context, userID string) ([]PublishRule, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(
		ctx, `SELECT id, sandbox_id, user_id, port, alias, created_at
		 FROM publish_rules WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []PublishRule
	for rows.Next() {
		var r PublishRule
		if err := rows.Scan(&r.ID, &r.SandboxID, &r.UserID, &r.Port, &r.Alias, &r.CreatedAt); err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

// DeletePublishRule removes a publish rule scoped to user + sandbox + port.
func (s *Store) DeletePublishRule(ctx context.Context, userID, sandboxID string, port int) error {
	return s.propose(ctx, cmdDeletePublishRule, commandV1, deletePublishArgs{UserID: userID, SandboxID: sandboxID, Port: port}, nil)
}

type deletePublishArgs struct {
	UserID, SandboxID string
	Port              int
}

func applyDeletePublishRule(ctx context.Context, tx *sql.Tx, _ CommandHeader, a deletePublishArgs) error {
	res, err := tx.ExecContext(
		ctx, `DELETE FROM publish_rules WHERE user_id = ? AND sandbox_id = ? AND port = ?`,
		a.UserID, a.SandboxID, a.Port,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return wrap(ErrNotFound, "no publish rule for port %d on this sandbox", a.Port)
	}
	return nil
}

// DeletePublishRulesForSandbox removes all publish rules for a sandbox.
func (s *Store) DeletePublishRulesForSandbox(ctx context.Context, sandboxID string) (int64, error) {
	var n int64
	err := s.propose(ctx, cmdDeletePublishRulesForSandbox, commandV1, sandboxID, &n)
	return n, err
}

func applyDeletePublishRulesForSandbox(ctx context.Context, tx *sql.Tx, _ CommandHeader, sandboxID string) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM publish_rules WHERE sandbox_id = ?`, sandboxID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CleanupOrphanedPublishRules removes this node's dead sandboxes' rules.
func (s *Store) CleanupOrphanedPublishRules(ctx context.Context, node string) (int64, error) {
	var n int64
	err := s.propose(ctx, cmdCleanupOrphanedPublishRules, commandV1, node, &n)
	return n, err
}

func applyCleanupOrphanedPublishRules(ctx context.Context, tx *sql.Tx, _ CommandHeader, node string) (int64, error) {
	// A missing sandbox has no owner; its rule is safe to reap only on a
	// caught-up replica, with the check and deletion ordered by the log.
	res, err := tx.ExecContext(ctx, `
		DELETE FROM publish_rules AS r WHERE NOT EXISTS (
			SELECT 1 FROM sandboxes AS s WHERE s.id = r.sandbox_id
			AND (s.node NOT IN ('', ?) OR s.status NOT IN ('destroyed', 'unknown'))
		)`, node)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- Volume Backups ---
