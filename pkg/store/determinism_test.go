package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStoreMutationDeterminism(t *testing.T) {
	first, second := testStore(t), testStore(t)
	replayStoreMutations(t, first, 0)
	replayStoreMutations(t, second, 2*time.Millisecond)

	want, got := dumpStoreTables(t, first), dumpStoreTables(t, second)
	if len(want) != len(got) {
		t.Fatalf("replicas have different tables: first %v; second %v", want, got)
	}
	for table, rows := range want {
		if other, ok := got[table]; !ok || !slices.Equal(rows, other) {
			t.Errorf("table %s differs: first %q; second %q", table, rows, other)
		}
	}
}

func replayStoreMutations(t *testing.T, s *Store, delay time.Duration) {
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
		time.Sleep(delay)
	}

	must(s.CreateUser(ctx, User{ID: "usr", Name: "owner", APIKeyHash: "key", CreatedAt: at}))
	must(s.CreateUser(ctx, User{ID: "unused", Name: "unused", APIKeyHash: "unused", CreatedAt: at}))
	must(s.DeleteUser(ctx, "unused"))
	for _, id := range []string{"sb1", "sb2"} {
		must(s.CreateSandbox(ctx, Sandbox{ID: id, Name: id, CreatedBy: "usr", Status: "running", KeepHot: true, CreatedAt: at}))
	}
	must(s.StopSandbox(boundary, "sb1"))
	must(s.StopSandboxUnexpected(later, "sb2"))

	must(s.SetSecret(ctx, "usr", "API", []byte{0, 1, 2}))
	must(s.SetSecret(later, "usr", "API", []byte{0, 3, 4}))
	ca := SandboxCA{SandboxID: "sb1", UserID: "usr", CertPEM: "cert", KeyEnc: []byte{5, 6, 7}}
	must(s.PutSandboxCA(ctx, ca))
	grant := SecretGrant{ID: "grant", UserID: "usr", SandboxID: "sb1", SecretName: "API", Hosts: []string{"api.example.com"}, Placeholder: "placeholder"}
	must(s.CreateSecretGrant(ctx, grant))
	must(s.CreateSnapshot(boundary, SnapshotRecord{
		ID: "snap", UserID: "usr", Name: "base", SourceSandbox: "sb1", CreatedAt: start,
		Source: SnapshotSource{Image: "minimal", DiskSizeMB: 64},
		Substitution: SnapshotSubstitution{
			CA:     &ca,
			Grants: []SnapshotGrant{{SecretName: grant.SecretName, Hosts: grant.Hosts, Placeholder: grant.Placeholder}},
		},
	}))

	expired := cutoff.Add(-time.Nanosecond).In(time.FixedZone("EET", 2*3600))
	must(s.CreateTask(WithTime(ctx, expired), TaskRecord{ID: "old", UserID: "usr", Type: "pull", Status: "running", CreatedAt: expired}))
	must(s.CompleteTask(boundary, "old", `{"image":"base"}`))
	for _, id := range []string{"done", "failed"} {
		must(s.CreateTask(boundary, TaskRecord{ID: id, UserID: "usr", Type: "pull", Status: "running", CreatedAt: cutoff.UTC()}))
	}
	must(s.CompleteTask(later, "done", `{"image":"live"}`))
	must(s.FailTask(later, "failed", "image missing"))
	if n, err := s.CleanupOldTasks(later, retention); err != nil || n != 1 {
		t.Fatalf("task cleanup: removed %d, err = %v; want 1", n, err)
	}

	must(s.CreatePublishRule(ctx, PublishRule{ID: "rule", SandboxID: "sb1", UserID: "usr", Alias: "route", Port: 80}))
	must(s.CreateVolume(ctx, "unused"))
	must(s.DeleteVolume(ctx, "unused"))
	must(s.CreateVolume(ctx, "legacy"))
	must(s.AttachVolume(ctx, "sb1", "legacy", "/legacy", false))
	must(s.CreatePersistentVolume(ctx, PersistentVolume{
		ID: "volume", UserID: "usr", Name: "data", SizeMB: 64, FilePath: "/volumes/data.ext4", Status: "ready", CreatedAt: at,
	}))
	must(s.AttachPersistentVolume(ctx, "usr", "data", "sb1", "/data", true))
	must(s.AttachPersistentVolume(ctx, "usr", "data", "sb2", "/data", true))
	must(s.DetachPersistentVolume(later, "usr", "data", "sb2"))
	must(s.CreateVolumeBackup(later, VolumeBackup{
		ID: "backup", UserID: "usr", VolumeName: "data", S3Key: "data/backup", SizeBytes: 4096, ConsistencyMode: "frozen", CreatedAt: end.UTC(),
	}))

	must(s.InsertEvents(ctx, []Event{{Type: "sandbox.created", SandboxID: "sb1"}}))
	must(s.InsertEvents(boundary, []Event{{Type: "sandbox.stopped", SandboxID: "sb1"}}))
	must(s.InsertEvents(later, []Event{{Type: "volume.backup_created", UserID: "usr", Meta: map[string]any{"name": "data", "size": 4096}}}))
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
