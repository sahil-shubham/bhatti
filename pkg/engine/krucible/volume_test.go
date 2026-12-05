//go:build krucible

package krucible

import (
	"context"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/engine"
)

func TestKrucibleVolumeWritesSurviveDestroy(t *testing.T) {
	eng := newBlockRootEngine(t).(*Engine)
	for _, state := range []string{"hot", "warm"} {
		t.Run(state, func(t *testing.T) {
			if state == "warm" && !eng.caps.Pause {
				t.Skip("bhatti-vmm build can't pause")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			vol := makeVolume(t, "data", "/data")
			spec := engine.SandboxSpec{Name: "vol1", CPUs: 1, MemoryMB: 512, ResolvedVolumes: []engine.ResolvedVolume{vol}}
			src, err := eng.Create(ctx, spec)
			if err != nil {
				t.Fatalf("create source with volume: %v", err)
			}
			t.Cleanup(func() { _ = eng.Destroy(context.Background(), src.ID) })

			// FileWrite fsyncs the file itself; a normal guest process does not.
			const marker = "/data/last-write"
			if r, err := eng.Exec(ctx, src.ID, []string{"writeuid", marker}); err != nil || r.ExitCode != 0 {
				t.Fatalf("write to source volume: %+v, %v", r, err)
			}
			if r, err := eng.Exec(ctx, src.ID, []string{"cat", marker}); err != nil || r.ExitCode != 0 || r.Stdout != "1000" {
				t.Fatalf("marker before destroy: %+v, %v", r, err)
			}
			if state == "warm" {
				// Model a write after the pre-pause sync without racing the vCPUs.
				if err := eng.ForcePause(ctx, src.ID); err != nil {
					t.Fatalf("park source with dirty pages: %v", err)
				}
			}
			if err := eng.Destroy(ctx, src.ID); err != nil {
				t.Fatalf("destroy source: %v", err)
			}

			spec.Name = "vol2"
			dst, err := eng.Create(ctx, spec)
			if err != nil {
				t.Fatalf("re-attach volume: %v", err)
			}
			t.Cleanup(func() { _ = eng.Destroy(context.Background(), dst.ID) })
			if r, err := eng.Exec(ctx, dst.ID, []string{"cat", marker}); err != nil || r.ExitCode != 0 || r.Stdout != "1000" {
				t.Fatalf("marker lost when volume was re-attached: %+v, %v", r, err)
			}
		})
	}
}
