package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestConcurrentSandboxReservations(t *testing.T) {
	for _, mode := range []struct {
		name string
		open func(*testing.T) *Store
	}{
		{name: "local", open: testStore},
		{name: "replicated", open: testReplicatedStore},
	} {
		t.Run(mode.name, func(t *testing.T) { testConcurrentSandboxReservations(t, mode.open) })
	}
}

func testConcurrentSandboxReservations(t *testing.T, open func(*testing.T) *Store) {
	for _, tc := range []struct {
		name  string
		quota bool
	}{
		{name: "name"},
		{name: "last quota slot", quota: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			limit := 20
			if tc.quota {
				limit = 2
				if err := s.CreateSandbox(t.Context(), Sandbox{ID: "existing", Name: "existing", CreatedBy: "owner", Status: "stopped"}); err != nil {
					t.Fatal(err)
				}
			}
			start := make(chan struct{})
			results := make(chan error, 20)
			for i := range cap(results) {
				go func() {
					<-start
					id := fmt.Sprintf("sandbox-%d", i)
					name := "same"
					if tc.quota {
						name = id
					}
					results <- s.ReserveSandbox(t.Context(), Reservation{ID: id, UserID: "owner", Name: name, MaxSandboxes: limit})
				}()
			}
			close(start)
			var winners int
			for range cap(results) {
				err := <-results
				if err == nil {
					winners++
					continue
				}
				if tc.quota {
					var quota *SandboxQuotaExceeded
					if !errors.As(err, &quota) || quota.Count != 2 || quota.Max != 2 {
						t.Errorf("loser's error = %v, want quota 2/2", err)
					}
				} else {
					var conflict *SandboxNameConflict
					if !errors.As(err, &conflict) || conflict.Name != "same" || !conflict.Creating {
						t.Errorf("loser's error = %v, want name reserved by a boot", err)
					}
				}
			}
			if winners != 1 {
				t.Fatalf("%d requests won, want one", winners)
			}
		})
	}
}

func TestSandboxReservationBudget(t *testing.T) {
	t.Run("local", func(t *testing.T) { testSandboxReservationBudget(t, testStore(t)) })
	t.Run("replicated", func(t *testing.T) { testSandboxReservationBudget(t, testReplicatedStore(t)) })
}

func testSandboxReservationBudget(t *testing.T, s *Store) {
	ctx := t.Context()
	for _, sb := range []Sandbox{
		{ID: "legacy", Name: "legacy", Status: "running", CPUs: 2, MemoryMB: 768},
		{ID: "failed-stop", Name: "failed-stop", Node: "self", Status: "unknown", CPUs: 1, MemoryMB: 256},
		{ID: "cold", Name: "cold", Node: "self", Status: "stopped", CPUs: 32, MemoryMB: 8192},
		{ID: "gone", Name: "gone", Node: "self", Status: "destroyed", CPUs: 32, MemoryMB: 8192},
		{ID: "remote", Name: "remote", Node: "other", Status: "running", CPUs: 32, MemoryMB: 8192},
	} {
		if err := s.CreateSandbox(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}
	request := Reservation{ID: "fits", Name: "fits", Node: "self", UserID: "owner", CPUs: 1, MemoryMB: 1024,
		MaxSandboxes: 10, MaxVCPUs: 4, MaxMemoryMB: 2048}
	if err := s.ReserveSandbox(ctx, request); err != nil {
		t.Fatalf("reservation should exactly fit both limits: %v", err)
	}
	cpu := Reservation{ID: "cpu", Name: "cpu", Node: "self", UserID: "owner", CPUs: 1, MemoryMB: 512,
		MaxSandboxes: 10, MaxVCPUs: 4}
	mem := Reservation{ID: "mem", Name: "mem", Node: "self", UserID: "owner", CPUs: 1, MemoryMB: 1024,
		MaxSandboxes: 10, MaxMemoryMB: 2048}
	requireRefusal := func(r Reservation) {
		t.Helper()
		var capacity *SandboxCapacityUnavailable
		if err := s.ReserveSandbox(ctx, r); !errors.As(err, &capacity) {
			t.Fatalf("%s budget: got %v, want capacity refusal", r.Name, err)
		}
	}
	requireRefusal(cpu)
	requireRefusal(mem)
	if err := s.CommitSandbox(ctx, &Sandbox{ID: request.ID, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	requireRefusal(cpu)
	requireRefusal(mem)
	if err := s.StopSandbox(ctx, request.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveSandbox(ctx, cpu); err != nil {
		t.Fatalf("stopped sandbox still consumes capacity: %v", err)
	}
	requireRefusal(mem)
	if err := s.ReleaseSandbox(ctx, cpu.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveSandbox(ctx, mem); err != nil {
		t.Fatalf("released reservation still consumes capacity: %v", err)
	}
}

func TestReservationOnlyVisibleAfterCommit(t *testing.T) {
	t.Run("local", func(t *testing.T) { testReservationOnlyVisibleAfterCommit(t, testStore(t)) })
	t.Run("replicated", func(t *testing.T) { testReservationOnlyVisibleAfterCommit(t, testReplicatedStore(t)) })
}

func testReservationOnlyVisibleAfterCommit(t *testing.T, s *Store) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctx := WithTime(t.Context(), at)
	r := Reservation{ID: "pending", UserID: "owner", Name: "example", Node: "self", EngineID: "boot", CPUs: 2, MemoryMB: 1024, MaxSandboxes: 5}
	if err := s.ReserveSandbox(ctx, r); err != nil {
		t.Fatal(err)
	}
	for _, query := range []func() (*Sandbox, error){
		func() (*Sandbox, error) { return s.GetSandbox(ctx, r.UserID, r.ID) },
		func() (*Sandbox, error) { return s.GetSandbox(ctx, r.UserID, r.Name) },
		func() (*Sandbox, error) { return s.GetActiveSandboxByName(ctx, r.UserID, r.Name) },
		func() (*Sandbox, error) { return s.GetSandboxByID(ctx, r.ID) },
		func() (*Sandbox, error) { return s.GetSandboxByEngineID(ctx, r.EngineID) },
	} {
		if got, err := query(); got != nil || !errors.Is(err, ErrNotFound) {
			t.Fatalf("lookup exposed the reservation: %+v, %v", got, err)
		}
	}
	for _, list := range []func(context.Context) ([]Sandbox, error){
		s.ListAllSandboxes,
		func(ctx context.Context) ([]Sandbox, error) { return s.ListSandboxesWithFilter(ctx, r.UserID, nil) },
		func(ctx context.Context) ([]Sandbox, error) { return s.ListNodeSandboxes(ctx, r.Node) },
	} {
		if rows, err := list(ctx); len(rows) != 0 || err != nil {
			t.Fatalf("list exposed the reservation: %+v, %v", rows, err)
		}
	}
	if count, err := s.CountUserSandboxes(ctx, r.UserID); count != 1 || err != nil {
		t.Fatalf("reservation must count for quota: %d, %v", count, err)
	}
	if err := s.InsertEvents(ctx, []Event{{Type: "sandbox.test", SandboxID: r.ID}}); err != nil {
		t.Fatal(err)
	}
	if events, err := s.QueryEvents(ctx, EventFilter{UserID: r.UserID}); len(events) != 0 || err != nil {
		t.Fatalf("event owner inference disclosed the reservation: %+v, %v", events, err)
	}

	committedAt := at.Add(time.Second)
	final := Sandbox{
		ID: r.ID, EngineID: r.EngineID, Status: "running", IP: "10.0.1.2", TemplateID: "template", Image: "browser",
		KeepHot: true, HasInit: true, DiskSizeMB: 2048, Labels: map[string]string{"pool": "test"},
		EngineMeta: json.RawMessage(`{"boot":true}`), NetPolicy: json.RawMessage(`{"default":"deny"}`),
	}
	if err := s.CommitSandbox(WithTime(ctx, committedAt), &final); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseSandbox(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSandbox(ctx, r.UserID, r.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.Node != r.Node || got.CPUs != r.CPUs || got.MemoryMB != r.MemoryMB || got.EngineID != r.EngineID ||
		got.IP != final.IP || got.TemplateID != final.TemplateID || got.Image != final.Image || got.DiskSizeMB != final.DiskSizeMB ||
		!got.KeepHot || !got.HasInit || got.Status != "running" || got.Labels["pool"] != "test" ||
		string(got.EngineMeta) != string(final.EngineMeta) || string(got.NetPolicy) != string(final.NetPolicy) ||
		!got.CreatedAt.Equal(committedAt) || !final.CreatedAt.Equal(committedAt) {
		t.Fatalf("commit did not retain the admitted resources and boot result: %+v", got)
	}
	if err := s.InsertEvents(ctx, []Event{{Type: "sandbox.test", SandboxID: r.ID}}); err != nil {
		t.Fatal(err)
	}
	if events, err := s.QueryEvents(ctx, EventFilter{UserID: r.UserID}); len(events) != 1 || err != nil {
		t.Fatalf("event owner inference missed the committed sandbox: %+v, %v", events, err)
	}
}
