package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoreMutationDeterminism(t *testing.T) {
	local, first, second := testStore(t), testStore(t), testStore(t)
	replicator := &testReplicator{s: first, record: true}
	local.SetProposer("member-a")
	first.SetProposer("member-a")
	first.SetReplicator(replicator)
	replayStoreMutations(t, local)
	replayStoreMutations(t, first)
	second.SetCommandGate(func(string, int) error { return errors.New("replicated apply must not consult the proposal gate") })

	seen := make(map[commandKey]bool)
	replayCtx := WithTime(t.Context(), time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, entry := range replicator.log {
		var c Command
		if err := json.Unmarshal(entry.data, &c); err != nil {
			t.Fatal(err)
		}
		if (c.Header.Proposer != "member-a" && c.Header.Proposer != "member-b") ||
			c.Header.Index != 0 || c.Header.Time.Location() != time.UTC {
			t.Fatalf("invalid proposed header: %+v", c.Header)
		}
		seen[commandKey{c.Type, c.Version}] = true
		if response := second.ApplyCommand(replayCtx, entry.index, entry.data); !bytes.Equal(response, entry.result) {
			t.Fatalf("replay of %s at %d: got %s, want %s", c.Type, entry.index, response, entry.result)
		}
	}
	for key := range commandRegistry {
		if !seen[key] {
			t.Errorf("replay workload did not exercise %s version %d", key.typ, key.version)
		}
	}

	want := dumpStoreTables(t, first)
	assertStoreTables(t, want, dumpStoreTables(t, second))
	// Local mode has the same application rows without a Raft watermark.
	want["raft_state"] = nil
	assertStoreTables(t, want, dumpStoreTables(t, local))
}

type testLogEntry struct {
	index        uint64
	data, result []byte
}

type testReplicator struct {
	mu     sync.Mutex
	s      *Store
	index  uint64
	record bool
	log    []testLogEntry
}

func (r *testReplicator) Propose(ctx context.Context, data []byte) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.index++
	result := r.s.ApplyCommand(ctx, r.index, data)
	if r.record {
		r.log = append(r.log, testLogEntry{index: r.index, data: data, result: result})
	}
	return result, nil
}

func testReplicatedStore(t *testing.T) *Store {
	t.Helper()
	s := testStore(t)
	s.SetReplicator(&testReplicator{s: s})
	return s
}

func assertStoreTables(t *testing.T, want, got map[string][]string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("replicas have different tables: want %v; got %v", want, got)
	}
	for table, rows := range want {
		if other, ok := got[table]; !ok || !slices.Equal(rows, other) {
			t.Errorf("table %s differs: first %q; second %q", table, rows, other)
		}
	}
}

func replayStoreMutations(t *testing.T, s *Store) {
	const retention = 24 * time.Hour
	start := time.Date(2001, 1, 2, 3, 4, 5, 123456789, time.FixedZone("east", 2*3600))
	cutoff, end := start.Add(retention), start.Add(2*retention)
	ctx := WithTime(t.Context(), start)
	boundary := WithTime(ctx, cutoff)
	later := WithTime(ctx, end)
	at := start.UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	must(s.ApplyMigration(ctx, s.SchemaVersion()))
	must(s.EnrollMember(ctx, Member{Name: "member-a", Address: "member-a:7443", Role: "member", Version: "one",
		CommandVersions: map[string]int{"member.upsert": 1, "join_token.consume": 1}, SchemaVersion: s.SchemaVersion()}))
	must(s.SetMemberCordoned(boundary, "member-a", true))
	must(s.UpsertMember(later, Member{Name: "member-a", Address: "member-a:7443", Role: "member", Version: "two",
		CommandVersions: map[string]int{"join_token.consume": 1, "member.upsert": 1}, SchemaVersion: s.SchemaVersion()}))
	must(s.UpsertMember(ctx, Member{Name: "witness", Address: "witness:7443", Role: "witness"}))
	must(s.RemoveMember(later, "witness"))
	must(s.SetMemberCapacity(ctx, "member-a", 24, 65536, 24, 32768))
	must(s.CreateJoinToken(ctx, "token-hash", "witness", end.In(time.FixedZone("historical", 33))))
	if role, err := s.ConsumeJoinToken(boundary, "token-hash"); err != nil || role != "witness" {
		t.Fatalf("consume join token: got %q, %v; want witness", role, err)
	}
	if _, err := s.ConsumeJoinToken(boundary, "token-hash"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("consume used join token: got %v; want ErrNotFound", err)
	}
	must(s.CreateUser(ctx, User{ID: "usr", Name: "owner", APIKeyHash: "key", CreatedAt: at}))
	if subnet, err := s.CreateUserWithSubnet(ctx, User{ID: "unused", Name: "unused", APIKeyHash: "unused"}); err != nil || subnet != 1 {
		t.Fatalf("allocate subnet: got %d, %v; want 1", subnet, err)
	}
	must(s.DeleteUser(ctx, "unused"))
	must(s.RotateUserKey(ctx, "usr", "rotated-key"))
	if _, err := s.UpdateUserLimits(later, "owner", UserLimits{
		MaxSandboxes: new(8), MaxCPUsPerSandbox: new(4), MaxMemoryMBPerSandbox: new(4096),
		MaxVolumeStorageMB: new(32768), MaxImages: new(20), MaxSnapshots: new(9),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateUserLimits(ctx, "owner", UserLimits{MaxCPUsPerSandbox: new(8)}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sb1", "sb2"} {
		must(s.CreateSandbox(ctx, Sandbox{
			ID: id, Name: id, CreatedBy: "usr", Status: "running", KeepHot: true, CreatedAt: at,
			EngineMeta: json.RawMessage(`{ "engine": 1 }`), NetPolicy: json.RawMessage(`{ "default": "deny" }`),
		}))
	}
	must(s.propose(ctx, cmdStampNode, commandV1, "member-a", nil))
	must(s.StampNode(ctx, "member-a"))
	must(s.ReserveSandbox(ctx, Reservation{ID: "boot", UserID: "usr", Name: "boot", Node: "member-a", MaxSandboxes: 8}))
	must(s.CommitSandbox(boundary, &Sandbox{ID: "boot", Status: "running"}))
	must(s.UpdateSandboxStatus(ctx, "boot", "unknown"))
	must(s.UpdateSandboxEngine(ctx, "boot", "engine-boot", "10.0.0.2"))
	must(s.UpdateSandboxHasInit(ctx, "boot", true))
	must(s.UpdateSandboxKeepHot(ctx, "boot", true))
	must(s.RenameSandbox(ctx, "usr", "sb1", "renamed"))
	must(s.UpdateSandboxLabels(ctx, "usr", "sb1", map[string]string{"legacy": "yes"}, nil))
	must(s.UpdateSandboxLabels(ctx, "usr", "sb1", map[string]string{"pool": "live"}, []string{"legacy"}))
	must(s.SetShellToken(ctx, "sb1", "retained-hash"))
	must(s.SetShellToken(ctx, "sb2", "cleared-hash"))
	must(s.ClearShellToken(ctx, "sb2"))
	must(s.ReserveSandbox(ctx, Reservation{ID: "release", UserID: "usr", Name: "release", MaxSandboxes: 8}))
	must(s.ReleaseSandbox(later, "release"))
	for _, id := range []string{"delete-owned", "delete-by-id"} {
		must(s.CreateSandbox(ctx, Sandbox{ID: id, Name: id, CreatedBy: "usr", Status: "running"}))
	}
	must(s.DeleteSandbox(ctx, "usr", "delete-owned"))
	must(s.DeleteSandboxByID(ctx, "delete-by-id"))
	must(s.StopSandbox(boundary, "sb1"))
	must(s.StopSandboxUnexpected(later, "sb2"))
	must(s.ClearRestartPending(later, "sb2"))

	must(s.SetSecret(ctx, "usr", "API", []byte{0, 1, 2}))
	must(s.SetSecret(later, "usr", "API", []byte{0, 3, 4}))
	must(s.SetSecret(ctx, "usr", "UNUSED", []byte{3}))
	must(s.CreateSecretGrant(ctx, SecretGrant{ID: "unused-grant", UserID: "usr", SandboxID: "sb2", SecretName: "UNUSED", Placeholder: "unused"}))
	must(s.DeleteSecretGrantsForSecret(ctx, "usr", "UNUSED"))
	must(s.DeleteSecret(ctx, "usr", "UNUSED"))
	ca := SandboxCA{SandboxID: "sb1", UserID: "usr", CertPEM: "cert", KeyEnc: []byte{5, 6, 7}}
	must(s.PutSandboxCA(ctx, ca))
	must(s.PutSandboxCA(ctx, SandboxCA{SandboxID: "sb2", UserID: "usr", CertPEM: "cert2", KeyEnc: []byte{9}}))
	must(s.DeleteSandboxCA(later, "sb2"))
	grant := SecretGrant{ID: "grant", UserID: "usr", SandboxID: "sb1", SecretName: "API", Hosts: []string{"api.example.com"}, Placeholder: "placeholder"}
	must(s.CreateSecretGrant(ctx, grant))
	must(s.RevokeSecretGrant(later, "usr", grant.ID, end))
	must(s.CreateSecretGrant(ctx, SecretGrant{ID: "boot-grant", UserID: "usr", SandboxID: "boot", SecretName: "API", Placeholder: "boot"}))
	must(s.DeleteSandboxSecretGrants(later, "boot"))
	// JSON timestamps use minute-precision offsets; command arguments
	// must represent the original instants even in historical time zones.
	expiry := end.In(time.FixedZone("historical", 33))
	ca.CreatedAt = start.In(expiry.Location())
	must(s.CreateSnapshot(boundary, SnapshotRecord{
		ID: "snap", UserID: "usr", Name: "base", SourceSandbox: "sb1", CreatedAt: start,
		MemPath: "/snap/mem", VMPath: "/snap/vm", RootfsPath: "/snap/rootfs", ConfigPath: "/snap/config", ManifestJSON: `{"boot":true}`,
		Source: SnapshotSource{Image: "minimal", DiskSizeMB: 64},
		Substitution: SnapshotSubstitution{
			CA:     &ca,
			Grants: []SnapshotGrant{{SecretName: grant.SecretName, Hosts: grant.Hosts, Placeholder: grant.Placeholder, ExpiresAt: &expiry}},
		},
	}))
	must(s.CreateSnapshot(ctx, SnapshotRecord{ID: "snap-unused", UserID: "usr", Name: "unused"}))
	must(s.DeleteSnapshot(ctx, "usr", "unused"))
	must(s.StampNode(ctx, "member-a"))
	must(s.RegisterSnapshotCopy(ctx, "snap", 6<<20))
	s.SetProposer("member-b")
	copyAttempt, err := s.BeginSnapshotCopy(boundary, "snap", "member-a")
	must(err)
	must(s.FinishSnapshotCopy(later, "snap", copyAttempt, 4<<20, false))
	s.SetProposer("member-a")
	must(s.CreateSnapshotWithCopy(ctx, SnapshotRecord{ID: "snap-deleting", UserID: "usr", Name: "deleting"}, 1<<20))
	must(s.TombstoneSnapshot(boundary, "snap-deleting", false))
	must(s.FinishSnapshotCopyDeletion(later, "snap-deleting"))

	expired := cutoff.Add(-time.Nanosecond).In(time.FixedZone("EET", 2*3600))
	must(s.CreateTask(WithTime(ctx, expired), TaskRecord{ID: "old", UserID: "usr", Type: "pull", Status: "running", CreatedAt: expired}))
	must(s.CompleteTask(boundary, "old", `{"image":"base"}`))
	for _, id := range []string{"done", "failed"} {
		must(s.CreateTask(boundary, TaskRecord{ID: id, UserID: "usr", Type: "pull", Status: "running", CreatedAt: cutoff.UTC()}))
	}
	must(s.UpdateTaskProgress(boundary, "done", "unpacking"))
	must(s.CompleteTask(later, "done", `{"image":"live"}`))
	must(s.FailTask(later, "failed", "image missing"))
	if n, err := s.CleanupOldTasks(later, retention); err != nil || n != 1 {
		t.Fatalf("task cleanup: removed %d, err = %v; want 1", n, err)
	}

	must(s.CreatePublishRule(ctx, PublishRule{ID: "rule", SandboxID: "sb1", UserID: "usr", Alias: "route", Port: 80}))
	must(s.CreatePublishRule(ctx, PublishRule{ID: "stop", SandboxID: "sb2", UserID: "usr", Alias: "stop", Port: 80}))
	must(s.CreatePublishRule(ctx, PublishRule{ID: "delete", SandboxID: "sb2", UserID: "usr", Alias: "delete", Port: 81}))
	must(s.CreatePublishRule(ctx, PublishRule{ID: "orphan", SandboxID: "missing", UserID: "usr", Alias: "orphan", Port: 80}))
	must(s.DeletePublishRule(ctx, "usr", "sb2", 81))
	if n, err := s.DeletePublishRulesForSandbox(ctx, "sb2"); err != nil || n != 1 {
		t.Fatalf("delete sandbox routes: removed %d, err = %v; want 1", n, err)
	}
	if n, err := s.CleanupOrphanedPublishRules(ctx, "member-a"); err != nil || n != 1 {
		t.Fatalf("orphan route cleanup: removed %d, err = %v; want 1", n, err)
	}
	must(s.CreateVolume(ctx, "unused"))
	must(s.DeleteVolume(ctx, "unused"))
	must(s.CreateVolume(ctx, "legacy"))
	must(s.AttachVolume(ctx, "sb1", "legacy", "/legacy", false))
	must(s.AttachVolume(ctx, "sb2", "legacy", "/legacy", true))
	must(s.DetachVolumes(ctx, "sb2"))
	must(s.CreatePersistentVolume(ctx, PersistentVolume{
		ID: "volume", UserID: "usr", Name: "data", Node: "member-a", SizeMB: 64, FilePath: "/volumes/data.ext4", Status: "creating", CreatedAt: at,
	}))
	must(s.UpdatePersistentVolumeStatus(ctx, "usr", "data", "ready"))
	must(s.UpdatePersistentVolumeSize(ctx, "usr", "data", 128))
	must(s.UpdatePersistentVolumeSizeByID(later, "usr", "data", "volume", 256))
	must(s.AttachPersistentVolume(ctx, "usr", "data", "sb1", "/data", true))
	must(s.AttachPersistentVolume(ctx, "usr", "data", "sb2", "/data", true))
	must(s.DetachPersistentVolume(later, "usr", "data", "sb2"))
	must(s.AttachPersistentVolume(ctx, "usr", "data", "boot", "/data", true))
	must(s.DetachAllPersistentVolumesForSandbox(ctx, "boot"))
	must(s.SetMemberCordoned(ctx, "member-a", false))
	must(s.propose(boundary, cmdReserveSandbox, commandV2, Reservation{ID: "leased", UserID: "usr", Name: "leased", Node: "member-a",
		MaxSandboxes: 8, Lease: time.Minute, SiblingNetwork: true}, nil))
	must(s.AttachPlacedVolume(boundary, "usr", "data", "leased", "/leased", true))
	must(s.SetMemberDown(later, "member-a", true))
	must(s.ExpireReservations(later))
	must(s.SetMemberDown(later, "member-a", false))
	must(s.EnrollMember(ctx, Member{Name: "member-b", Address: "member-b:7443", Role: "member"}))
	must(s.SetMemberCapacity(ctx, "member-b", 12, 32768, 12, 16384))
	balanced := Reservation{ID: "balanced", UserID: "usr", Name: "balanced", CPUs: 8, MaxSandboxes: 8, Lease: time.Minute}
	var capacity *SandboxCapacityUnavailable
	if node, supported, err := s.ReserveSandboxWithPlacement(boundary, balanced, []string{"missing"}); node != "" || !supported || !errors.As(err, &capacity) {
		t.Fatalf("reserve with no eligible member: got %q, %t, %v; want capacity refusal", node, supported, err)
	}
	if node, supported, err := s.ReserveSandboxWithPlacement(boundary, balanced, []string{"member-b", "member-a"}); node != "member-a" || !supported || err != nil {
		t.Fatalf("reserve with placement: got %q, %t, %v; want member-a", node, supported, err)
	}
	must(s.ReleaseSandbox(later, balanced.ID))
	must(s.CreatePersistentVolume(ctx, PersistentVolume{ID: "unused-pv", UserID: "usr", Name: "unused", Node: "member-a", Status: "ready"}))
	must(s.AttachPersistentVolume(ctx, "usr", "unused", "missing", "/unused", false))
	if n, err := s.DetachOrphanedPersistentVolumes(ctx, "member-a"); err != nil || n != 1 {
		t.Fatalf("orphan attachment cleanup: detached %d, err = %v; want 1", n, err)
	}
	must(s.DeletePersistentVolume(ctx, "usr", "unused"))
	must(s.CreatePersistentVolume(ctx, PersistentVolume{ID: "routed-pv", UserID: "usr", Name: "routed", Node: "member-a", Status: "ready"}))
	must(s.DeletePersistentVolumeByID(later, "usr", "routed", "routed-pv"))
	must(s.CreateVolumeBackup(later, VolumeBackup{
		ID: "backup", UserID: "usr", VolumeName: "data", S3Key: "data/backup", SizeBytes: 4096, ConsistencyMode: "frozen", CreatedAt: end.UTC(),
	}))
	must(s.CreateVolumeBackup(ctx, VolumeBackup{ID: "backup-unused", UserID: "usr", VolumeName: "data"}))
	must(s.DeleteVolumeBackup(ctx, "usr", "backup-unused"))

	must(s.CreateImage(ctx, ImageRecord{
		ID: "img", UserID: "usr", Name: "base", Node: "member-a", FilePath: "/images/base.ext4", OCIConfigJSON: `{"Env":[]}`, CreatedAt: at,
	}))
	must(s.ShareImage(ctx, "img", "reader"))
	must(s.ShareImage(ctx, "img", "temporary"))
	must(s.UnshareImage(ctx, "img", "temporary"))
	must(s.CreateImage(ctx, ImageRecord{ID: "img-unused", UserID: "usr", Name: "unused"}))
	must(s.DeleteImage(ctx, "usr", "unused"))
	must(s.CreateImage(ctx, ImageRecord{ID: "img-failed", UserID: "usr", Name: "failed"}))
	must(s.DeleteImageByID(ctx, "img-failed"))
	must(s.CreateTemplate(ctx, Template{ID: "tmpl", Name: "base", Mounts: []TemplateMountSpec{{VolumeName: "data", Target: "/data"}}}))
	must(s.CreateTemplate(ctx, Template{ID: "tmpl-unused", Name: "unused"}))
	must(s.DeleteTemplate(ctx, "tmpl-unused"))

	must(s.InsertEvents(ctx, []Event{{Type: "sandbox.created", SandboxID: "sb1"}}))
	must(s.InsertEvents(boundary, []Event{{Type: "sandbox.stopped", SandboxID: "sb1"}}))
	must(s.InsertEvents(later, []Event{{Type: "volume.backup_created", UserID: "usr", Meta: map[string]any{"name": "data", "size": int64(1<<53 + 1)}}}))
	if n, err := s.PurgeOldEvents(later, retention); err != nil || n != 1 {
		t.Fatalf("event purge: removed %d, err = %v; want 1", n, err)
	}
	events, err := s.QueryEvents(ctx, EventFilter{UserID: "usr"})
	if err != nil || len(events) != 2 || !events[0].Timestamp.Equal(end.Truncate(time.Millisecond)) ||
		!events[1].Timestamp.Equal(cutoff.Truncate(time.Millisecond)) {
		t.Fatalf("events after purge: %v, err = %v; want the events at and after the cutoff", events, err)
	}

	// A SQL default with second precision can coincidentally match across both
	// runs, so also check these timestamps against the command itself.
	for _, query := range []string{
		`SELECT CAST(created_at AS TEXT) FROM publish_rules WHERE id = 'rule'`,
		`SELECT CAST(attached_at AS TEXT) FROM volume_attachments WHERE sandbox_id = 'sb1'`,
	} {
		var timestamp string
		if err := s.db.QueryRowContext(ctx, query).Scan(&timestamp); err != nil || timestamp != at.Format(time.DateTime) {
			t.Fatalf("%s: timestamp = %q, err = %v; want SQLite default shape at command time %v", query, timestamp, err, at)
		}
	}

	must(s.CreatePublishRule(boundary, PublishRule{ID: "boot-route", SandboxID: "boot", UserID: "usr", Alias: "boot-route", Port: 8080}))
	must(s.AttachPersistentVolume(boundary, "usr", "data", "boot", "/data", true))
	must(s.TombstoneSandbox(later, "usr", "boot", "member-a"))
}

func TestAppliedIndexSkipsReplays(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	recorder := &testReplicator{s: s, index: ^uint64(0) - 1, record: true}
	s.SetReplicator(recorder)
	if err := s.InsertEvents(ctx, []Event{{Type: "test"}}); err != nil {
		t.Fatal(err)
	}
	entry := recorder.log[0]
	requireCommandSuccess(t, s.ApplyCommand(ctx, entry.index, entry.data))
	requireCommandSuccess(t, s.ApplyCommand(ctx, entry.index-1, []byte("already applied")))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertEvents(ctx, []Event{{Type: "closed"}}); err == nil || len(recorder.log) != 1 {
		t.Fatalf("closed replica sent a mutation to its log (got %v)", err)
	}
	reopened, err := OpenReplica(ctx, s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	requireCommandSuccess(t, reopened.ApplyCommand(ctx, entry.index, entry.data))
	if events, err := reopened.QueryEvents(ctx, EventFilter{}); err != nil || len(events) != 1 || events[0].ID != 1 {
		t.Fatalf("events after replay = %+v, %v; want exactly the first event", events, err)
	}
	if n, err := reopened.AppliedIndex(ctx); err != nil || n != entry.index {
		t.Fatalf("reopened applied index = %d, %v; want %d", n, err, entry.index)
	}
}

func TestStoreSnapshotRestore(t *testing.T) {
	source, target := testStore(t), testStore(t)
	ctx := WithTime(t.Context(), time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	recorder := &testReplicator{s: source}
	source.SetReplicator(recorder)
	if err := source.InsertEvents(ctx, []Event{{Type: "purged"}}); err != nil {
		t.Fatal(err)
	}
	later := WithTime(ctx, now(ctx).Add(2*time.Hour))
	if n, err := source.PurgeOldEvents(later, time.Hour); err != nil || n != 1 {
		t.Fatalf("purge: got %d, %v; want 1", n, err)
	}
	if err := source.SetSecret(ctx, "owner", "new", []byte{0, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := target.SetSecret(ctx, "owner", "old", []byte{3}); err != nil {
		t.Fatal(err)
	}
	if err := target.RestoreSnapshot(ctx, strings.NewReader("not a SQLite database")); err == nil {
		t.Fatal("restored an invalid snapshot")
	}
	if value, err := target.GetSecretValue(ctx, "owner", "old"); err != nil || !bytes.Equal(value, []byte{3}) {
		t.Fatalf("bad snapshot changed the live store: %x, %v", value, err)
	}

	var image bytes.Buffer
	if err := source.WriteSnapshot(ctx, &image); err != nil {
		t.Fatal(err)
	}
	if err := target.RestoreSnapshot(ctx, &image); err != nil {
		t.Fatal(err)
	}
	assertStoreTables(t, dumpStoreTables(t, source), dumpStoreTables(t, target))
	if n, err := target.AppliedIndex(ctx); err != nil || n != recorder.index {
		t.Fatalf("restored applied index = %d, %v; want %d", n, err, recorder.index)
	}
	target.SetReplicator(&testReplicator{s: target, index: recorder.index})
	if err := target.InsertEvents(later, []Event{{Type: "after.restore"}}); err != nil {
		t.Fatal(err)
	}
	if events, err := target.QueryEvents(ctx, EventFilter{}); err != nil || len(events) != 1 || events[0].ID != 2 {
		t.Fatalf("restored event sequence reused a purged ID: %+v, %v", events, err)
	}
}

func TestInvalidCommandsDoNotAdvanceReplica(t *testing.T) {
	s := testStore(t)
	for _, data := range []string{
		`{"t":"unknown","v":1,"a":{}}`,
		`{"t":"sandbox.create","v":2,"a":{}}`,
		`{"t":"sandbox.create","v":1,"a":false}`,
		`not JSON`,
	} {
		raw := s.ApplyCommand(t.Context(), 9, []byte(data))
		var result CommandResult
		if err := json.Unmarshal(raw, &result); err != nil || result.Err == nil || result.Err.Kind != "internal" {
			t.Errorf("apply %q: got %s, %v; want internal wire error", data, raw, err)
		}
	}
	if n, err := s.AppliedIndex(t.Context()); err != nil || n != 0 {
		t.Fatalf("invalid command advanced applied index to %d: %v", n, err)
	}
}

func TestRejectedCommandRollsBackAndAdvancesReplica(t *testing.T) {
	ctx := t.Context()
	s := testReplicatedStore(t)
	grant := SnapshotGrant{SecretName: "secret", Placeholder: "duplicate"}
	snap := SnapshotRecord{
		ID: "snap", UserID: "user", Name: "base",
		Substitution: SnapshotSubstitution{
			CA: &SandboxCA{CertPEM: "cert", KeyEnc: []byte{1}}, Grants: []SnapshotGrant{grant, grant},
		},
	}
	localErr := testStore(t).CreateSnapshot(ctx, snap)
	if err := s.CreateSnapshot(ctx, snap); localErr == nil || err == nil || err.Error() != localErr.Error() {
		t.Fatalf("partial snapshot error = %v; want local error %v", err, localErr)
	}
	if n, err := s.AppliedIndex(ctx); err != nil || n != 1 {
		t.Fatalf("rejected command did not commit its index: %d, %v", n, err)
	}
	if _, err := s.GetSnapshot(ctx, snap.UserID, snap.Name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a rejected snapshot published a record: %v", err)
	}
	// Reusing the identity must succeed, including the CA and grant already
	// inserted before the failed statement.
	snap.Substitution.Grants = snap.Substitution.Grants[:1]
	if err := s.CreateSnapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
}

func TestReplicaSchemaMigratesThroughLog(t *testing.T) {
	ctx := t.Context()
	s, err := OpenClustered(ctx, filepath.Join(t.TempDir(), "joining.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	current, build, err := s.PendingMigrations(ctx)
	if current != 0 || build <= current || err != nil {
		t.Fatalf("joining replica auto-migrated: current = %d, build = %d, err = %v", current, build, err)
	}
	s.SetReplicator(&testReplicator{s: s})
	if err := s.ApplyMigration(ctx, build); err != nil {
		t.Fatal(err)
	}
	if current, _, err := s.PendingMigrations(ctx); current != build || err != nil {
		t.Fatalf("replicated migration left version %d, %v; want %d", current, err, build)
	}
	if n, err := s.AppliedIndex(ctx); n != 1 || err != nil {
		t.Fatalf("migration index = %d, %v; want 1", n, err)
	}
	if err := s.CreateUser(ctx, User{ID: "new", Name: "new", APIKeyHash: "hash"}); err != nil {
		t.Fatalf("schema unavailable after replicated migration: %v", err)
	}
}

func TestWireErrorRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		kind string
		err  error
	}{
		{"not_found", ErrNotFound},
		{"conflict", ErrConflict},
		{"in_use", ErrInUse},
		{"volume_attached", ErrVolumeAttached},
		{"schema_newer", errSchemaNewer},
		{"sandbox_name_conflict", &SandboxNameConflict{Name: "taken", ID: "boot-id", Creating: true}},
		{"sandbox_quota_exceeded", &SandboxQuotaExceeded{Count: 6, Max: 5}},
		{"sandbox_capacity_unavailable", &SandboxCapacityUnavailable{}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			original := fmt.Errorf("operation failed: %w", tc.err)
			data, err := json.Marshal(CommandResult{Err: toWireError(original)})
			if err != nil {
				t.Fatal(err)
			}
			var result CommandResult
			if err := json.Unmarshal(data, &result); err != nil || result.Err == nil || result.Err.Kind != tc.kind {
				t.Fatalf("encoded error = %s, %v; want kind %s", data, err, tc.kind)
			}
			got := result.Err.toError()
			if got.Error() != original.Error() {
				t.Errorf("error message = %q; want %q", got, original)
			}
			switch want := tc.err.(type) {
			case *SandboxNameConflict:
				var conflict *SandboxNameConflict
				if !errors.Is(got, ErrConflict) || !errors.As(got, &conflict) || *conflict != *want {
					t.Errorf("name conflict lost its type, boot identity or state: %+v", conflict)
				}
			case *SandboxQuotaExceeded:
				var quota *SandboxQuotaExceeded
				if !errors.As(got, &quota) || *quota != *want {
					t.Errorf("quota refusal lost its count or limit: %+v", quota)
				}
			case *SandboxCapacityUnavailable:
				var capacity *SandboxCapacityUnavailable
				if !errors.As(got, &capacity) {
					t.Errorf("capacity refusal lost its type: %v", got)
				}
			default:
				if !errors.Is(got, want) {
					t.Errorf("%v does not match sentinel %v", got, want)
				}
			}
		})
	}
}

func requireCommandSuccess(t *testing.T, raw []byte) {
	t.Helper()
	var result CommandResult
	if err := json.Unmarshal(raw, &result); err != nil || result.Err != nil {
		t.Fatalf("apply command: got %s, %v", raw, err)
	}
}

func dumpStoreTables(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	queryText := func(query string, args ...any) []string {
		t.Helper()
		rows, err := s.db.QueryContext(t.Context(), query, args...)
		if err != nil {
			t.Fatalf("query %s: %v", query, err)
		}
		defer rows.Close()
		var values []string
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				t.Fatal(err)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return values
	}
	identifier := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	tables := queryText(`SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name`)
	dump := make(map[string][]string, len(tables))
	for _, table := range tables {
		columns := queryText(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
		values := make([]string, len(columns))
		for i, column := range columns {
			columns[i] = identifier(column)
			// SQL literals preserve the stored time text that the driver would otherwise parse.
			values[i] = "quote(" + columns[i] + ")"
		}
		dump[table] = queryText(fmt.Sprintf(`SELECT %s FROM %s ORDER BY %s`, strings.Join(values, ` || ',' || `), identifier(table), strings.Join(columns, ", ")))
	}
	return dump
}
