package store

import (
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"testing"
	"time"
)

func TestMemberEnrollmentAndRefresh(t *testing.T) {
	s := testReplicatedStore(t)
	joined := time.Date(2001, 1, 2, 3, 4, 5, 123456789, time.FixedZone("historical", 33))
	ctx := WithTime(t.Context(), joined)
	m := Member{Name: "first", Address: "127.0.0.1:7443", Role: "member"}
	if err := s.EnrollMember(ctx, m); err != nil {
		t.Fatal(err)
	}
	for _, other := range []Member{
		{Name: m.Name, Address: "127.0.0.1:7444", Role: "member"},
		{Name: "second", Address: m.Address, Role: "witness"},
	} {
		if err := s.EnrollMember(ctx, other); !errors.Is(err, ErrConflict) {
			t.Fatalf("enroll duplicate %+v: %v, want ErrConflict", other, err)
		}
	}
	if err := s.SetMemberCordoned(ctx, m.Name, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMemberCapacity(ctx, m.Name, 24, 128<<10, 20, 100<<10); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMemberDown(ctx, m.Name, true); err != nil {
		t.Fatal(err)
	}
	m.Address = "127.0.0.1:7444"
	m.Version = "new-build"
	m.CommandVersions = s.MaxCommandVersions()
	m.SchemaVersion = s.SchemaVersion()
	m.JoinedAt = joined.Add(time.Hour)
	if err := s.UpsertMember(WithTime(ctx, m.JoinedAt), m); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMemberDown(WithTime(ctx, m.JoinedAt), m.Name, true); err != nil {
		t.Fatal(err)
	}
	members, err := s.ListMembers(ctx)
	if err != nil || len(members) != 1 {
		t.Fatalf("list members: %+v, %v; want exactly one member", members, err)
	}
	got := members[0]
	if got.Name != m.Name || got.Address != m.Address || got.Role != m.Role || got.Version != m.Version ||
		got.SchemaVersion != m.SchemaVersion || !maps.Equal(got.CommandVersions, m.CommandVersions) ||
		!got.Cordoned || !got.JoinedAt.Equal(joined) {
		t.Fatalf("refresh did not update capabilities/address and retain cordon/join time: %+v", got)
	}
	if got.Threads != 24 || got.MemoryMB != 128<<10 || got.VCPUBudget != 20 || got.MemoryBudgetMB != 100<<10 ||
		!got.Down || !got.DownSince.Equal(joined) {
		t.Fatalf("refresh changed capacity or down state: %+v", got)
	}
	if err := s.SetMemberDown(ctx, m.Name, false); err != nil {
		t.Fatal(err)
	}
	if members, err := s.ListMembers(ctx); err != nil || len(members) != 1 || members[0].Down || !members[0].DownSince.IsZero() {
		t.Fatalf("mark up left the member down: %+v, %v", members, err)
	}
	if err := s.RemoveMember(ctx, m.Name); err != nil {
		t.Fatal(err)
	}
	if members, err := s.ListMembers(ctx); err != nil || len(members) != 0 {
		t.Fatalf("removed member remains visible: %+v, %v", members, err)
	}
}

func TestMemberFeaturesDuringRollingUpgrade(t *testing.T) {
	s := testReplicatedStore(t)
	ctx := t.Context()
	m := Member{
		Name: "first", Address: "127.0.0.1:7443", Role: "member",
		Version: "v2.8.5", CommandVersions: s.MaxCommandVersions(),
	}
	if err := s.EnrollMember(ctx, m); err != nil {
		t.Fatal(err)
	}
	check := func(feature string, version int, want bool) {
		t.Helper()
		members, err := s.ListMembers(ctx)
		if err != nil || len(members) != 1 {
			t.Fatalf("members = %v, %v", members, err)
		}
		got, down, err := s.ServingMemberSupports(ctx, m.Name, feature, version)
		if listed := members[0].SupportsFeature(feature, version); err != nil || down || got != want || listed != want {
			t.Fatalf("%s v%d supported = %t (listed %t), down = %t, error = %v; want supported = %t",
				feature, version, got, listed, down, err, want)
		}
		if !maps.Equal(m.CommandVersions, members[0].CommandVersions) {
			t.Fatalf("feature advertisement changed command support: %v", members[0].CommandVersions)
		}
	}
	refresh := func(features map[string]int) {
		t.Helper()
		m.Features = features
		if err := s.UpsertMember(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, feature := range []string{FeatureForwardAPI, FeaturePlaceReservation, FeatureThermalQuery} {
		check(feature, 1, true)
		check(feature, 2, false)
	}
	check("future.rpc", 1, false)
	refresh(map[string]int{})
	check(FeatureForwardAPI, 1, false)
	refresh(map[string]int{FeatureForwardAPI: 2, "future.rpc": 1})
	check(FeatureForwardAPI, 2, true)
	check(FeatureThermalQuery, 1, false)
	check("future.rpc", 1, true)

	// An old leader decodes the column as command versions alone. Exercise
	// its join predicate with a build that knows none of the feature keys.
	var raw []byte
	if err := s.db.QueryRowContext(ctx, `SELECT command_versions FROM members WHERE name = ?`, m.Name).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var legacyVersions map[string]int
	if err := json.Unmarshal(raw, &legacyVersions); err != nil {
		t.Fatal(err)
	}
	for typ, v := range legacyVersions {
		if m.CommandVersions[typ] < v {
			t.Fatalf("v2.8.5 would reject a join requiring %s v%d", typ, v)
		}
	}
	refresh(nil)
	check(FeatureForwardAPI, 1, true)
	check("future.rpc", 1, false)
}

func TestConsumeJoinTokenOnlyOneWinner(t *testing.T) {
	for _, mode := range []struct {
		name string
		open func(*testing.T) *Store
	}{
		{"local", testStore},
		{"replicated", testReplicatedStore},
	} {
		t.Run(mode.name, func(t *testing.T) {
			s := mode.open(t)
			now := time.Date(2001, 1, 2, 3, 4, 5, 0, time.UTC)
			ctx := WithTime(t.Context(), now)
			const hash = "token-hash"
			if err := s.CreateJoinToken(ctx, hash, "witness", now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			const contenders = 16
			start := make(chan struct{})
			type result struct {
				role string
				err  error
			}
			results := make(chan result, contenders)
			for range contenders {
				go func() {
					<-start
					role, err := s.ConsumeJoinToken(ctx, hash)
					results <- result{role, err}
				}()
			}
			close(start)
			var winners int
			for range contenders {
				got := <-results
				switch {
				case got.err == nil && got.role == "witness":
					winners++
				case errors.Is(got.err, ErrNotFound) && got.role == "":
				default:
					t.Errorf("unexpected consume result: role %q, err %v", got.role, got.err)
				}
			}
			if winners != 1 {
				t.Fatalf("join token granted %d times, want 1", winners)
			}
		})
	}
}

func TestConsumeJoinTokenExpiresAtCommandTime(t *testing.T) {
	s := testReplicatedStore(t)
	before := time.Date(2001, 1, 2, 3, 4, 5, 0, time.UTC)
	// A token is valid at the start of the second, but not one nanosecond
	// later. Variable-width timestamp text orders those two instants backward.
	expires := before.Add(time.Nanosecond)
	ctx := WithTime(t.Context(), before)
	for _, hash := range []string{"valid", "boundary"} {
		if err := s.CreateJoinToken(ctx, hash, "member", expires); err != nil {
			t.Fatal(err)
		}
	}
	if role, err := s.ConsumeJoinToken(ctx, "valid"); err != nil || role != "member" {
		t.Fatalf("consume before expiry: role %q, err %v; want member", role, err)
	}
	if role, err := s.ConsumeJoinToken(WithTime(ctx, expires), "boundary"); !errors.Is(err, ErrNotFound) || role != "" {
		t.Fatalf("consume at expiry: role %q, err %v; want ErrNotFound", role, err)
	}
	if role, err := s.ConsumeJoinToken(ctx, "unknown"); !errors.Is(err, ErrNotFound) || role != "" {
		t.Fatalf("consume unknown token: role %q, err %v; want ErrNotFound", role, err)
	}
}

func TestCommandGateRefusesLocalAndReplicatedProposals(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	blocked := errors.New("witness does not support this command")
	s.SetCommandGate(func(typ string, version int) error {
		if _, err := s.ListMembers(ctx); err != nil {
			return err
		}
		return blocked
	})
	checkRefusal := func() {
		t.Helper()
		err := s.CreateVolume(ctx, "data")
		var pending *ClusterUpgradePending
		if !errors.As(err, &pending) || pending.Type != "volume.legacy_create" || pending.Version != 1 || !errors.Is(err, blocked) {
			t.Fatalf("gate refusal = %v, want typed upgrade error wrapping %v", err, blocked)
		}
	}
	checkRefusal()
	if vols, err := s.ListVolumes(ctx); err != nil || len(vols) != 0 {
		t.Fatalf("refused local write left a volume: %+v, %v", vols, err)
	}
	replicator := &testReplicator{s: s}
	s.SetReplicator(replicator)
	checkRefusal()
	if replicator.index != 0 {
		t.Fatal("a refused proposal entered the log")
	}
	s.SetCommandGate(nil)
	if err := s.CreateVolume(ctx, "data"); err != nil {
		t.Fatalf("cleared gate should allow the write the gate previously refused: %v", err)
	}
}

func TestOpenClusteredDoesNotMigrateOldDB(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	const previous = 6 // Before the cluster membership migration.
	old, err := open(ctx, path, migrations[:previous])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenClustered(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if db, build, err := s.PendingMigrations(ctx); err != nil || db != previous || build != len(migrations) {
		t.Fatalf("pending schema after opening: db %d build %d, err %v; want %d %d", db, build, err, previous, len(migrations))
	}
	for _, table := range tableNames(t, s.db) {
		if table == "members" || table == "join_tokens" {
			t.Fatalf("OpenClustered installed application table %q", table)
		}
	}
}

func TestStampNodeClaimsOnlyStandaloneResources(t *testing.T) {
	s := testReplicatedStore(t)
	ctx := t.Context()
	for _, tc := range []struct{ name, node string }{{"local", ""}, {"remote", "other"}} {
		if err := s.CreateSandbox(ctx, Sandbox{ID: tc.name, Name: tc.name, Node: tc.node, CreatedBy: "owner", Status: "stopped"}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreatePersistentVolume(ctx, PersistentVolume{ID: tc.name, Name: tc.name, Node: tc.node, UserID: "owner", Status: "ready"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, node := range []string{"first", "later"} {
		if err := s.StampNode(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	for name, node := range map[string]string{"local": "first", "remote": "other"} {
		if sb, err := s.GetSandboxByID(ctx, name); err != nil || sb.Node != node {
			t.Errorf("sandbox %s after stamp: %+v, %v; want node %s", name, sb, err, node)
		}
		if vol, err := s.GetPersistentVolume(ctx, "owner", name); err != nil || vol.Node != node {
			t.Errorf("volume %s after stamp: %+v, %v; want node %s", name, vol, err, node)
		}
	}
}

func TestHasJoinResourcesExcludesBuiltInImagesAndDestroyedSandboxes(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	if err := s.CreateImage(ctx, ImageRecord{ID: "tier", Name: "minimal", Source: "built-in"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandbox(ctx, Sandbox{ID: "old", Name: "old", Status: "destroyed"}); err != nil {
		t.Fatal(err)
	}
	if yes, err := s.HasJoinResources(ctx); err != nil || yes {
		t.Fatalf("regenerable assets block joining: %v, %v", yes, err)
	}
	if err := s.ReserveSandbox(ctx, Reservation{ID: "booting", Name: "booting", UserID: "orphaned-owner", MaxSandboxes: 1}); err != nil {
		t.Fatal(err)
	}
	if yes, err := s.HasJoinResources(ctx); err != nil || !yes {
		t.Fatalf("an uncommitted reservation should block joining: %v, %v", yes, err)
	}
	if err := s.ReleaseSandbox(ctx, "booting"); err != nil {
		t.Fatal(err)
	}
	for _, img := range []ImageRecord{
		{ID: "custom", Name: "custom", UserID: "orphaned-owner"},
		{ID: "global", Name: "global", Source: "import:global"},
	} {
		if err := s.CreateImage(ctx, img); err != nil {
			t.Fatal(err)
		}
		if yes, err := s.HasJoinResources(ctx); err != nil || !yes {
			t.Errorf("custom image %q should block joining regardless of ownership: %v, %v", img.Name, yes, err)
		}
		if err := s.DeleteImageByID(ctx, img.ID); err != nil {
			t.Fatal(err)
		}
	}
}
