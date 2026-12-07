package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type admissionEngine struct {
	*mockEngine
	started  chan struct{}
	release  chan struct{}
	firstErr error
	creates  atomic.Int32
}

func (e *admissionEngine) Create(ctx context.Context, spec engine.SandboxSpec) (engine.SandboxInfo, error) {
	if e.creates.Add(1) == 1 {
		close(e.started)
		<-e.release
		if e.firstErr != nil {
			return engine.SandboxInfo{}, e.firstErr
		}
	}
	return e.mockEngine.Create(ctx, spec)
}

func setupAdmission(t *testing.T, eng engine.Engine, limit int, opts ...ServerOption) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	st, err := store.New(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateUser(t.Context(), store.User{
		ID: "owner", Name: "owner", APIKeyHash: sha256Hex(testAPIKey),
		MaxSandboxes: limit, MaxCPUsPerSandbox: 6, MaxMemoryMBPerSandbox: 4096,
	}); err != nil {
		t.Fatal(err)
	}
	srv := New(eng, st, dir, opts...)
	t.Cleanup(srv.Close)
	return srv, path
}

func admissionRequest(srv *Server, ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	resp := httptest.NewRecorder()
	srv.ServeHTTP(resp, req)
	return resp
}

func TestConcurrentSameNameCreateBootsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := &admissionEngine{mockEngine: newMockEngine(), started: make(chan struct{}), release: make(chan struct{})}
		srv, _ := setupAdmission(t, eng, 1)
		post := func(done chan<- *httptest.ResponseRecorder) {
			done <- admissionRequest(srv, t.Context(), http.MethodPost, "/sandboxes", `{"name":"once"}`)
		}
		first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go post(first)
		<-eng.started
		go post(second)
		synctest.Wait() // The second request can run all the way to its only wait.
		close(eng.release)
		winner, loser := <-first, <-second
		if n := eng.creates.Load(); n != 1 {
			t.Fatalf("same-name requests booted %d VMs (statuses %d and %d), want one", n, winner.Code, loser.Code)
		}
		if winner.Code != 201 || loser.Code != 200 || loser.Header().Get("X-Bhatti-Existing") != "true" {
			t.Fatalf("responses: first %d %s; second %d %s headers %v", winner.Code, winner.Body, loser.Code, loser.Body, loser.Header())
		}
		var made, existing store.Sandbox
		if err := json.Unmarshal(winner.Body.Bytes(), &made); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(loser.Body.Bytes(), &existing); err != nil {
			t.Fatal(err)
		}
		if existing.ID == "" || existing.ID != made.ID || existing.EngineID != made.EngineID || existing.Status != "running" {
			t.Fatalf("loser got %+v, want the committed sandbox %+v", existing, made)
		}
		retry := admissionRequest(srv, t.Context(), http.MethodPost, "/sandboxes", `{"name":"once"}`)
		if retry.Code != 429 || retry.Header().Get("Retry-After") != "5" ||
			retry.Body.String() != "{\"code\":\"quota_exceeded\",\"error\":\"sandbox limit reached (1/1)\"}\n" {
			t.Fatalf("a retry at the committed limit: %d %s headers %v", retry.Code, retry.Body, retry.Header())
		}

		// Losing the successful response must still be recoverable when
		// that create consumed the final slot.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/sandboxes", strings.NewReader(`{"name":"once"}`))
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Bhatti-Create-Replay", "true")
		replay := httptest.NewRecorder()
		srv.ServeHTTP(replay, req)
		var replayed store.Sandbox
		if err := json.Unmarshal(replay.Body.Bytes(), &replayed); err != nil ||
			replay.Code != 200 || replay.Header().Get("X-Bhatti-Existing") != "true" || replayed.ID != made.ID || eng.creates.Load() != 1 {
			t.Fatalf("lost-response replay created or returned the wrong sandbox: %d %s (%v)", replay.Code, replay.Body, err)
		}
	})
}

func TestFailedBootReleasesReservationAndAttachments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		eng := &admissionEngine{mockEngine: newMockEngine(), started: make(chan struct{}), release: make(chan struct{}), firstErr: errors.New("boot failed")}
		srv, path := setupAdmission(t, eng, 1, WithNodeName("self"))
		if err := srv.store.CreatePersistentVolume(ctx, store.PersistentVolume{
			ID: "volume", UserID: "owner", Name: "data", Status: "ready", Node: "self",
		}); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		// A read after boot starts cannot detect a window in which an
		// attachment existed without its sandbox. Check at insertion.
		if _, err := db.Exec(`CREATE TRIGGER require_sandbox BEFORE INSERT ON volume_attachments
			WHEN NOT EXISTS (SELECT 1 FROM sandboxes WHERE id = NEW.sandbox_id)
			BEGIN SELECT RAISE(ABORT, 'attachment without a sandbox'); END`); err != nil {
			t.Fatal(err)
		}
		body := `{"name":"retriable","persistent_volumes":[{"name":"data","mount":"/data"}]}`
		done := make(chan *httptest.ResponseRecorder, 1)
		release := sync.OnceFunc(func() { close(eng.release) })
		defer release()
		go func() { done <- admissionRequest(srv, ctx, http.MethodPost, "/sandboxes", body) }()
		synctest.Wait()
		select {
		case <-eng.started:
		case resp := <-done:
			t.Fatalf("attachment prevented boot: %d %s", resp.Code, resp.Body)
		default:
			t.Fatal("create did not reach boot")
		}
		attached, err := srv.store.GetPersistentVolume(ctx, "owner", "data")
		if err != nil || len(attached.Attachments) != 1 {
			t.Fatalf("volume not reserved during boot: %+v, %v", attached, err)
		}
		inspect := admissionRequest(srv, ctx, http.MethodGet, "/sandboxes/retriable", "")
		if inspect.Code != 404 {
			t.Fatalf("an uncommitted sandbox was visible: %d %s", inspect.Code, inspect.Body)
		}
		publicVolume := admissionRequest(srv, ctx, http.MethodGet, "/volumes/data", "")
		var public store.PersistentVolume
		if err := json.Unmarshal(publicVolume.Body.Bytes(), &public); err != nil || publicVolume.Code != 200 || len(public.Attachments) != 0 {
			t.Fatalf("volume inspect disclosed a reservation: %d %s (%v)", publicVolume.Code, publicVolume.Body, err)
		}
		release()
		assertAdmissionInternalError(t, <-done)
		if count, err := srv.store.CountUserSandboxes(ctx, "owner"); err != nil || count != 0 {
			t.Fatalf("failed boot left %d rows: %v", count, err)
		}
		vol, err := srv.store.GetPersistentVolume(ctx, "owner", "data")
		if err != nil || len(vol.Attachments) != 0 {
			t.Fatalf("failed boot left an attachment: %+v, %v", vol, err)
		}
		retry := admissionRequest(srv, ctx, http.MethodPost, "/sandboxes", body)
		if retry.Code != 201 {
			t.Fatalf("released name or volume could not be reused: %d %s", retry.Code, retry.Body)
		}
		sb, err := srv.store.GetActiveSandboxByName(ctx, "owner", "retriable")
		if err != nil || sb.Node != "self" {
			t.Fatalf("new sandbox not owned by self: %+v, %v", sb, err)
		}
	})
}

func TestSandboxAdmissionCapacityDoesNotBlockStart(t *testing.T) {
	ctx := t.Context()
	eng := newMockEngine()
	srv, _ := setupAdmission(t, eng, 8, WithNodeName("self"), WithAdmission(pkg.AdmissionConfig{VCPUs: 1, MemoryMB: 1024}))
	first := admissionRequest(srv, ctx, http.MethodPost, "/sandboxes", `{"name":"running"}`)
	if first.Code != 201 {
		t.Fatalf("create that fits: %d %s", first.Code, first.Body)
	}
	refused := admissionRequest(srv, ctx, http.MethodPost, "/sandboxes", `{"name":"over"}`)
	if refused.Code != 503 || refused.Header().Get("Retry-After") != "1" ||
		refused.Body.String() != "{\"code\":\"capacity_unavailable\",\"error\":\"node capacity unavailable\"}\n" {
		t.Fatalf("capacity response: %d %s headers %v", refused.Code, refused.Body, refused.Header())
	}
	if n := eng.nextID.Load(); n != 1 {
		t.Fatalf("capacity was checked after boot: %d VMs", n)
	}
	vm, err := eng.Create(ctx, engine.SandboxSpec{Name: "existing"})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Stop(ctx, vm.EngineID); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateSandbox(ctx, store.Sandbox{
		ID: "existing", Name: vm.Name, EngineID: vm.EngineID, Status: "stopped", CreatedBy: "owner", Node: "self",
		CPUs: 1, MemoryMB: 1024,
	}); err != nil {
		t.Fatal(err)
	}
	wake := admissionRequest(srv, ctx, http.MethodPost, "/sandboxes/existing/start", "")
	if wake.Code != 200 {
		t.Fatalf("capacity refused an existing sandbox's start: %d %s", wake.Code, wake.Body)
	}
}

func TestSnapshotResumeDuplicateKeepsOldResponse(t *testing.T) {
	ctx := t.Context()
	eng := newPortingEngine()
	srv, _ := setupAdmission(t, eng, 3)
	if err := srv.store.CreateSnapshot(ctx, store.SnapshotRecord{
		ID: "snap", Name: "base", UserID: "owner", MemPath: "/snapshots/base/mem.snap",
		ManifestJSON: `{"type":"memory","vcpus":1,"mem_mib":1024}`,
	}); err != nil {
		t.Fatal(err)
	}
	resume := func() *httptest.ResponseRecorder {
		return admissionRequest(srv, ctx, http.MethodPost, "/snapshots/base/resume", `{"name":"restore"}`)
	}
	if first := resume(); first.Code != 201 {
		t.Fatalf("first resume: %d %s", first.Code, first.Body)
	}
	assertAdmissionInternalError(t, resume())
	if n := eng.nextID.Load(); n != 1 {
		t.Fatalf("a duplicate resume tried to boot: %d VMs", n)
	}
}

func assertAdmissionInternalError(t *testing.T, resp *httptest.ResponseRecorder) {
	t.Helper()
	id := resp.Header().Get("X-Request-ID")
	if resp.Code != 500 || id == "" || resp.Header().Get("X-Bhatti-Existing") != "" ||
		resp.Body.String() != `{"error":"internal error","request_id":"`+id+"\"}\n" {
		t.Fatalf("expected standard internal error, got %d %s headers %v", resp.Code, resp.Body, resp.Header())
	}
}

func TestStartupReleasesOnlyLocalAbandonedBoots(t *testing.T) {
	ctx := t.Context()
	eng := newMockEngine()
	srv, _ := setupAdmission(t, eng, 8, WithNodeName("self"))
	for _, r := range []store.Reservation{
		{ID: "adopted", EngineID: "engine-adopted", Node: "self"},
		{ID: "missing", EngineID: "engine-missing", Node: ""},
		{ID: "foreign", EngineID: "engine-foreign", Node: "other"},
	} {
		r.UserID, r.Name, r.MaxSandboxes = "owner", r.ID, 8
		if err := srv.store.ReserveSandbox(ctx, r); err != nil {
			t.Fatal(err)
		}
		if r.ID != "missing" {
			if _, err := eng.Create(engine.WithReservedEngineID(ctx, r.EngineID), engine.SandboxSpec{Name: r.Name}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := srv.store.CreatePersistentVolume(ctx, store.PersistentVolume{
		ID: "volume", UserID: "owner", Name: "data", Status: "ready", Node: "self",
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.AttachPersistentVolume(ctx, "owner", "data", "adopted", "/data", false); err != nil {
		t.Fatal(err)
	}
	if err := srv.RecoverSandboxReservations(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, err := srv.store.ListNodeCreatingSandboxes(ctx, "self"); err != nil || len(pending) != 0 {
		t.Fatalf("startup left local boot reservations: %+v, %v", pending, err)
	}
	if pending, err := srv.store.ListNodeCreatingSandboxes(ctx, "other"); err != nil || len(pending) != 1 || pending[0].ID != "foreign" {
		t.Fatalf("startup reaped a foreign reservation: %+v, %v", pending, err)
	}
	vms, err := eng.List(ctx)
	if err != nil || len(vms) != 1 || vms[0].EngineID != "engine-foreign" {
		t.Fatalf("startup did not destroy only the adopted uncommitted VM: %+v, %v", vms, err)
	}
	if v, err := srv.store.GetPersistentVolume(ctx, "owner", "data"); err != nil || len(v.Attachments) != 0 {
		t.Fatalf("startup left abandoned attachments: %+v, %v", v, err)
	}
}

func TestLocalWorkersIgnoreForeignSandbox(t *testing.T) {
	ctx := t.Context()
	eng := newMockEngine()
	srv, _ := setupAdmission(t, eng, 8, WithNodeName("self"))
	ids := make(map[string]string)
	for _, node := range []string{"self", "other"} {
		info, err := eng.Create(ctx, engine.SandboxSpec{Name: node})
		if err != nil {
			t.Fatal(err)
		}
		ids[node] = info.EngineID
		if err := srv.store.CreateSandbox(ctx, store.Sandbox{
			ID: node, Name: node, Node: node, CreatedBy: "owner", EngineID: info.EngineID, Status: "running",
		}); err != nil {
			t.Fatal(err)
		}
		eng.thermal[info.EngineID] = "warm"
		srv.lastActivity.Store(info.EngineID, time.Now().Add(-time.Hour))
	}
	requireStatus := func(name, status string) {
		t.Helper()
		row, err := srv.store.GetSandbox(ctx, "owner", name)
		if err != nil || row.Status != status {
			t.Fatalf("%s status = %+v (%v), want %s", name, row, err, status)
		}
	}
	srv.runThermalCycle(eng, ThermalConfig{ColdTimeout: time.Minute})
	requireStatus("self", "stopped")
	requireStatus("other", "running")
	if got := eng.ThermalState(ids["other"]); got != "warm" {
		t.Fatalf("thermal acted on a foreign VM: %s", got)
	}

	// Make the records disagree with both VMs so an accidental foreign
	// status reconciliation or lifecycle write is visible.
	if err := eng.Stop(ctx, ids["other"]); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.UpdateSandboxStatus(ctx, "self", "running"); err != nil {
		t.Fatal(err)
	}
	srv.RecoverSandboxes(ctx)
	requireStatus("self", "stopped")
	requireStatus("other", "running")
	srv.handleLifecycle(engine.LifecycleEvent{Kind: engine.VMExited, EngineID: ids["other"], SandboxID: "other"})
	requireStatus("other", "running")

	var counters [9]int64
	metrics := srv.collectSnapshot(&counters[0], &counters[1], &counters[2], &counters[3],
		&counters[4], &counters[5], &counters[6], &counters[7], &counters[8])
	if metrics.SandboxesTotal != 1 || metrics.SandboxesCold != 1 {
		t.Fatalf("node metrics included a foreign VM: %+v", metrics)
	}
	rec := admissionRequest(srv, ctx, http.MethodGet, "/sandboxes", "")
	var sandboxes []store.Sandbox
	if err := json.Unmarshal(rec.Body.Bytes(), &sandboxes); err != nil || rec.Code != 200 || len(sandboxes) != 2 {
		t.Fatalf("user list was scoped to self: %d %s (%v)", rec.Code, rec.Body, err)
	}
}

func TestSameNameWaiterCanBootAfterWinnerFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := &admissionEngine{mockEngine: newMockEngine(), started: make(chan struct{}), release: make(chan struct{}), firstErr: errors.New("boot failed")}
		srv, _ := setupAdmission(t, eng, 1)
		post := func(done chan<- *httptest.ResponseRecorder) {
			done <- admissionRequest(srv, t.Context(), http.MethodPost, "/sandboxes", `{"name":"retriable"}`)
		}
		first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go post(first)
		<-eng.started
		go post(second)
		synctest.Wait()
		close(eng.release)
		assertAdmissionInternalError(t, <-first)
		if resp := <-second; resp.Code != 201 || resp.Header().Get("X-Bhatti-Existing") != "" {
			t.Fatalf("waiter could not boot after release: %d %s headers %v", resp.Code, resp.Body, resp.Header())
		}
	})
}
