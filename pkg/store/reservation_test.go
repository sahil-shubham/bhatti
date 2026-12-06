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

func enrollReservationMember(t *testing.T, s *Store, m Member) {
	t.Helper()
	ctx := t.Context()
	if err := s.EnrollMember(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMemberCapacity(ctx, m.Name, m.Threads, m.MemoryBudgetMB, m.VCPUBudget, m.MemoryBudgetMB); err != nil {
		t.Fatal(err)
	}
	if m.Down {
		if err := s.SetMemberDown(ctx, m.Name, true); err != nil {
			t.Fatal(err)
		}
	}
}

func reservationMembers() (Member, Member) {
	joined := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return Member{Name: "a", Address: "a:7443", Role: "member", JoinedAt: joined, Threads: 24, VCPUBudget: 48, MemoryBudgetMB: 8192},
		Member{Name: "b", Address: "b:7443", Role: "member", JoinedAt: joined.Add(time.Hour), Threads: 12, VCPUBudget: 24, MemoryBudgetMB: 8192}
}

func TestReserveSandboxV3ChoosesByPostPlacementLoad(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*Member, *Sandbox, *Reservation)
		candidates []string
		want       string
	}{
		{name: "a boot in progress shifts placement", want: "b"},
		{name: "tie favors more memory headroom", change: func(_ *Member, sb *Sandbox, _ *Reservation) { sb.CPUs = 4 }, want: "b"},
		{name: "equal memory headroom favors name", change: func(b *Member, sb *Sandbox, _ *Reservation) {
			b.MemoryBudgetMB, sb.CPUs = 7168, 4
		}, want: "a"},
		{name: "stopped VM ignored", change: func(_ *Member, sb *Sandbox, _ *Reservation) { sb.Status = "stopped" }, want: "a"},
		{name: "no member fits", change: func(_ *Member, _ *Sandbox, r *Reservation) { r.CPUs = 49 }},
		{name: "cordoned alternative ignored", change: func(b *Member, _ *Sandbox, _ *Reservation) { b.Cordoned = true }, want: "a"},
		{name: "down alternative ignored", change: func(b *Member, _ *Sandbox, _ *Reservation) { b.Down = true }, want: "a"},
		{name: "witness ignored", change: func(b *Member, _ *Sandbox, _ *Reservation) { b.Role = "witness" }, want: "a"},
		{name: "unadvertised capacity ignored", change: func(b *Member, _ *Sandbox, _ *Reservation) { b.Threads = 0 }, want: "a"},
		{name: "alternative CPU budget checked", change: func(b *Member, _ *Sandbox, _ *Reservation) { b.VCPUBudget = 3 }, want: "a"},
		{name: "alternative memory budget checked", change: func(b *Member, _ *Sandbox, _ *Reservation) { b.MemoryBudgetMB = 1023 }, want: "a"},
		{name: "outside candidates ignored", candidates: []string{"a", "removed-member"}, want: "a"},
		{name: "single candidate", candidates: []string{"a"}, want: "a"},
		{name: "legacy allocation counts only for its original member", change: func(_ *Member, sb *Sandbox, _ *Reservation) { sb.Node = "" }, want: "b"},
		{name: "request CPU defaults to one", change: func(b *Member, sb *Sandbox, r *Reservation) {
			b.MemoryBudgetMB, sb.CPUs, r.CPUs = 7000, 1, 0
		}, want: "a"},
		{name: "new sibling pin excludes the lighter alternative", change: func(_ *Member, sb *Sandbox, r *Reservation) {
			sb.CreatedBy, sb.NetPolicy, r.SiblingNetwork = r.UserID, json.RawMessage(`{"siblings":"allow"}`), true
		}, want: "a"},
		{name: "new sibling pin is outside the candidates", candidates: []string{"b"}, change: func(_ *Member, sb *Sandbox, r *Reservation) {
			sb.CreatedBy, sb.NetPolicy, r.SiblingNetwork = r.UserID, json.RawMessage(`{"siblings":"allow"}`), true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testReplicatedStore(t)
			ctx := t.Context()
			a, b := reservationMembers()
			existing := Sandbox{ID: "existing", Name: "existing", Node: a.Name, Status: "creating", CPUs: 8, MemoryMB: 1024}
			r := Reservation{ID: "new", Name: "new", UserID: "owner", EngineID: "boot", CPUs: 4, MemoryMB: 1024,
				MaxSandboxes: 10, Lease: time.Minute}
			candidates := tc.candidates
			if candidates == nil {
				candidates = []string{b.Name, a.Name}
			}
			if tc.change != nil {
				tc.change(&b, &existing, &r)
			}
			enrollReservationMember(t, s, a)
			enrollReservationMember(t, s, b)
			if err := s.CreateSandbox(ctx, existing); err != nil {
				t.Fatal(err)
			}
			node, supported, err := s.ReserveSandboxWithPlacement(ctx, r, candidates)
			var capacity *SandboxCapacityUnavailable
			if !supported || node != tc.want || (tc.want == "" && !errors.As(err, &capacity)) || (tc.want != "" && err != nil) {
				t.Fatalf("reserve: got %q, %t, %v; want %q, v3 support, capacity refusal only when no member fits", node, supported, err, tc.want)
			}
			if tc.want == "" {
				if pending, err := s.SandboxReservationPending(ctx, r.ID); err != nil || pending {
					t.Fatalf("refused placement left a reservation: %t, %v", pending, err)
				}
			} else if pending, err := s.GetSandboxReservation(ctx, r.ID, tc.want, r.UserID); err != nil || pending.Name != r.Name || pending.EngineID != r.EngineID {
				t.Fatalf("chosen member did not get the reservation: %+v, %v", pending, err)
			}
		})
	}
}

func TestReserveSandboxV2ReplayStaysBudgetOnly(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	a, b := reservationMembers()
	enrollReservationMember(t, s, a)
	enrollReservationMember(t, s, b)
	if err := s.CreateSandbox(ctx, Sandbox{ID: "existing", Name: "existing", Node: a.Name, Status: "creating", CPUs: 8, MemoryMB: 1024}); err != nil {
		t.Fatal(err)
	}
	// Old decoders ignore unknown fields. Even v3 hints on a v2 entry must
	// not change the outcome of a reservation that fits the target's budget.
	args := json.RawMessage(`{"ID":"old","Name":"old","UserID":"owner","Node":"a","CPUs":4,"MemoryMB":1024,
		"MaxSandboxes":10,"Lease":60000000000,"Candidates":["a","b"]}`)
	command, err := json.Marshal(Command{Type: cmdReserveSandbox, Version: commandV2, Header: CommandHeader{Time: a.JoinedAt}, Args: args})
	if err != nil {
		t.Fatal(err)
	}
	requireCommandSuccess(t, s.ApplyCommand(ctx, 1, command))
	if _, err := s.GetSandboxReservation(ctx, "old", a.Name, "owner"); err != nil {
		t.Fatalf("v2 did not reserve on the requested member: %v", err)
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
