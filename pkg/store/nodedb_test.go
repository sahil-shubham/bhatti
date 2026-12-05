package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNodeDBFreshMetricsSnapshots(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	node, err := NewNodeDB(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	if _, err := os.Stat(filepath.Join(dir, "state.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opening node.db should not create state.db: stat err = %v", err)
	}
	if latest, err := node.LatestMetricsSnapshot(ctx); err != nil || latest != (MetricsSnapshot{}) {
		t.Fatalf("latest on fresh install = %+v, %v", latest, err)
	}

	start := time.Date(2026, 1, 1, 12, 0, 0, 234567890, time.FixedZone("test", 3600))
	for i := range 3 {
		snap := MetricsSnapshot{
			APIRequests:    int64(10 + i),
			APIErrors:      int64(i),
			SandboxesTotal: 5,
			SandboxesHot:   2,
			SandboxesWarm:  1,
			SandboxesCold:  2,
			HostLoad1m:     0.5,
		}
		if err := node.InsertMetricsSnapshot(WithTime(ctx, start.Add(time.Duration(i)*time.Minute)), snap); err != nil {
			t.Fatal(err)
		}
	}

	snaps, err := node.QueryMetricsSnapshots(ctx, start, 1)
	if err != nil {
		t.Fatal(err)
	}
	wantTS := time.Date(2026, 1, 1, 11, 1, 0, 234000000, time.UTC)
	if len(snaps) != 1 || snaps[0].Timestamp != wantTS || snaps[0].APIRequests != 11 || snaps[0].HostLoad1m != 0.5 {
		t.Fatalf("filtered snapshots = %+v, want one at %s with 11 requests and 0.5 load", snaps, wantTS)
	}
	sums, err := node.SumMetricsSnapshots(ctx, time.Time{})
	if err != nil || sums.APIRequests != 33 || sums.APIErrors != 3 {
		t.Fatalf("counter totals = %+v, %v, want 33 requests and 3 errors", sums, err)
	}
	latest, err := node.LatestMetricsSnapshot(ctx)
	if err != nil || latest.Timestamp != wantTS.Add(time.Minute) || latest.APIRequests != 12 {
		t.Fatalf("latest snapshot = %+v, %v, want 12 requests at %s", latest, err, wantTS.Add(time.Minute))
	}
}

func TestNodeDBImportsLegacyMetricsOnce(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	state, err := New(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	// Two identical samples are legal. The copy must not deduplicate them.
	const ts = "2026-01-01T00:00:00.123Z"
	for range 2 {
		if _, err := state.db.ExecContext(ctx, insertMetrics, ts,
			1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 0.75, 18, 19); err != nil {
			t.Fatal(err)
		}
	}
	want := MetricsSnapshot{
		Timestamp:   time.Date(2026, 1, 1, 0, 0, 0, 123000000, time.UTC),
		APIRequests: 1, APIErrors: 2, APIAuthFailures: 3, APIRateLimited: 4,
		ProxyRequests: 5, ProxyErrors: 6, ProxyColdWakes: 7, ProxyRateLimited: 8,
		EventsDropped:  9,
		SandboxesTotal: 10, SandboxesHot: 11, SandboxesWarm: 12, SandboxesCold: 13,
		UsersTotal: 14, UsersActive: 15, WebsocketsActive: 16,
		HostLoad1m: 0.75, HostMemTotalMB: 18, HostMemAvailMB: 19,
	}
	assertImported := func(node *NodeDB) {
		t.Helper()
		snaps, err := node.QueryMetricsSnapshots(ctx, time.Time{}, 0)
		if err != nil || len(snaps) != 2 || snaps[0] != want || snaps[1] != want {
			t.Fatalf("imported snapshots = %+v, %v, want two copies of %+v", snaps, err, want)
		}
	}
	node, err := NewNodeDB(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	assertImported(node)
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := state.db.ExecContext(ctx, `INSERT INTO metrics_snapshots (ts, api_requests) VALUES (?, 99)`, ts); err != nil {
		t.Fatal(err)
	}
	node, err = NewNodeDB(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	assertImported(node)
}

func TestNodeDBPurgesOnlyExpiredLocalMetrics(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	state, err := New(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	cutoff := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if _, err := state.db.ExecContext(ctx, `INSERT INTO metrics_snapshots (ts, api_requests) VALUES (?, 99)`,
		"2026-01-01T00:00:00.000Z"); err != nil {
		t.Fatal(err)
	}
	node, err := NewNodeDB(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	for i := range 2 {
		if err := node.InsertMetricsSnapshot(WithTime(ctx, cutoff.Add(time.Duration(i)*time.Millisecond)),
			MetricsSnapshot{APIRequests: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}

	const retention = 24 * time.Hour
	purged, err := node.PurgeOldMetricsSnapshots(WithTime(ctx, cutoff.Add(retention)), retention)
	if err != nil || purged != 1 {
		t.Fatalf("purged = %d, %v, want only the row before the cutoff removed", purged, err)
	}
	snaps, err := node.QueryMetricsSnapshots(ctx, time.Time{}, 0)
	if err != nil || len(snaps) != 2 || snaps[0].Timestamp != cutoff || snaps[1].Timestamp != cutoff.Add(time.Millisecond) {
		t.Fatalf("remaining snapshots = %+v, %v, want cutoff and newer", snaps, err)
	}
	var count, requests int
	if err := state.db.QueryRowContext(ctx, `SELECT count(*), SUM(api_requests) FROM metrics_snapshots`).Scan(&count, &requests); err != nil || count != 1 || requests != 99 {
		t.Fatalf("legacy metrics count = %d, requests = %d, error = %v, want unchanged", count, requests, err)
	}
}
