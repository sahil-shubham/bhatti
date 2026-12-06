package store

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestPlacementOrder(t *testing.T) {
	members := []Member{
		{Name: "fast", Role: "member", Threads: 24, VCPUBudget: 24, MemoryBudgetMB: 32 << 10},
		{Name: "slow", Role: "member", Threads: 12, VCPUBudget: 12, MemoryBudgetMB: 12 << 10},
		{Name: "other", Role: "member", Threads: 12, VCPUBudget: 12, MemoryBudgetMB: 12 << 10},
		{Name: "cordoned", Role: "member", Threads: 128, VCPUBudget: 128, MemoryBudgetMB: 512 << 10, Cordoned: true},
		{Name: "down", Role: "member", Threads: 128, VCPUBudget: 128, MemoryBudgetMB: 512 << 10, Down: true},
		{Name: "witness", Role: "witness", Threads: 128, VCPUBudget: 128, MemoryBudgetMB: 512 << 10},
		{Name: "pending", Role: "member"},
	}
	load := map[string]NodeLoad{
		"fast": {VCPUs: 8, MemoryMB: 20 << 10}, "slow": {VCPUs: 3, MemoryMB: 4 << 10}, "other": {VCPUs: 3, MemoryMB: 4 << 10},
	}
	want := []string{"other", "slow", "fast"}
	for range 2 {
		got, err := Place(members, load, PlacementConstraints{})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("placement = %v, %v; want %v", got, err, want)
		}
		slices.Reverse(members)
	}
	load["other"] = NodeLoad{VCPUs: 3, MemoryMB: 6 << 10}
	if got, err := Place(members, load, PlacementConstraints{}); err != nil || !slices.Equal(got, []string{"slow", "other", "fast"}) {
		t.Fatalf("headroom tie-break = %v, %v", got, err)
	}
	if got, err := Place(members, load, PlacementConstraints{CPUs: 10, MemoryMB: 8 << 10}); err != nil || !slices.Equal(got, []string{"fast"}) {
		t.Fatalf("budget filtering = %v, %v; only fast has room", got, err)
	}
	if got, err := Place(members, load, PlacementConstraints{CPUs: 1, MemoryMB: 13 << 10}); err != nil || len(got) != 0 {
		t.Fatalf("placement must respect memory alone: %v, %v", got, err)
	}
}

func TestPlacementRanksProjectedLoadWithoutChargingInflightBudget(t *testing.T) {
	members := []Member{
		{Name: "fast", Role: "member", Threads: 24, VCPUBudget: 24, MemoryBudgetMB: 8192},
		{Name: "slow", Role: "member", Threads: 12, VCPUBudget: 12, MemoryBudgetMB: 8192},
	}
	load := map[string]NodeLoad{"fast": {VCPUs: 6}, "slow": {VCPUs: 2}}
	c := PlacementConstraints{CPUs: 4, MemoryMB: 1024}
	if got, err := Place(members, load, c); err != nil || !slices.Equal(got, []string{"fast", "slow"}) {
		t.Fatalf("post-placement fractions 10/24 and 6/12: got %v, %v; want fast first", got, err)
	}
	c.InFlight = map[string]NodeLoad{"fast": {VCPUs: 24}}
	if got, err := Place(members, load, c); err != nil || !slices.Equal(got, []string{"slow", "fast"}) {
		t.Fatalf("in-flight tally should move fast to the end, not remove it: got %v, %v", got, err)
	}
}

func TestPlacementWeightsHardwareThreads(t *testing.T) {
	members := []Member{
		{Name: "24-thread", Role: "member", Threads: 24, VCPUBudget: 36, MemoryBudgetMB: 64 << 10},
		{Name: "12-thread", Role: "member", Threads: 12, VCPUBudget: 36, MemoryBudgetMB: 64 << 10},
	}
	load := make(map[string]NodeLoad)
	for range 30 {
		candidates, err := Place(members, load, PlacementConstraints{CPUs: 1, MemoryMB: 1024})
		if err != nil || len(candidates) == 0 {
			t.Fatalf("placement = %v, %v", candidates, err)
		}
		node := candidates[0]
		used := load[node]
		used.VCPUs++
		used.MemoryMB += 1024
		load[node] = used
	}
	if fast, slow := load["24-thread"].VCPUs, load["12-thread"].VCPUs; fast != 20 || slow != 10 {
		t.Fatalf("30 boots placed as %g:%g, want 2:1 hardware weighting", fast, slow)
	}
}

func TestPlacementHardConstraints(t *testing.T) {
	members := []Member{
		{Name: "a", Role: "member", Threads: 24, VCPUBudget: 24, MemoryBudgetMB: 32 << 10},
		{Name: "b", Role: "member", Threads: 12, VCPUBudget: 12, MemoryBudgetMB: 16 << 10},
	}
	for _, tc := range []struct {
		name string
		c    PlacementConstraints
		want []string
	}{
		{"fork stays with source", PlacementConstraints{SourceNode: "b"}, []string{"b"}},
		{"resume only ready copies", PlacementConstraints{ReadyCopyNodes: []string{"b"}}, []string{"b"}},
		{"no copies ready", PlacementConstraints{ReadyCopyNodes: []string{}}, nil},
		{"volumes stay with owner", PlacementConstraints{VolumeNodes: []string{"b", "b"}}, []string{"b"}},
		{"user image stays with owner", PlacementConstraints{ImageNodes: []string{"b"}}, []string{"b"}},
		{"tier image everywhere", PlacementConstraints{}, []string{"a", "b"}},
		{"siblings stay together", PlacementConstraints{SiblingNodes: []string{"b", "b"}}, []string{"b"}},
		{"split siblings cannot be placed", PlacementConstraints{SiblingNodes: []string{"a", "b"}}, nil},
		{"different source and volume", PlacementConstraints{SourceNode: "b", VolumeNodes: []string{"a"}}, nil},
		{"copy and sibling constraints intersect", PlacementConstraints{ReadyCopyNodes: []string{"a"}, SiblingNodes: []string{"b"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Place(members, nil, tc.c)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("placement = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	if _, err := Place(members, nil, PlacementConstraints{VolumeNodes: []string{"a", "b"}}); !errors.Is(err, ErrVolumesOnDifferentNodes) {
		t.Fatalf("split volume placement: %v", err)
	}
}

func TestPlacedReservationsAreCountedAndExpire(t *testing.T) {
	s := testReplicatedStore(t)
	at := time.Date(2026, 1, 1, 0, 0, 0, 999999999, time.UTC)
	ctx := WithTime(t.Context(), at)
	for _, m := range []Member{{Name: "a", Address: "a:7443", Role: "member"}, {Name: "b", Address: "b:7443", Role: "member"}} {
		if err := s.EnrollMember(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := s.SetMemberCapacity(ctx, m.Name, 8, 16384, 4, 8192); err != nil {
			t.Fatal(err)
		}
	}
	for _, sb := range []Sandbox{
		{ID: "hot", Name: "hot", Node: "a", Status: "running", CPUs: 2, MemoryMB: 800},
		{ID: "cold", Name: "cold", Node: "a", Status: "stopped", CPUs: 32, MemoryMB: 9999},
		{ID: "tombstone", Name: "tombstone", Node: "a", Status: "destroying", CPUs: 32, MemoryMB: 9999},
		{ID: "gone", Name: "gone", Node: "a", Status: "destroyed", CPUs: 32, MemoryMB: 9999},
	} {
		if err := s.CreateSandbox(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}
	base := Reservation{ID: "leased", Name: "leased", UserID: "owner", Node: "a", CPUs: 2, MemoryMB: 1500, Lease: time.Nanosecond, MaxSandboxes: 10}
	if err := s.ReserveSandbox(ctx, base); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePersistentVolume(ctx, PersistentVolume{ID: "v", UserID: "owner", Name: "data", Node: "a", Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachPlacedVolume(ctx, "owner", "data", base.ID, "/data", false); err != nil {
		t.Fatal(err)
	}
	if load, err := s.NodeLoad(ctx); err != nil || load["a"] != (NodeLoad{VCPUs: 4, MemoryMB: 2300}) {
		t.Fatalf("node load = %+v, %v; want running plus reserved", load, err)
	}
	next := base
	next.ID, next.Name = "replacement", "replacement"
	next.MaxVCPUs = 100 // ingress limits must not override the advertised budget
	var capacity *SandboxCapacityUnavailable
	if err := s.ReserveSandbox(ctx, next); !errors.As(err, &capacity) {
		t.Fatalf("reservation after budget exhausted: %v", err)
	}
	down := base
	down.ID, down.Name, down.Node, down.Lease = "lost", "lost", "b", time.Hour
	if err := s.ReserveSandbox(ctx, down); err != nil {
		t.Fatal(err)
	}
	if err := s.ExpireReservations(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.SandboxReservationPending(ctx, base.ID); err != nil || !pending {
		t.Fatalf("lease expired one nanosecond early: %t, %v", pending, err)
	}
	if err := s.SetMemberDown(ctx, "b", true); err != nil {
		t.Fatal(err)
	}
	boundary := WithTime(ctx, at.Add(time.Nanosecond))
	if err := s.ExpireReservations(boundary); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{base.ID, down.ID} {
		if pending, err := s.SandboxReservationPending(ctx, id); err != nil || pending {
			t.Fatalf("expired reservation %s remained pending: %t, %v", id, pending, err)
		}
	}
	if err := s.ReserveSandbox(boundary, base); err != nil {
		t.Fatalf("expired lease didn't free the name and budget: %v", err)
	}
	if err := s.AttachPlacedVolume(boundary, "owner", "data", base.ID, "/data", false); err != nil {
		t.Fatalf("expired lease didn't release its volume: %v", err)
	}
}

func TestPendingSiblingReservationPinsOtherBoots(t *testing.T) {
	s := testReplicatedStore(t)
	ctx := t.Context()
	for _, name := range []string{"a", "b"} {
		if err := s.EnrollMember(ctx, Member{Name: name, Address: name + ":7443", Role: "member"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetMemberCapacity(ctx, name, 8, 8192, 8, 8192); err != nil {
			t.Fatal(err)
		}
	}
	r := Reservation{ID: "sa", Name: "sa", UserID: "owner", Node: "a", MaxSandboxes: 10, SiblingNetwork: true, Lease: time.Minute}
	if err := s.ReserveSandbox(ctx, r); err != nil {
		t.Fatal(err)
	}
	r.ID, r.Name, r.Node = "sb", "sb", "b"
	var capacity *SandboxCapacityUnavailable
	if err := s.ReserveSandbox(ctx, r); !errors.As(err, &capacity) {
		t.Fatalf("new sibling network split across two nodes: %v", err)
	}
	if err := s.CreatePersistentVolume(ctx, PersistentVolume{ID: "v", UserID: "owner", Name: "foreign", Node: "b", Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachPlacedVolume(ctx, "owner", "foreign", "sa", "/data", false); !errors.Is(err, ErrVolumeWrongNode) {
		t.Fatalf("reservation attached to a foreign volume: %v", err)
	}
}
