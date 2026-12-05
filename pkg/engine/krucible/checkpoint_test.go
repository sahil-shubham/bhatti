//go:build krucible

package krucible

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/engine"
)

// TestKrucibleCheckpointResume is the Phase-2 named-snapshot gate (the server's
// checkpointer + snapshotResumer capabilities): a named memory snapshot of a
// RUNNING sandbox, then resume it into a NEW sandbox. The snapshot is
// independent — it must survive the source being destroyed — and resuming must
// restore guest RAM (a tmpfs marker survives, proving a memory restore, not a
// fresh boot), reusing the in-guest token.
func TestKrucibleCheckpointResume(t *testing.T) {
	eng := newCheckpointEngine(t)
	ke := eng.(*Engine)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	info, err := eng.Create(ctx, engine.SandboxSpec{Name: "snapsrc", CPUs: 1, MemoryMB: 512})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	srcDestroyed := false
	t.Cleanup(func() {
		if !srcDestroyed {
			eng.Destroy(context.Background(), info.ID)
		}
	})

	// A marker in tmpfs == guest RAM: survives a memory snapshot, NOT a fresh boot.
	const marker = "ram-marker-9d1f"
	if err := ke.FileWrite(ctx, info.ID, "/tmp/rammark", "0644", int64(len(marker)), strings.NewReader(marker)); err != nil {
		t.Fatalf("FileWrite marker: %v", err)
	}

	snapDir := t.TempDir()
	manifest, err := ke.Checkpoint(ctx, info.ID, "u", 0, "snap1", snapDir)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	finalDir := filepath.Join(snapDir, "snap1")

	// The source keeps running after the checkpoint (snapshot-in-place).
	if r, err := eng.Exec(ctx, info.ID, []string{"echo", "alive"}); err != nil || !strings.Contains(r.Stdout, "alive") {
		t.Fatalf("source after checkpoint: err=%v out=%q", err, r.Stdout)
	}

	// The snapshot is independent of the source: destroy the source, then resume.
	if err := eng.Destroy(ctx, info.ID); err != nil {
		t.Fatalf("Destroy source: %v", err)
	}
	srcDestroyed = true

	manifestJSON, _ := json.Marshal(manifest)
	info2, err := ke.ResumeFromManifestJSON(ctx, finalDir, manifestJSON, "resumed", "")
	if err != nil {
		t.Fatalf("ResumeFromManifestJSON: %v", err)
	}
	t.Cleanup(func() { eng.Destroy(context.Background(), info2.ID) })

	// Guest RAM was restored (the tmpfs marker is present) — a memory restore,
	// not a fresh boot.
	var buf bytes.Buffer
	if _, _, err := ke.FileRead(ctx, info2.ID, "/tmp/rammark", &buf); err != nil {
		t.Fatalf("FileRead marker after resume: %v", err)
	}
	if got := strings.TrimSpace(buf.String()); got != marker {
		t.Fatalf("tmpfs marker after resume = %q, want %q (guest RAM not restored)", got, marker)
	}

	// And the restored sandbox is functional.
	if r, err := eng.Exec(ctx, info2.ID, []string{"echo", "restored"}); err != nil || !strings.Contains(r.Stdout, "restored") {
		t.Fatalf("exec on resumed sandbox: err=%v out=%q", err, r.Stdout)
	}
}

func TestKrucibleCheckpointPreservesStoppedSource(t *testing.T) {
	eng := newBlockRootEngine(t).(*Engine)
	for _, snapType := range []string{"memory", "filesystem"} {
		t.Run(snapType, func(t *testing.T) {
			if snapType == "memory" && !eng.caps.Checkpoint {
				t.Skip("bhatti-vmm build has no checkpoint support")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			src, err := eng.Create(ctx, engine.SandboxSpec{Name: "stopped-src", CPUs: 1, MemoryMB: 512})
			if err != nil {
				t.Fatalf("create source: %v", err)
			}
			t.Cleanup(func() { _ = eng.Destroy(context.Background(), src.ID) })
			const marker = "/workspace/checkpoint-data"
			if r, err := eng.Exec(ctx, src.ID, []string{"writeuid", marker}); err != nil || r.ExitCode != 0 {
				t.Fatalf("write to source: %+v, %v", r, err)
			}
			if err := eng.Stop(ctx, src.ID); err != nil {
				t.Fatalf("stop source: %v", err)
			}

			snapDir := t.TempDir()
			var manifest any
			if snapType == "memory" {
				manifest, err = eng.Checkpoint(ctx, src.ID, "u", 0, "snap", snapDir)
			} else {
				manifest, err = eng.CheckpointTyped(ctx, src.ID, "u", 0, "snap", snapDir, snapType)
			}
			if err != nil {
				t.Fatalf("checkpoint stopped source: %v", err)
			}
			if info, err := eng.Status(ctx, src.ID); err != nil || info.Status != "stopped" {
				t.Fatalf("source after checkpoint is %q, want stopped (err: %v)", info.Status, err)
			}
			if got := eng.ThermalState(src.ID); got != "cold" {
				t.Fatalf("source after checkpoint is %q, want cold", got)
			}
			if n := countHelpers(t, src.ID); n != 0 {
				t.Fatalf("checkpoint left %d helpers running for the stopped source", n)
			}

			manifestJSON, err := json.Marshal(manifest)
			if err != nil {
				t.Fatalf("marshal manifest: %v", err)
			}
			dst, err := eng.ResumeFromManifestJSON(ctx, filepath.Join(snapDir, "snap"), manifestJSON, "stopped-restore", "")
			if err != nil {
				t.Fatalf("resume snapshot: %v", err)
			}
			t.Cleanup(func() { _ = eng.Destroy(context.Background(), dst.ID) })
			if r, err := eng.Exec(ctx, dst.ID, []string{"cat", marker}); err != nil || r.ExitCode != 0 || r.Stdout != "1000" {
				t.Fatalf("marker missing from resumed snapshot: %+v, %v", r, err)
			}
		})
	}
}
