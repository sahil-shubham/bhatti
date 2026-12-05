package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/store"
	"github.com/spf13/cobra"
)

func TestAdminReadCommandsRequireStateDB(t *testing.T) {
	for _, command := range []*cobra.Command{adminStatusCmd, adminEventsCmd, adminMetricsCmd} {
		t.Run(command.Name(), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("SUDO_USER", "")
			// Ignore machine-wide configuration while still using the CLI's
			// fallback data directory; an existing ~/.bhatti need not host a daemon.
			cliEndpointFixture(t, "{}\n")
			dir := pkg.DefaultDataDir()
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			var err error
			captureStdout(t, func() { err = command.RunE(cmd, nil) })
			if err == nil || !strings.Contains(err.Error(), "run this command on the bhatti server with sudo") {
				t.Errorf("admin %s error = %v, want sudo-on-server guidance", command.Name(), err)
			}
			for _, db := range []string{"state.db", "node.db"} {
				if _, err := os.Stat(filepath.Join(dir, db)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("admin %s must not create %s: stat returned %v", command.Name(), db, err)
				}
			}
		})
	}
}

func TestAdminReadsNodeMetrics(t *testing.T) {
	dir := t.TempDir()
	cliEndpointFixture(t, fmt.Sprintf("data_dir: %q\n", dir))
	ctx := t.Context()
	st, err := store.New(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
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

	if err := cmd.Flags().Set("json", "false"); err != nil {
		t.Fatal(err)
	}
	oldVersion := version
	version = "dev" // The status test should never check for updates.
	t.Cleanup(func() { version = oldVersion })
	out = captureStdout(t, func() { err = adminStatusCmd.RunE(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "1.25 load") || !strings.Contains(out, "17 requests") {
		t.Fatalf("admin status did not show node metrics: %q", out)
	}
}
