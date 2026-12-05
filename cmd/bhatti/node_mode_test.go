package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

func TestResolveNodeName(t *testing.T) {
	t.Run("first startup persists the hostname", func(t *testing.T) {
		cfg := pkg.Config{DataDir: t.TempDir()}
		hostname, err := os.Hostname()
		if err != nil {
			t.Fatal(err)
		}
		if !pkg.IsEntityName(hostname) {
			t.Skip("the environment's hostname is not a valid node name")
		}
		if name, err := cfg.ResolveNodeName(); err != nil || name != hostname {
			t.Fatalf("first node name = %q, %v, want %q", name, err, hostname)
		}
		path := filepath.Join(cfg.DataDir, "node_name")
		data, err := os.ReadFile(path)
		if err != nil || string(data) != hostname+"\n" {
			t.Fatalf("persisted node name = %q, %v", data, err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0644 {
			t.Fatalf("node name file metadata = %v, %v, want mode 0644", fi, err)
		}
	})

	t.Run("configured and persisted names take precedence", func(t *testing.T) {
		dir := t.TempDir()
		configFile := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(configFile, []byte("node_name: Explicit_1\nadmission:\n  vcpus: 10\n  memory_mb: 4096\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("BHATTI_CONFIG", configFile)
		cfg, err := pkg.LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Admission.VCPUs != 10 || cfg.Admission.MemoryMB != 4096 {
			t.Fatalf("admission config was not loaded: %+v", cfg.Admission)
		}
		cfg.DataDir = dir
		path := filepath.Join(dir, "node_name")
		if err := os.WriteFile(path, []byte("previous-host\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if name, err := cfg.ResolveNodeName(); err != nil || name != "Explicit_1" {
			t.Fatalf("configured name = %q, %v", name, err)
		}
		cfg.NodeName = ""
		if name, err := cfg.ResolveNodeName(); err != nil || name != "previous-host" {
			t.Fatalf("persisted name after switching off override = %q, %v", name, err)
		}
		cfg.NodeName = "../bad"
		if _, err := cfg.ResolveNodeName(); err == nil {
			t.Fatal("accepted an invalid configured name")
		}
		cfg.NodeName = ""
		if err := os.WriteFile(path, []byte("-invalid\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.ResolveNodeName(); err == nil {
			t.Fatal("accepted or silently replaced an invalid persisted name")
		}
	})
}

func TestNodeStartupCleanupPreservesForeignResources(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.New(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	volDir := filepath.Join(dir, "volumes", "owner")
	if err := os.MkdirAll(volDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, node, sandboxStatus string }{
		{id: "local-dead", node: "self", sandboxStatus: "destroyed"},
		{id: "legacy-missing"},
		{id: "foreign-unknown", node: "other", sandboxStatus: "unknown"},
		{id: "foreign-running", node: "other", sandboxStatus: "running"},
	} {
		if tc.sandboxStatus != "" {
			if err := st.CreateSandbox(ctx, store.Sandbox{
				ID: tc.id, Name: tc.id, Node: tc.node, CreatedBy: "owner", Status: tc.sandboxStatus,
			}); err != nil {
				t.Fatal(err)
			}
		}
		file := filepath.Join(volDir, tc.id+".ext4")
		if err := os.WriteFile(file, []byte(tc.id), 0600); err != nil {
			t.Fatal(err)
		}
		if err := st.CreatePersistentVolume(ctx, store.PersistentVolume{
			ID: tc.id, Name: tc.id, Node: tc.node, UserID: "owner", FilePath: file, Status: "ready",
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.AttachPersistentVolume(ctx, "owner", tc.id, tc.id, "/data", false); err != nil {
			t.Fatal(err)
		}
		if err := st.CreatePublishRule(ctx, store.PublishRule{ID: tc.id, SandboxID: tc.id, UserID: "owner", Port: 8080, Alias: tc.id}); err != nil {
			t.Fatal(err)
		}
	}
	orphan := filepath.Join(volDir, "unrecorded.ext4")
	if err := os.WriteFile(orphan, []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reconcileNodeStorage(ctx, dir, "self", st); err != nil {
		t.Fatal(err)
	}
	for id, wantAttached := range map[string]bool{
		"local-dead": false, "legacy-missing": false, "foreign-unknown": true, "foreign-running": true,
	} {
		vol, err := st.GetPersistentVolume(ctx, "owner", id)
		if err != nil || (len(vol.Attachments) > 0) != wantAttached {
			t.Fatalf("%s attachments after cleanup: %+v, %v; want attached=%t", id, vol, err, wantAttached)
		}
		if _, err := st.GetPublishRuleByAlias(ctx, id); (err == nil) != wantAttached || (err != nil && !errors.Is(err, store.ErrNotFound)) {
			t.Fatalf("%s publish rule lookup = %v; want rule=%t", id, err, wantAttached)
		}
		if data, err := os.ReadFile(vol.FilePath); err != nil || string(data) != id {
			t.Fatalf("%s recorded volume file changed: %q, %v", id, data, err)
		}
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("local file with no record was not reaped: %v", err)
	}
}
