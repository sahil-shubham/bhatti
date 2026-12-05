package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestSnapshotCopyLeaseAndDeletion(t *testing.T) {
	s := testReplicatedStore(t)
	at := time.Date(2026, 2, 3, 4, 5, 6, 789, time.UTC)
	ctx := WithTime(t.Context(), at)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, node := range []string{"a", "b"} {
		must(s.UpsertMember(ctx, Member{Name: node, Address: node + ":7443", Role: "member"}))
	}
	snap := snapshotFixture("golden", "alice", "base")
	s.SetProposer("a")
	must(s.CreateSnapshotWithCopy(ctx, snap, 6<<20))
	s.SetProposer("b")
	first, err := s.BeginSnapshotCopy(ctx, snap.ID, "a")
	must(err)
	if _, err := s.BeginSnapshotCopy(WithTime(ctx, at.Add(SnapshotCopyLease-time.Nanosecond)), snap.ID, "a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("reclaimed a live upload: %v", err)
	}
	later := WithTime(ctx, at.Add(SnapshotCopyLease))
	second, err := s.BeginSnapshotCopy(later, snap.ID, "a")
	must(err)
	if err := s.FinishSnapshotCopy(later, snap.ID, first, 4<<20, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("an expired attempt finished a replacement upload: %v", err)
	}
	s.SetProposer("a")
	if err := s.FinishSnapshotCopy(later, snap.ID, second, 4<<20, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("a source finished another holder's upload: %v", err)
	}
	if got, err := s.ReadyCopyNodes(ctx, snap.ID); err != nil || !slices.Equal(got, []string{"a"}) {
		t.Fatalf("unpublished upload was eligible for resume: %v, %v", got, err)
	}
	s.SetProposer("b")
	must(s.FinishSnapshotCopy(later, snap.ID, second, 4<<20, false))
	if got, err := s.ReadyCopyNodes(ctx, snap.ID); err != nil || !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("ready copy nodes = %v, %v", got, err)
	}

	must(s.TombstoneSnapshot(later, snap.ID, false))
	if got, err := s.ReadyCopyNodes(ctx, snap.ID); err != nil || len(got) != 0 {
		t.Fatalf("deleted copies can still be placed: %v, %v", got, err)
	}
	if list, err := s.ListSnapshots(ctx, snap.UserID); err != nil || len(list) != 0 {
		t.Fatalf("a tombstoned snapshot is still visible: %v, %v", list, err)
	}
	must(s.FinishSnapshotCopyDeletion(later, snap.ID))
	if err := s.CreateSnapshotWithCopy(ctx, snapshotFixture("new", snap.UserID, snap.Name), 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("name could be reused before every holder reaped it: %v", err)
	}
	s.SetProposer("a")
	must(s.FinishSnapshotCopyDeletion(later, snap.ID))
	if _, err := s.ReadyCopyNodes(ctx, snap.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("logical snapshot survived the last deletion: %v", err)
	}
	must(s.CreateSnapshotWithCopy(ctx, snapshotFixture("new", snap.UserID, snap.Name), 0))
}

func TestLegacySnapshotCopyOwner(t *testing.T) {
	ctx := t.Context()
	const p2 = 7 // The last P2 schema step added cluster membership.
	s, err := open(ctx, filepath.Join(t.TempDir(), "state.db"), migrations[:p2])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	first := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	must(s.UpsertMember(ctx, Member{Name: "first", Address: "first:7443", Role: "member", JoinedAt: first}))
	must(s.UpsertMember(ctx, Member{Name: "elsewhere", Address: "elsewhere:7443", Role: "member", JoinedAt: first.Add(time.Second)}))
	must(s.CreateSandbox(ctx, Sandbox{ID: "sb1", Name: "source", CreatedBy: "alice", Node: "elsewhere", Status: "destroyed"}))
	must(s.CreateSnapshot(ctx, snapshotFixture("checkpoint", "alice", "checkpoint")))
	imp := snapshotFixture("import", "alice", "import")
	imp.SourceSandbox = ""
	must(s.CreateSnapshot(ctx, imp))
	check := func() {
		for id, node := range map[string]string{"checkpoint": "elsewhere", "import": "first"} {
			t.Helper()
			if got, err := s.ReadyCopyNodes(ctx, id); err != nil || !slices.Equal(got, []string{node}) {
				t.Fatalf("legacy %s copy nodes = %v, %v; want [%s]", id, got, err, node)
			}
		}
	}
	check() // A rolling upgrade can read the record before applying the ladder step.
	must(s.ApplyMigration(ctx, s.SchemaVersion()))
	check()
	must(s.RemoveMember(ctx, "first"))
	check() // A membership change cannot reinterpret the import's owner.
}
