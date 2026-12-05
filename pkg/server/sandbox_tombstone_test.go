package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type tombstoneTestMember struct {
	name, dir, addr string
	wire            transport.Config
	mux             transport.Mux
	node            *cluster.Node
	store           *store.Store
}

func newTombstoneTestMember(t *testing.T, ca *transport.CA, name string) *tombstoneTestMember {
	t.Helper()
	root, _, err := ca.PEM()
	tombstoneTestOK(t, err)
	key, csr, err := transport.NewNodeKey(name)
	tombstoneTestOK(t, err)
	cert, err := ca.Sign(csr, name, "member", time.Hour)
	tombstoneTestOK(t, err)
	dir := t.TempDir()
	st, err := store.New(t.Context(), filepath.Join(dir, "state.db"))
	tombstoneTestOK(t, err)
	t.Cleanup(func() { tombstoneTestOK(t, st.Close()) })
	st.SetProposer(name)
	wire := transport.Config{
		Listen: "127.0.0.1:0", CAPEM: root, CertPEM: cert, KeyPEM: key,
		IsMember: func(name string) bool { return name == "ingress" || name == "owner" },
	}
	return &tombstoneTestMember{name: name, dir: dir, wire: wire, store: st}
}

func (m *tombstoneTestMember) boot(t *testing.T, bootstrap bool) {
	t.Helper()
	mux, err := transport.Listen(m.wire)
	tombstoneTestOK(t, err)
	t.Cleanup(func() { tombstoneTestOK(t, mux.Close()) })
	m.addr = mux.Listener(transport.ALPNRaft).Addr().String()
	m.wire.Listen = m.addr // keep the same Raft address when the owner restarts
	n, err := cluster.Start(cluster.NodeConfig{
		Name: m.name, DataDir: m.dir, Advertise: m.addr, Mux: mux, SM: m.store, Bootstrap: bootstrap,
	})
	tombstoneTestOK(t, err)
	t.Cleanup(func() { tombstoneTestOK(t, n.Shutdown()) })
	m.store.SetReplicator(n)
	m.mux, m.node = mux, n
}

func tombstoneTestOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDestroyOnUnreachableOwnerReleasesQuotaAndReapsAfterCatchup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	ca, err := transport.NewCA("tombstone-test")
	tombstoneTestOK(t, err)
	ingress := newTombstoneTestMember(t, ca, "ingress")
	owner := newTombstoneTestMember(t, ca, "owner")
	ingress.boot(t, true)
	owner.boot(t, false)
	const uid = "usr_test"
	tombstoneTestOK(t, ingress.store.CreateUser(ctx, store.User{
		ID: uid, Name: "tester", APIKeyHash: sha256Hex(testAPIKey), MaxSandboxes: 2, CreatedAt: time.Now(),
	}))
	for _, m := range []*tombstoneTestMember{ingress, owner} {
		tombstoneTestOK(t, ingress.store.UpsertMember(ctx, store.Member{Name: m.name, Address: m.addr, Role: "member"}))
	}
	// The owner is a nonvoter; the ingress can still commit without it.
	tombstoneTestOK(t, ingress.node.AddMember(ctx, owner.name, owner.addr, false))
	tombstoneTestOK(t, owner.node.Barrier(ctx))
	ownerEngine := newMockEngine()
	var dead []store.Sandbox
	for _, name := range []string{"down-worker", "dial-failure-worker"} {
		info, err := ownerEngine.Create(ctx, engine.SandboxSpec{Name: name})
		tombstoneTestOK(t, err)
		sb := store.Sandbox{
			ID: name, Name: name, Node: owner.name, EngineID: info.EngineID, Status: "running",
			CreatedBy: uid, KeepHot: true, CPUs: 2, MemoryMB: 512, CreatedAt: time.Now(),
		}
		tombstoneTestOK(t, owner.store.CreateSandbox(ctx, sb))
		dead = append(dead, sb)
	}
	path := filepath.Join(owner.dir, "attached.ext4")
	tombstoneTestOK(t, os.WriteFile(path, []byte("owner's disk"), 0o600))
	tombstoneTestOK(t, owner.store.CreatePersistentVolume(ctx, store.PersistentVolume{
		ID: "vol", Name: "vol", Node: owner.name, UserID: uid, Status: "ready", FilePath: path, CreatedAt: time.Now(),
	}))
	tombstoneTestOK(t, owner.store.AttachPersistentVolume(ctx, uid, "vol", dead[0].ID, "/data", false))
	tombstoneTestOK(t, owner.store.CreatePublishRule(ctx, store.PublishRule{
		ID: "rule", SandboxID: dead[0].ID, UserID: uid, Alias: "worker", Port: 8080,
	}))
	tombstoneTestOK(t, ingress.node.Barrier(ctx))
	tombstoneTestOK(t, owner.node.Shutdown())
	tombstoneTestOK(t, owner.mux.Close())
	tombstoneTestOK(t, ingress.store.SetMemberDown(ctx, owner.name, true))

	forwarder := NewForwarder(ingress.name, func(ctx context.Context, node string) (net.Conn, error) {
		addr, _, err := ingress.store.MemberEndpoint(ctx, node)
		if err != nil {
			return nil, err
		}
		return ingress.mux.Dial(ctx, addr, transport.ALPNHTTP)
	})
	t.Cleanup(forwarder.CloseIdleConnections)
	srv := New(newMockEngine(), ingress.store, ingress.dir, WithNodeName(ingress.name), WithForwarder(forwarder))
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	lookup := "/sandboxes/" + dead[0].ID
	resp := doReq(t, ts, http.MethodGet, lookup, nil)
	var sb store.Sandbox
	decodeJSON(t, resp, &sb)
	if resp.StatusCode != http.StatusOK || sb.Status != "unknown" {
		t.Fatalf("down owner's sandbox: HTTP %d, state %q", resp.StatusCode, sb.Status)
	}
	resp = doReq(t, ts, http.MethodGet, "/sandboxes", nil)
	var list []store.Sandbox
	decodeJSON(t, resp, &list)
	if resp.StatusCode != http.StatusOK || len(list) != 2 || list[0].Status != "unknown" || list[1].Status != "unknown" {
		t.Fatalf("list while owner down: HTTP %d, %+v", resp.StatusCode, list)
	}
	stored, err := ingress.store.GetSandbox(ctx, uid, dead[0].ID)
	tombstoneTestOK(t, err)
	if stored.Status != "running" {
		t.Fatalf("down display persisted a VM status: %s", stored.Status)
	}
	resp = doReq(t, ts, http.MethodPost, lookup+"/exec", map[string]any{"cmd": []string{"true"}})
	var refused map[string]string
	decodeJSON(t, resp, &refused)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || refused["code"] != "node_unavailable" {
		t.Fatalf("exec on down member: HTTP %d, %v", resp.StatusCode, refused)
	}

	for i, sb := range dead {
		if i == 1 {
			// No down hint for the second delete: only the failed member dial
			// establishes that the owner couldn't have run it.
			tombstoneTestOK(t, ingress.store.SetMemberDown(ctx, owner.name, false))
		}
		resp := doReq(t, ts, http.MethodDelete, "/sandboxes/"+sb.ID, nil)
		var destroyed map[string]string
		decodeJSON(t, resp, &destroyed)
		if resp.StatusCode != http.StatusOK || destroyed["status"] != "destroyed" {
			t.Fatalf("destroy %s: HTTP %d, %v", sb.ID, resp.StatusCode, destroyed)
		}
		if _, err := ownerEngine.Status(ctx, sb.EngineID); err != nil {
			t.Fatalf("ingress touched the owner VM: %v", err)
		}
	}
	resp = doReq(t, ts, http.MethodGet, lookup, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET tombstone: HTTP %d, want 404", resp.StatusCode)
	}
	resp = doReq(t, ts, http.MethodGet, "/sandboxes", nil)
	decodeJSON(t, resp, &list)
	if len(list) != 0 {
		t.Fatalf("tombstones appeared in list: %+v", list)
	}
	if _, err := ingress.store.GetPublishRuleByAlias(ctx, "worker"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("tombstone still has a publish rule: %v", err)
	}
	v, err := ingress.store.GetPersistentVolume(ctx, uid, "vol")
	tombstoneTestOK(t, err)
	if len(v.Attachments) != 0 {
		t.Fatalf("tombstone held volume attachments: %+v", v.Attachments)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the owner's volume file was touched: %v", err)
	}
	load, err := ingress.store.NodeLoad(ctx)
	tombstoneTestOK(t, err)
	if load[owner.name] != (store.NodeLoad{}) {
		t.Fatalf("tombstones still counted for placement: %+v", load)
	}
	tombstoneTestOK(t, ingress.store.ReserveSandbox(ctx, store.Reservation{
		ID: "retry", UserID: uid, Name: dead[0].Name, Node: ingress.name, MaxSandboxes: 1,
	}))

	owner.boot(t, false)
	tombstoneTestOK(t, owner.node.Barrier(ctx))
	// A delayed keep-hot exit must not resurrect a tombstoned row.
	tombstoneTestOK(t, owner.store.StopSandboxUnexpected(ctx, dead[0].ID))
	rows, err := owner.store.ListNodeSandboxTombstones(ctx, owner.name)
	tombstoneTestOK(t, err)
	if len(rows) != 2 {
		t.Fatalf("owner sees %d pending destroys after catch-up, want 2", len(rows))
	}
	ownerAPI := New(ownerEngine, owner.store, owner.dir, WithNodeName(owner.name), WithClusterBarrier(owner.node.Barrier))
	t.Cleanup(ownerAPI.Close)
	recovered := make(chan struct{})
	ownerAPI.StartClusterRecovery(func(ctx context.Context) error {
		ownerAPI.RecoverSandboxes(ctx)
		close(recovered)
		return nil
	})
	select {
	case <-recovered:
	case <-ctx.Done():
		t.Fatal("owner did not run recovery after catching up")
	}
	for _, sb := range dead {
		if _, err := ownerEngine.Status(ctx, sb.EngineID); err == nil {
			t.Fatalf("owner VM %s survived tombstone recovery", sb.EngineID)
		}
	}
	rows, err = ingress.store.ListNodeSandboxTombstones(ctx, owner.name)
	tombstoneTestOK(t, err)
	if len(rows) != 0 {
		t.Fatalf("owner did not commit completion: %+v", rows)
	}
}

func TestClusterHealthDoesNotChangeLiveness(t *testing.T) {
	var ready atomic.Bool
	dir := t.TempDir()
	st, err := store.New(t.Context(), filepath.Join(dir, "state.db"))
	tombstoneTestOK(t, err)
	defer st.Close()
	srv := New(newMockEngine(), st, dir, WithClusterHealth(ready.Load))
	defer srv.Close()
	request := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	for _, isReady := range []bool{false, true, false} {
		ready.Store(isReady)
		want := http.StatusServiceUnavailable
		if isReady {
			want = http.StatusOK
		}
		if got := request("/health"); got.Code != want {
			t.Fatalf("ready=%t: /health = %d, want %d", isReady, got.Code, want)
		}
		live := request("/live")
		body, err := io.ReadAll(live.Body)
		tombstoneTestOK(t, err)
		if live.Code != http.StatusOK || string(body) != "{\"status\":\"ok\"}\n" {
			t.Fatalf("ready=%t: /live = %d %s", isReady, live.Code, body)
		}
	}
}
