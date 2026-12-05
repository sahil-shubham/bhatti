package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/engine/krucible"
	"github.com/sahil-shubham/bhatti/pkg/store"
	"github.com/spf13/cobra"
)

var adminCmd = &cobra.Command{
	Use:   "admin <status|events|metrics|migrate-images|gc-images>",
	Short: "Observability and maintenance commands (requires local access)",
	Long: `Admin commands operate directly on the local SQLite database and data
directory. Run on the server, not remotely.`,
	Example: `  bhatti admin status
  bhatti admin events --type thermal --since 24h
  bhatti admin metrics --since 1h
  sudo bhatti admin gc-images --dry-run`,
}

// --- base images ---

// adminDataDir is the data dir the image commands work on: --data-dir, else
// the loaded config's data_dir.
func adminDataDir() (string, error) {
	if d, _ := rootCmd.PersistentFlags().GetString("data-dir"); d != "" {
		return d, nil
	}
	cfg, err := pkg.LoadConfig()
	if err != nil {
		return "", fmt.Errorf("load config: %w", err)
	}
	return cfg.DataDir, nil
}

var adminMigrateImagesCmd = &cobra.Command{
	Use:   "migrate-images",
	Short: "Turn tier images into immutable bases and point disks at them",
	Long: `A sandbox's root disk names its base image by path, so a base is never
rewritten: bases live under <data_dir>/images/bases/, named by content; a tier
image (images/rootfs-<tier>-<arch>.ext4) is a symlink to its current base; and
every disk names the base itself. This brings a data dir to that layout:
tier images that are still files become bases, and sandbox, snapshot and image
disks that name a base through a symlink are re-pointed at it.

Idempotent. The daemon runs it at startup and the installer before it switches
a tier to a new image. Exits non-zero if anything was left unmigrated: a tier
must not be switched while a disk still reaches its base through the symlink.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		dataDir, err := adminDataDir()
		if err != nil {
			return err
		}
		m, err := krucible.MigrateImages(dataDir)
		if isJSON(cmd) {
			outputJSON(m)
			return err
		}
		for _, s := range m.Moved {
			fmt.Println("moved " + s)
		}
		for _, s := range m.Rewritten {
			fmt.Println("re-pointed " + s)
		}
		for _, s := range m.Broken {
			fmt.Fprintln(os.Stderr, "warning: "+s)
		}
		for _, s := range m.Problems {
			fmt.Fprintln(os.Stderr, "not migrated: "+s)
		}
		if err == nil && len(m.Moved)+len(m.Rewritten) == 0 {
			fmt.Println("images already migrated")
		}
		return err
	},
}

var adminGCImagesCmd = &cobra.Command{
	Use:   "gc-images",
	Short: "Remove base images nothing uses any more",
	Long: `Removes the bases under <data_dir>/images/bases/ that no tier image,
sandbox, snapshot or saved image disk uses, nor the configured
krucible_base_image. The daemon also runs it at startup.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// The configured base must be kept even with --data-dir: no config,
		// no GC.
		cfg, err := pkg.LoadConfig()
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		dataDir, err := adminDataDir()
		if err != nil {
			return err
		}
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		removed, err := krucible.GCImages(dataDir, []string{cfg.KrucibleBaseImage}, dryRun)
		if isJSON(cmd) {
			outputJSON(map[string]any{"removed": removed, "dry_run": dryRun})
			return err
		}
		verb := "removed"
		if dryRun {
			verb = "would remove"
		}
		for _, p := range removed {
			fmt.Println(verb + " " + p)
		}
		if err == nil && len(removed) == 0 {
			fmt.Println("no unused base images")
		}
		return err
	},
}

// A diagnostic is not a server bootstrap. Both SQLite constructors can
// create a database, so require the server's state before opening either.
func adminReadDataDir() (string, error) {
	dir, err := adminDataDir()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("no bhatti daemon or state database in %s; run this command on the bhatti server with sudo", dir)
		}
		return "", err
	}
	return dir, nil
}

func openDiagnosticStore(ctx context.Context, dir string) (*store.Store, error) {
	path := filepath.Join(dir, "state.db")
	if clustered, err := clusterStateExists(dir); err != nil {
		return nil, err
	} else if clustered {
		// The replica's schema may be waiting for the cluster to finish an
		// upgrade. Local diagnostics must not advance it.
		return store.OpenClustered(ctx, path)
	}
	return store.New(ctx, path)
}

// --- admin status ---

var adminStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "One-shot system overview",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		dataDir, err := adminReadDataDir()
		if err != nil {
			return err
		}
		st, err := openDiagnosticStore(ctx, dataDir)
		if err != nil {
			return err
		}
		defer st.Close()
		node, err := store.NewNodeDB(ctx, dataDir)
		if err != nil {
			return err
		}
		defer node.Close()

		if isJSON(cmd) {
			return adminStatusJSON(ctx, st, node)
		}
		return adminStatusHuman(ctx, st, node)
	},
}

func adminStatusJSON(ctx context.Context, st *store.Store, node *store.NodeDB) error {
	latest, _ := node.LatestMetricsSnapshot(ctx)
	sums, _ := node.SumMetricsSnapshots(ctx, time.Time{})
	events, _ := st.QueryEvents(ctx, store.EventFilter{Limit: 10})
	users, _ := st.ListUsers(ctx)
	sandboxes, _ := st.ListAllSandboxes(ctx)

	outputJSON(map[string]any{
		"gauges":        latest,
		"totals":        sums,
		"recent_events": events,
		"users":         len(users),
		"sandboxes":     len(sandboxes),
	})
	return nil
}

func adminStatusHuman(ctx context.Context, st *store.Store, node *store.NodeDB) error {
	latest, _ := node.LatestMetricsSnapshot(ctx)
	sums, _ := node.SumMetricsSnapshots(ctx, time.Time{})
	users, _ := st.ListUsers(ctx)
	sandboxes, _ := st.ListAllSandboxes(ctx)

	// Header + update check
	fmt.Printf("Bhatti %s\n", version)
	if version != "dev" {
		if latestVer := checkLatestRelease(); latestVer != "" {
			normVersion := "v" + strings.TrimPrefix(version, "v")
			normLatest := "v" + strings.TrimPrefix(latestVer, "v")
			if compareVersions(normVersion, normLatest) < 0 {
				fmt.Printf("Update available: %s \u2192 %s (sudo bhatti update)\n", normVersion, normLatest)
			}
		}
	}
	if latest.HostLoad1m > 0 || latest.HostMemTotalMB > 0 {
		fmt.Printf("Host: %.2f load, %.1f / %.1f GB memory\n",
			latest.HostLoad1m,
			float64(latest.HostMemAvailMB)/1024,
			float64(latest.HostMemTotalMB)/1024)
	}
	fmt.Println()

	// Summary
	fmt.Printf("Sandboxes  %d total (%d hot, %d warm, %d cold)\n",
		latest.SandboxesTotal, latest.SandboxesHot, latest.SandboxesWarm, latest.SandboxesCold)
	fmt.Printf("Users      %d total, %d active\n",
		latest.UsersTotal, latest.UsersActive)
	fmt.Printf("API        %s requests, %s errors, %s auth failures\n",
		fmtCount(sums.APIRequests), fmtCount(sums.APIErrors), fmtCount(sums.APIAuthFailures))
	if sums.ProxyRequests > 0 {
		fmt.Printf("Proxy      %s requests, %s errors, %s cold wakes\n",
			fmtCount(sums.ProxyRequests), fmtCount(sums.ProxyErrors), fmtCount(sums.ProxyColdWakes))
	}
	fmt.Println()

	// Per-user sandbox breakdown
	if len(users) > 0 {
		fmt.Printf("%-16s %-12s %s\n", "USER", "SANDBOXES", "STATUS")
		userSandboxes := make(map[string][]store.Sandbox)
		for _, sb := range sandboxes {
			userSandboxes[sb.CreatedBy] = append(userSandboxes[sb.CreatedBy], sb)
		}
		for _, u := range users {
			sbs := userSandboxes[u.ID]
			status := "-"
			if len(sbs) > 0 {
				var running, stopped int
				for _, sb := range sbs {
					if sb.Status == "running" {
						running++
					} else {
						stopped++
					}
				}
				parts := []string{}
				if running > 0 {
					parts = append(parts, fmt.Sprintf("%d running", running))
				}
				if stopped > 0 {
					parts = append(parts, fmt.Sprintf("%d stopped", stopped))
				}
				status = strings.Join(parts, ", ")
			}
			fmt.Printf("%-16s %d/%-9d %s\n", u.Name, len(sbs), u.MaxSandboxes, status)
		}
		fmt.Println()
	}

	// Recent events
	events, _ := st.QueryEvents(ctx, store.EventFilter{Limit: 10})
	if len(events) > 0 {
		fmt.Println("RECENT EVENTS")
		for _, e := range events {
			ts := e.Timestamp.Local().Format("15:04:05")
			user := e.UserID
			if user == "" {
				user = "-"
			}
			sandbox := eventSandboxLabel(e)
			details := formatEventDetails(e)
			fmt.Printf("  %s  %-24s %-12s %-16s %s\n", ts, e.Type, user, sandbox, details)
		}
	}

	return nil
}

// --- admin events ---

var adminEventsCmd = &cobra.Command{
	Use:   "events",
	Short: "Query event log",
	RunE: func(cmd *cobra.Command, args []string) error {
		dataDir, err := adminReadDataDir()
		if err != nil {
			return err
		}
		st, err := openDiagnosticStore(cmd.Context(), dataDir)
		if err != nil {
			return err
		}
		defer st.Close()

		f := store.EventFilter{}

		if v, _ := cmd.Flags().GetString("type"); v != "" {
			f.Type = v
		}
		if v, _ := cmd.Flags().GetString("user"); v != "" {
			// Resolve user name to ID
			if u, err := st.GetUserByName(cmd.Context(), v); err == nil {
				f.UserID = u.ID
			} else {
				f.UserID = v // might be an ID directly
			}
		}
		if v, _ := cmd.Flags().GetString("sandbox"); v != "" {
			f.SandboxID = v
		}
		if v, _ := cmd.Flags().GetString("since"); v != "" {
			f.Since = parseSince(v)
		}
		if v, _ := cmd.Flags().GetInt("limit"); v > 0 {
			f.Limit = v
		}
		if v, _ := cmd.Flags().GetBool("count"); v {
			count, err := st.CountEvents(cmd.Context(), f)
			if err != nil {
				return err
			}
			fmt.Println(count)
			return nil
		}

		events, err := st.QueryEvents(cmd.Context(), f)
		if err != nil {
			return err
		}

		if isJSON(cmd) {
			outputJSON(events)
			return nil
		}

		if len(events) == 0 {
			fmt.Println("No events found.")
			return nil
		}

		fmt.Printf("%-20s %-24s %-12s %-16s %s\n", "TS", "TYPE", "USER", "SANDBOX", "DETAILS")
		for _, e := range events {
			ts := e.Timestamp.Local().Format("2006-01-02 15:04:05")
			user := e.UserID
			if user == "" {
				user = "-"
			}
			sandbox := eventSandboxLabel(e)
			details := formatEventDetails(e)
			fmt.Printf("%-20s %-24s %-12s %-16s %s\n", ts, e.Type, user, sandbox, details)
		}
		return nil
	},
}

// --- admin metrics ---

var adminMetricsCmd = &cobra.Command{
	Use:   "metrics",
	Short: "Query metrics snapshots",
	RunE: func(cmd *cobra.Command, args []string) error {
		dataDir, err := adminReadDataDir()
		if err != nil {
			return err
		}
		node, err := store.NewNodeDB(cmd.Context(), dataDir)
		if err != nil {
			return err
		}
		defer node.Close()

		sinceStr, _ := cmd.Flags().GetString("since")
		since := parseSince(sinceStr)
		if since.IsZero() {
			since = time.Now().Add(-1 * time.Hour)
		}

		snaps, err := node.QueryMetricsSnapshots(cmd.Context(), since, 0)
		if err != nil {
			return err
		}

		if isJSON(cmd) {
			outputJSON(snaps)
			return nil
		}

		if len(snaps) == 0 {
			fmt.Println("No metrics snapshots found.")
			return nil
		}

		// Auto-select bucket size
		duration := time.Since(since)
		bucketSize := 60 * time.Second // 1-min for <2h
		if duration > 2*time.Hour {
			bucketSize = 15 * time.Minute
		}
		if duration > 24*time.Hour {
			bucketSize = 1 * time.Hour
		}

		fmt.Printf("%-18s %8s %4s %10s %6s %4s %5s %5s %6s %10s\n",
			"TIME", "REQ/min", "ERR", "PROXY/min", "WAKES", "HOT", "WARM", "COLD", "LOAD", "MEM_AVAIL")

		type bucket struct {
			start        time.Time
			apiReqs      int64
			apiErrs      int64
			proxyReqs    int64
			proxyWakes   int64
			count        int
			lastSnapshot store.MetricsSnapshot
		}

		var buckets []bucket
		var cur *bucket

		for _, s := range snaps {
			bucketStart := s.Timestamp.Truncate(bucketSize)
			if cur == nil || !cur.start.Equal(bucketStart) {
				buckets = append(buckets, bucket{start: bucketStart})
				cur = &buckets[len(buckets)-1]
			}
			cur.apiReqs += s.APIRequests
			cur.apiErrs += s.APIErrors
			cur.proxyReqs += s.ProxyRequests
			cur.proxyWakes += s.ProxyColdWakes
			cur.count++
			cur.lastSnapshot = s
		}

		for _, b := range buckets {
			minutes := float64(b.count) // each snapshot is ~1 minute
			if minutes == 0 {
				minutes = 1
			}
			fmt.Printf("%-18s %8.0f %4d %10.0f %6d %4d %5d %5d %6.1f %8d MB\n",
				b.start.Local().Format("15:04"),
				float64(b.apiReqs)/minutes,
				b.apiErrs,
				float64(b.proxyReqs)/minutes,
				b.proxyWakes,
				b.lastSnapshot.SandboxesHot,
				b.lastSnapshot.SandboxesWarm,
				b.lastSnapshot.SandboxesCold,
				b.lastSnapshot.HostLoad1m,
				b.lastSnapshot.HostMemAvailMB,
			)
		}
		return nil
	},
}

func init() {
	adminEventsCmd.Flags().String("type", "", "Event type (prefix match: 'thermal' matches thermal.*)")
	adminEventsCmd.Flags().String("user", "", "Filter by user name or ID")
	adminEventsCmd.Flags().String("sandbox", "", "Filter by sandbox name or ID")
	adminEventsCmd.Flags().String("since", "", "Time range (e.g. 24h, 7d, 2026-04-01)")
	adminEventsCmd.Flags().Int("limit", 50, "Max events to return")
	adminEventsCmd.Flags().Bool("count", false, "Return count only")
	adminMetricsCmd.Flags().String("since", "", "Time range (e.g. 1h, 24h, 7d)")

	adminGCImagesCmd.Flags().Bool("dry-run", false, "List what would be removed without removing it")

	adminCmd.AddCommand(adminStatusCmd)
	adminCmd.AddCommand(adminEventsCmd)
	adminCmd.AddCommand(adminMetricsCmd)
	adminCmd.AddCommand(adminMigrateImagesCmd)
	adminCmd.AddCommand(adminGCImagesCmd)
}

// --- helpers ---

// parseSince converts a string like "24h", "7d", "2026-04-01" to a time.Time.
func parseSince(s string) time.Time {
	if s == "" {
		return time.Time{}
	}

	// Try relative: "24h", "7d", "30m"
	if len(s) > 1 {
		unit := s[len(s)-1]
		numStr := s[:len(s)-1]
		var n float64
		if _, err := fmt.Sscanf(numStr, "%f", &n); err == nil {
			switch unit {
			case 's':
				return time.Now().Add(-time.Duration(n) * time.Second)
			case 'm':
				return time.Now().Add(-time.Duration(n) * time.Minute)
			case 'h':
				return time.Now().Add(-time.Duration(n) * time.Hour)
			case 'd':
				return time.Now().Add(-time.Duration(n) * 24 * time.Hour)
			}
		}
	}

	// Try absolute date formats
	for _, layout := range []string{
		"2006-01-02",
		"2006-01-02T15:04:05",
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}

	return time.Time{}
}

// eventSandboxLabel is the sandbox column of an event listing: the name the
// event recorded in its meta (the sandbox may be gone by now, so an ID alone
// is a poor label), else the ID, else "-".
func eventSandboxLabel(e store.Event) string {
	if name, ok := e.Meta["name"].(string); ok && name != "" {
		return name
	}
	if name, ok := e.Meta["sandbox"].(string); ok && name != "" {
		return name
	}
	if e.SandboxID != "" {
		return e.SandboxID
	}
	return "-"
}

// formatEventDetails produces a one-line summary from the meta JSON.
func formatEventDetails(e store.Event) string {
	switch {
	case strings.HasPrefix(e.Type, "sandbox.created"):
		cpus := fmtAny(e.Meta["cpus"])
		mem := fmtAny(e.Meta["memory_mb"])
		image := fmtAny(e.Meta["image"])
		return fmt.Sprintf("cpus=%s mem=%s image=%s", cpus, mem, image)

	case e.Type == "sandbox.destroyed":
		return fmt.Sprintf("lifetime=%s", fmtDurationSecs(e.Meta["lifetime_s"]))

	case e.Type == "sandbox.stopped" || e.Type == "sandbox.started":
		return fmt.Sprintf("reason=%s", fmtAny(e.Meta["reason"]))

	case e.Type == "thermal.pause":
		return fmt.Sprintf("idle=%ss", fmtAny(e.Meta["idle_s"]))

	case e.Type == "thermal.wake":
		return fmt.Sprintf("from=%s %sms", fmtAny(e.Meta["from_state"]), fmtAny(e.Meta["wake_ms"]))

	case e.Type == "thermal.snapshot":
		return fmt.Sprintf("idle=%ss", fmtAny(e.Meta["idle_s"]))

	case e.Type == "thermal.snapshot_failed":
		return fmt.Sprintf("error=%s attempt=%s", fmtAny(e.Meta["error"]), fmtAny(e.Meta["attempt"]))

	case e.Type == "thermal.force_pause":
		return fmt.Sprintf("failures=%s", fmtAny(e.Meta["consecutive_failures"]))

	case e.Type == "shell.session" || e.Type == "shell.web_session":
		return fmt.Sprintf("duration=%s", fmtDurationSecs(e.Meta["duration_s"]))

	case e.Type == "image.pulled":
		return fmt.Sprintf("ref=%s size=%sMB", fmtAny(e.Meta["ref"]), fmtAny(e.Meta["size_mb"]))

	case e.Type == "image.pull_failed":
		return fmt.Sprintf("ref=%s error=%s", fmtAny(e.Meta["ref"]), fmtAny(e.Meta["error"]))

	case e.Type == "publish.created":
		return fmt.Sprintf("port=%s alias=%s", fmtAny(e.Meta["port"]), fmtAny(e.Meta["alias"]))

	case e.Type == "auth.failed":
		return fmt.Sprintf("ip=%s", fmtAny(e.Meta["ip"]))

	case e.Type == "proxy.error":
		return fmt.Sprintf("alias=%s status=%s", fmtAny(e.Meta["alias"]), fmtAny(e.Meta["status"]))

	case e.Type == "volume.resized":
		return fmt.Sprintf("%sMB → %sMB", fmtAny(e.Meta["old_mb"]), fmtAny(e.Meta["new_mb"]))

	case e.Type == "daemon.started":
		return fmt.Sprintf("v%s recovered=%s", fmtAny(e.Meta["version"]), fmtAny(e.Meta["recovered_vms"]))

	case e.Type == "daemon.shutdown":
		return fmt.Sprintf("signal=%s", fmtAny(e.Meta["signal"]))
	}

	// Generic: first 3 meta keys, sorted so the same event always prints the same.
	if len(e.Meta) == 0 {
		return ""
	}
	keys := make([]string, 0, len(e.Meta))
	for k := range e.Meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 3 {
		keys = keys[:3]
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%v", k, e.Meta[k])
	}
	return strings.Join(parts, " ")
}

func fmtAny(v any) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%v", v)
}

func fmtDurationSecs(v any) string {
	switch n := v.(type) {
	case float64:
		return fmtHumanDuration(time.Duration(n) * time.Second)
	case int:
		return fmtHumanDuration(time.Duration(n) * time.Second)
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return fmtHumanDuration(time.Duration(f) * time.Second)
		}
	}
	return fmtAny(v)
}

func fmtHumanDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}

func fmtCount(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1_000_000 {
		return fmt.Sprintf("%.1fK", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
}
