package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/agent/proto"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type publicProxyTestServer struct {
	*httptest.Server
	requests sync.WaitGroup
}

// setupPublicProxy creates a server with a properly wired PublicProxyHandler
// (path-based mode), matching production wiring in main.go.
// Returns the server, engine, and a test HTTP server that routes through
// the public proxy (unauthenticated, like the real listener).
func setupPublicProxy(t *testing.T) (*Server, *mockEngine, *publicProxyTestServer) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.New(t.Context(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	keyHash := sha256Hex(testAPIKey)
	st.CreateUser(t.Context(), store.User{
		ID: "usr_test", Name: "test-user", APIKeyHash: keyHash,
		MaxSandboxes: 50, MaxCPUsPerSandbox: 4, MaxMemoryMBPerSandbox: 4096,
		SubnetIndex: 1, CreatedAt: time.Now(),
	})

	eng := newMockEngine()
	srv := New(eng, st, dir)

	// Wire exactly like main.go: both callbacks delegate to Server
	pub := NewPublicProxyHandler(eng, st, srv.ResumeSem(),
		func(engineID string) { srv.TouchActivity(engineID) },
		func(ctx context.Context, engineID string) error { return srv.EnsureHot(ctx, engineID) },
	)
	srv.SetPublicProxy(pub)

	ts := &publicProxyTestServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.requests.Add(1)
		defer ts.requests.Done()
		pub.ServeHTTPPathBased(w, r)
	}))
	t.Cleanup(func() { ts.Close(); srv.Close(); st.Close() })
	return srv, eng, ts
}

// publishSandbox creates a running sandbox with a published port.
// Returns the store sandbox and engine ID.
func publishSandbox(t *testing.T, srv *Server, eng *mockEngine, name, alias string, port int) (store.Sandbox, string) {
	t.Helper()
	info, err := eng.Create(t.Context(), engine.SandboxSpec{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	sb := store.Sandbox{
		ID: info.ID, Name: name, EngineID: info.EngineID,
		Status: "running", IP: info.IP, CreatedBy: "usr_test",
		CreatedAt: time.Now(),
	}
	if err := srv.store.CreateSandbox(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.thermal[info.EngineID] = "hot"
	eng.mu.Unlock()

	rule := store.PublishRule{
		ID: "pub_" + genID(), SandboxID: sb.ID, UserID: "usr_test",
		Port: port, Alias: alias,
	}
	if err := srv.store.CreatePublishRule(t.Context(), rule); err != nil {
		t.Fatal(err)
	}
	return sb, info.EngineID
}

// Receiving a response (or timing out) doesn't establish that the proxy
// handler finished. In particular, a thermal test mustn't backdate activity
// while a cold wake can still record it.
func hitPublicProxy(t *testing.T, ts *publicProxyTestServer, alias string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/"+alias+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", alias, err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("reading response for %s: %v", alias, err)
	}
	ts.requests.Wait()
}

// ==========================================================================
// Tests
// ==========================================================================

// TestPublicProxyColdWakeUpdatesStore: a cold sandbox woken via public
// proxy must have its store status updated to "running". Without this,
// the thermal manager never sees it (it only processes status=="running")
// and the VM leaks resources forever.
func TestPublicProxyColdWakeUpdatesStore(t *testing.T) {
	srv, eng, ts := setupPublicProxy(t)
	sb, eid := publishSandbox(t, srv, eng, "cold-wake-store", "cold-wake", 8080)

	// Simulate cold sandbox: engine says "cold", store says "stopped"
	eng.mu.Lock()
	eng.thermal[eid] = "cold"
	eng.mu.Unlock()
	srv.store.StopSandbox(t.Context(), sb.ID)

	// Precondition
	got, _ := srv.store.GetSandboxByID(t.Context(), sb.ID)
	if got.Status != "stopped" {
		t.Fatalf("precondition: expected stopped, got %q", got.Status)
	}

	hitPublicProxy(t, ts, "cold-wake")

	// Store must be "running" now
	got, _ = srv.store.GetSandboxByID(t.Context(), sb.ID)
	if got.Status != "running" {
		t.Fatalf("expected store status=running after cold wake via public proxy, got %q", got.Status)
	}
}

// TestPublicProxyHTTPTouchesActivity: every HTTP request through the
// public proxy must update lastActivity so the thermal manager knows
// the sandbox has traffic. Without this, the thermal manager sees stale
// timestamps and cools the sandbox despite active public traffic.
func TestPublicProxyHTTPTouchesActivity(t *testing.T) {
	srv, eng, ts := setupPublicProxy(t)
	_, eid := publishSandbox(t, srv, eng, "activity-http", "act-http", 8080)

	// Clear any existing activity
	srv.lastActivity.Delete(eid)

	started := time.Now()
	hitPublicProxy(t, ts, "act-http")

	val, ok := srv.lastActivity.Load(eid)
	if !ok {
		t.Fatal("lastActivity not set after public proxy HTTP request")
	}
	if touched := val.(time.Time); touched.Before(started) {
		t.Fatalf("lastActivity %s predates request at %s", touched, started)
	}
}

// TestPublicProxyThermalCycleRespectsHTTPTraffic: a sandbox receiving
// continuous HTTP traffic through the public proxy must NOT be cooled
// by the thermal manager, even when the guest agent reports idle.
func TestPublicProxyThermalCycleRespectsHTTPTraffic(t *testing.T) {
	srv, eng, ts := setupPublicProxy(t)
	_, eid := publishSandbox(t, srv, eng, "thermal-http", "therm-http", 8080)

	cfg := ThermalConfig{WarmTimeout: time.Minute, ColdTimeout: time.Hour}

	// Agent reports idle — without activity tracking, thermal manager
	// would pause this sandbox.
	eng.mu.Lock()
	eng.ActivityResult = &proto.ActivityInfo{
		LastActivityUnix: time.Now().Add(-time.Hour).Unix(),
		AttachedSessions: 0,
	}
	eng.mu.Unlock()

	te := srv.engine.(ThermalEngine)

	for i := range 5 {
		srv.lastActivity.Store(eid, time.Now().Add(-time.Hour))
		hitPublicProxy(t, ts, "therm-http")
		srv.runThermalCycle(te, cfg)
		if state := eng.ThermalState(eid); state != "hot" {
			t.Fatalf("cycle %d: expected hot (public proxy traffic active), got %q", i, state)
		}
	}
}

// TestPublicProxyColdWakeThermalManaged: after a cold wake via public
// proxy, the sandbox must be visible to the thermal manager. If the
// store isn't updated to "running", the thermal manager skips it and
// the VM stays hot forever, leaking resources.
func TestPublicProxyColdWakeThermalManaged(t *testing.T) {
	srv, eng, ts := setupPublicProxy(t)
	sb, eid := publishSandbox(t, srv, eng, "cold-thermal", "cold-therm", 8080)

	cfg := ThermalConfig{WarmTimeout: 30 * time.Second, ColdTimeout: time.Hour}

	// Cold sandbox
	eng.mu.Lock()
	eng.thermal[eid] = "cold"
	eng.mu.Unlock()
	srv.store.StopSandbox(t.Context(), sb.ID)

	// Wake via public proxy
	hitPublicProxy(t, ts, "cold-therm")

	// Set activity to long ago + agent reports idle
	srv.lastActivity.Store(eid, time.Now().Add(-time.Minute))
	eng.mu.Lock()
	eng.ActivityResult = &proto.ActivityInfo{
		LastActivityUnix: time.Now().Add(-time.Minute).Unix(),
		AttachedSessions: 0,
	}
	eng.mu.Unlock()

	// Run thermal cycle
	te := srv.engine.(ThermalEngine)
	srv.runThermalCycle(te, cfg)

	// Thermal manager should have transitioned it to warm.
	// If store still says "stopped", thermal manager skips it → stays hot.
	eng.mu.Lock()
	state := eng.thermal[eid]
	eng.mu.Unlock()
	if state != "warm" {
		t.Fatalf("expected warm (thermal manager should see sandbox after cold wake), got %q", state)
	}
}

// TestPublicProxySnapshotFailureResetOnTraffic: public proxy traffic
// should reset the snapshot failure counter via touchActivity, same as
// authenticated API traffic does.
func TestPublicProxySnapshotFailureResetOnTraffic(t *testing.T) {
	srv, eng, ts := setupPublicProxy(t)
	_, eid := publishSandbox(t, srv, eng, "snap-reset", "snap-rst", 8080)

	// Simulate 2 consecutive snapshot failures
	srv.incrementSnapshotFailures(eid)
	srv.incrementSnapshotFailures(eid)

	hitPublicProxy(t, ts, "snap-rst")

	if _, ok := srv.snapshotFailures.Load(eid); ok {
		t.Fatal("snapshot failure counter should be cleared after public proxy traffic")
	}
}

// TestPublicProxyColdWakeWithoutInitFailsFast: a sandbox with no --init comes
// back from an idle power-off with nothing listening, and nothing ever will.
// The proxy must answer 502 at once instead of waiting out the window it
// gives an --init app to start.
func TestPublicProxyColdWakeWithoutInitFailsFast(t *testing.T) {
	srv, eng, ts := setupPublicProxy(t)
	sb, eid := publishSandbox(t, srv, eng, "no-init", "no-init", 8080)
	eng.mu.Lock()
	eng.thermal[eid] = "cold"
	eng.TunnelRefusals = 1 << 20
	eng.mu.Unlock()
	srv.store.StopSandbox(t.Context(), sb.ID)

	start := time.Now()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	resp, err := client.Get(ts.URL + "/no-init/")
	if err != nil {
		t.Fatalf("request: %v (after %s)", err, time.Since(start))
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", resp.StatusCode)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("502 took %s: waited for an app no --init will start", d)
	}
}
