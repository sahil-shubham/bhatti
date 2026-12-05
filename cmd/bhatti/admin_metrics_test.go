package main

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/store"
	"github.com/spf13/cobra"
)

func TestAdminReadsNodeMetrics(t *testing.T) {
	dir := t.TempDir()
	cliEndpointFixture(t, fmt.Sprintf("data_dir: %q\n", dir))
	ctx := t.Context()
	node, err := store.NewNodeDB(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	stamp := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if err := node.InsertMetricsSnapshot(store.WithTime(ctx, stamp), store.MetricsSnapshot{
		APIRequests: 17,
		HostLoad1m:  1.25,
	}); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().Bool("json", true, "")
	cmd.Flags().String("since", "2026-01-01", "")
	var snaps []store.MetricsSnapshot
	out := captureStdout(t, func() { err = adminMetricsCmd.RunE(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &snaps); err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || snaps[0].APIRequests != 17 || snaps[0].Timestamp != stamp {
		t.Fatalf("admin metrics = %+v, want 17 requests at %s", snaps, stamp)
	}

	var status struct {
		Gauges store.MetricsSnapshot
		Totals store.MetricsSnapshot
	}
	out = captureStdout(t, func() { err = adminStatusCmd.RunE(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatal(err)
	}
	if status.Gauges.HostLoad1m != 1.25 || status.Totals.APIRequests != 17 {
		t.Fatalf("admin status load = %v and requests = %d, want 1.25 and 17", status.Gauges.HostLoad1m, status.Totals.APIRequests)
	}
}
