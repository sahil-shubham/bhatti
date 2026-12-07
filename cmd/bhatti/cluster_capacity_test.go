package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

func TestClusterCapacityReload(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.New(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.EnrollMember(ctx, store.Member{Name: "self", Role: "member", Address: "self:7443"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	a := capacityAdvertiser{path: path, current: calculateMemberCapacity(24, 65536, pkg.AdmissionConfig{})}
	for _, tc := range []struct {
		config      string
		cpu, memory int
	}{
		{"# 5% of a large host is greater than 1 GiB\n", 48, 62259},
		{"admission: {vcpus: 12, memory_mb: 32768}\n", 12, 32768},
		{"admission: {vcpus: 0, memory_mb: -1}\n", 12, 32768},
		{"admission: {}\n", 48, 62259},
	} {
		next := path + ".next"
		if err := os.WriteFile(next, []byte(tc.config), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
		a.refresh(ctx, st, "self")
		members, err := st.ListMembers(ctx)
		if err != nil || len(members) != 1 {
			t.Fatalf("members: %+v, %v", members, err)
		}
		m := members[0]
		if m.Threads != 24 || m.MemoryMB != 65536 || m.VCPUBudget != tc.cpu || m.MemoryBudgetMB != tc.memory {
			t.Errorf("config %q advertised %+v; want budgets %d vCPU, %d MiB", tc.config, m, tc.cpu, tc.memory)
		}
	}
	if got := calculateMemberCapacity(12, 4096, pkg.AdmissionConfig{}); got.memoryBudgetMB != 3072 {
		t.Errorf("small host reserved %d MiB, want 1024 MiB", 4096-got.memoryBudgetMB)
	}
}
