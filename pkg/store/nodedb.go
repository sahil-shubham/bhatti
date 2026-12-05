package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// NodeDB holds facts about this member that must not enter the replicated store.
type NodeDB struct {
	db *sql.DB
}

// NewNodeDB opens node.db and imports legacy metrics on its first open.
func NewNodeDB(ctx context.Context, dataDir string) (*NodeDB, error) {
	ladder := []migration{
		{"member-local metrics", func(ctx context.Context, tx *sql.Tx) error {
			if err := execAll(ctx, tx, nodeMetricsSchema); err != nil {
				return err
			}
			return importLegacyMetrics(ctx, tx, filepath.Join(dataDir, "state.db"))
		}},
	}
	db, err := openSQLite(ctx, filepath.Join(dataDir, "node.db"), ladder)
	if err != nil {
		return nil, fmt.Errorf("open node.db: %w", err)
	}
	return &NodeDB{db: db}, nil
}

// Close closes the member-local database.
func (n *NodeDB) Close() error { return n.db.Close() }

var nodeMetricsSchema = []string{
	`CREATE TABLE metrics_snapshots (
		ts TEXT NOT NULL,
		api_requests INTEGER NOT NULL DEFAULT 0,
		api_errors INTEGER NOT NULL DEFAULT 0,
		api_auth_failures INTEGER NOT NULL DEFAULT 0,
		api_rate_limited INTEGER NOT NULL DEFAULT 0,
		proxy_requests INTEGER NOT NULL DEFAULT 0,
		proxy_errors INTEGER NOT NULL DEFAULT 0,
		proxy_cold_wakes INTEGER NOT NULL DEFAULT 0,
		proxy_rate_limited INTEGER NOT NULL DEFAULT 0,
		events_dropped INTEGER NOT NULL DEFAULT 0,
		sandboxes_total INTEGER NOT NULL DEFAULT 0,
		sandboxes_hot INTEGER NOT NULL DEFAULT 0,
		sandboxes_warm INTEGER NOT NULL DEFAULT 0,
		sandboxes_cold INTEGER NOT NULL DEFAULT 0,
		users_total INTEGER NOT NULL DEFAULT 0,
		users_active INTEGER NOT NULL DEFAULT 0,
		websockets_active INTEGER NOT NULL DEFAULT 0,
		host_load_1m REAL NOT NULL DEFAULT 0,
		host_mem_total_mb INTEGER NOT NULL DEFAULT 0,
		host_mem_avail_mb INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX idx_ms_ts ON metrics_snapshots(ts)`,
}

const metricsColumns = `ts,
	api_requests, api_errors, api_auth_failures, api_rate_limited,
	proxy_requests, proxy_errors, proxy_cold_wakes, proxy_rate_limited,
	events_dropped,
	sandboxes_total, sandboxes_hot, sandboxes_warm, sandboxes_cold,
	users_total, users_active, websockets_active,
	host_load_1m, host_mem_total_mb, host_mem_avail_mb`

const insertMetrics = `INSERT INTO metrics_snapshots (` + metricsColumns + `)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const metricsTimestampLayout = "2006-01-02T15:04:05.000Z"

// importLegacyMetrics reads state.db without migrating it. The destination's
// migration version commits with the copied rows, so no restart can duplicate
// rows or resurrect samples already purged from node.db.
func importLegacyMetrics(ctx context.Context, tx *sql.Tx, statePath string) error {
	if _, err := os.Stat(statePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect legacy metrics database: %w", err)
	}
	absPath, err := filepath.Abs(statePath)
	if err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: absPath, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	legacy, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	defer legacy.Close()
	var exists bool
	if err := legacy.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'metrics_snapshots')`).Scan(&exists); err != nil {
		return fmt.Errorf("inspect legacy metrics table: %w", err)
	}
	if !exists {
		return nil
	}
	rows, err := legacy.QueryContext(ctx, `SELECT `+metricsColumns+` FROM metrics_snapshots ORDER BY rowid`)
	if err != nil {
		return fmt.Errorf("read legacy metrics: %w", err)
	}
	defer rows.Close()
	insert, err := tx.PrepareContext(ctx, insertMetrics)
	if err != nil {
		return err
	}
	defer insert.Close()
	// Copy SQLite values as-is, including timestamps, and keep duplicate rows.
	var values [20]any
	var dest [len(values)]any
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest[:]...); err != nil {
			return err
		}
		if _, err := insert.ExecContext(ctx, values[:]...); err != nil {
			return fmt.Errorf("copy legacy metrics: %w", err)
		}
	}
	return rows.Err()
}

// MetricsSnapshot is a single 60-second metrics snapshot.
// Counter fields are deltas (requests in the last interval).
// Gauge fields are point-in-time values.
type MetricsSnapshot struct {
	Timestamp        time.Time `json:"ts"`
	APIRequests      int64     `json:"api_requests"`
	APIErrors        int64     `json:"api_errors"`
	APIAuthFailures  int64     `json:"api_auth_failures"`
	APIRateLimited   int64     `json:"api_rate_limited"`
	ProxyRequests    int64     `json:"proxy_requests"`
	ProxyErrors      int64     `json:"proxy_errors"`
	ProxyColdWakes   int64     `json:"proxy_cold_wakes"`
	ProxyRateLimited int64     `json:"proxy_rate_limited"`
	EventsDropped    int64     `json:"events_dropped"`
	SandboxesTotal   int       `json:"sandboxes_total"`
	SandboxesHot     int       `json:"sandboxes_hot"`
	SandboxesWarm    int       `json:"sandboxes_warm"`
	SandboxesCold    int       `json:"sandboxes_cold"`
	UsersTotal       int       `json:"users_total"`
	UsersActive      int       `json:"users_active"`
	WebsocketsActive int       `json:"websockets_active"`
	HostLoad1m       float64   `json:"host_load_1m"`
	HostMemTotalMB   int       `json:"host_mem_total_mb"`
	HostMemAvailMB   int       `json:"host_mem_avail_mb"`
}

func (n *NodeDB) InsertMetricsSnapshot(ctx context.Context, m MetricsSnapshot) error {
	_, err := n.db.ExecContext(ctx, insertMetrics,
		now(ctx).Format(metricsTimestampLayout),
		m.APIRequests, m.APIErrors, m.APIAuthFailures, m.APIRateLimited,
		m.ProxyRequests, m.ProxyErrors, m.ProxyColdWakes, m.ProxyRateLimited,
		m.EventsDropped,
		m.SandboxesTotal, m.SandboxesHot, m.SandboxesWarm, m.SandboxesCold,
		m.UsersTotal, m.UsersActive, m.WebsocketsActive,
		m.HostLoad1m, m.HostMemTotalMB, m.HostMemAvailMB,
	)
	return err
}

func scanMetricsSnapshot(row scanner) (MetricsSnapshot, error) {
	var m MetricsSnapshot
	var ts string
	if err := row.Scan(&ts,
		&m.APIRequests, &m.APIErrors, &m.APIAuthFailures, &m.APIRateLimited,
		&m.ProxyRequests, &m.ProxyErrors, &m.ProxyColdWakes, &m.ProxyRateLimited,
		&m.EventsDropped,
		&m.SandboxesTotal, &m.SandboxesHot, &m.SandboxesWarm, &m.SandboxesCold,
		&m.UsersTotal, &m.UsersActive, &m.WebsocketsActive,
		&m.HostLoad1m, &m.HostMemTotalMB, &m.HostMemAvailMB,
	); err != nil {
		return MetricsSnapshot{}, err
	}
	m.Timestamp, _ = time.Parse(metricsTimestampLayout, ts)
	if m.Timestamp.IsZero() {
		m.Timestamp, _ = time.Parse("2006-01-02 15:04:05", ts)
	}
	return m, nil
}

// QueryMetricsSnapshots returns metrics snapshots after the given time.
func (n *NodeDB) QueryMetricsSnapshots(ctx context.Context, since time.Time, limit int) ([]MetricsSnapshot, error) {
	query := `SELECT ` + metricsColumns + ` FROM metrics_snapshots WHERE ts > ? ORDER BY ts ASC`
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := n.db.QueryContext(ctx, query, since.UTC().Format(metricsTimestampLayout))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var snapshots []MetricsSnapshot
	for rows.Next() {
		m, err := scanMetricsSnapshot(rows)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, m)
	}
	return snapshots, rows.Err()
}

// LatestMetricsSnapshot returns the most recent snapshot, or a zero value if none exist.
func (n *NodeDB) LatestMetricsSnapshot(ctx context.Context) (MetricsSnapshot, error) {
	m, err := scanMetricsSnapshot(n.db.QueryRowContext(ctx,
		`SELECT `+metricsColumns+` FROM metrics_snapshots ORDER BY ts DESC LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return MetricsSnapshot{}, nil
	}
	return m, err
}

// SumMetricsSnapshots returns counter totals from snapshots after the given time.
func (n *NodeDB) SumMetricsSnapshots(ctx context.Context, since time.Time) (MetricsSnapshot, error) {
	var m MetricsSnapshot
	err := n.db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(api_requests), 0), COALESCE(SUM(api_errors), 0),
		COALESCE(SUM(api_auth_failures), 0), COALESCE(SUM(api_rate_limited), 0),
		COALESCE(SUM(proxy_requests), 0), COALESCE(SUM(proxy_errors), 0),
		COALESCE(SUM(proxy_cold_wakes), 0), COALESCE(SUM(proxy_rate_limited), 0),
		COALESCE(SUM(events_dropped), 0)
		FROM metrics_snapshots WHERE ts > ?`,
		since.UTC().Format(metricsTimestampLayout),
	).Scan(
		&m.APIRequests, &m.APIErrors, &m.APIAuthFailures, &m.APIRateLimited,
		&m.ProxyRequests, &m.ProxyErrors, &m.ProxyColdWakes, &m.ProxyRateLimited,
		&m.EventsDropped,
	)
	return m, err
}

// PurgeOldMetricsSnapshots deletes snapshots older than the given duration.
func (n *NodeDB) PurgeOldMetricsSnapshots(ctx context.Context, retention time.Duration) (int64, error) {
	cutoff := now(ctx).Add(-retention).Format(metricsTimestampLayout)
	res, err := n.db.ExecContext(ctx, `DELETE FROM metrics_snapshots WHERE ts < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
