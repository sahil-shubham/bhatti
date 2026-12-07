package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type placementTestEngine struct {
	*mockEngine
	resumeDir string // under mockEngine.mu
	attempts  atomic.Int32
}

func (e *placementTestEngine) Create(ctx context.Context, spec engine.SandboxSpec) (engine.SandboxInfo, error) {
	e.attempts.Add(1)
	return e.mockEngine.Create(ctx, spec)
}

func (e *placementTestEngine) Fork(ctx context.Context, source, name string) (engine.SandboxInfo, error) {
	if _, err := e.Status(ctx, source); err != nil {
		return engine.SandboxInfo{}, err
	}
	return e.Create(ctx, engine.SandboxSpec{Name: name})
}

func (e *placementTestEngine) ResumeFromManifestJSON(ctx context.Context, dir string, _ []byte, name, _ string) (engine.SandboxInfo, error) {
	e.mu.Lock()
	e.resumeDir = dir
	e.mu.Unlock()
	return e.Create(ctx, engine.SandboxSpec{Name: name})
}

type placementTestMember struct {
	name, dir, addr string
	mux             transport.Mux
	store           *store.Store
	node            *cluster.Node
	srv             *Server
	eng             *placementTestEngine
}

func placementMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newPlacementPair(t *testing.T, failDial bool, beforeRemote func(*placementTestMember, *http.Request) error) (context.Context, *placementTestMember, *placementTestMember) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	ca, err := transport.NewCA("placement-test")
	placementMust(t, err)
	caPEM, _, err := ca.PEM()
	placementMust(t, err)
	newMember := func(name string) *placementTestMember {
		dir := t.TempDir()
		st, err := store.New(ctx, filepath.Join(dir, "state.db"))
		placementMust(t, err)
		t.Cleanup(func() { _ = st.Close() })
		key, csr, err := transport.NewNodeKey(name)
		placementMust(t, err)
		cert, err := ca.Sign(csr, name, "member", time.Hour)
		placementMust(t, err)
		mux, err := transport.Listen(transport.Config{
			Listen: "127.0.0.1:0", CAPEM: caPEM, CertPEM: cert, KeyPEM: key,
			IsMember: func(name string) bool { return name == "alpha" || name == "bravo" },
		})
		placementMust(t, err)
		t.Cleanup(func() { _ = mux.Close() })
		return &placementTestMember{name: name, dir: dir, addr: mux.Listener(transport.ALPNRaft).Addr().String(), mux: mux, store: st}
	}
	a, b := newMember("alpha"), newMember("bravo")
	for i, m := range []*placementTestMember{a, b} {
		placementMust(t, a.store.EnrollMember(ctx, store.Member{Name: m.name, Role: "member", Address: m.addr,
			Version: "v2.8.5", JoinedAt: time.Date(2026, 1, 1, i, 0, 0, 0, time.UTC)}))
		placementMust(t, a.store.SetMemberCapacity(ctx, m.name, 12, 16384, 12, 8192+1024*i))
	}
	placementMust(t, a.store.CreateUser(ctx, store.User{
		ID: "owner", Name: "owner", APIKeyHash: sha256Hex(testAPIKey),
		MaxSandboxes: 24, MaxCPUsPerSandbox: 8, MaxMemoryMBPerSandbox: 4096,
	}))
	for _, m := range []*placementTestMember{a, b} {
		n, err := cluster.Start(cluster.NodeConfig{Name: m.name, DataDir: m.dir, Advertise: m.addr,
			Role: "member", Mux: m.mux, SM: m.store, Bootstrap: m == a})
		placementMust(t, err)
		m.node = n
		t.Cleanup(func() { _ = n.Shutdown() })
		m.store.SetProposer(m.name)
		m.store.SetReplicator(n)
	}
	placementMust(t, a.node.AddMember(ctx, b.name, b.addr, false))
	placementMust(t, b.node.Barrier(ctx))
	addresses := map[string]string{a.name: a.addr, b.name: b.addr}
	for _, m := range []*placementTestMember{a, b} {
		f := NewForwarder(m.name, func(ctx context.Context, node string) (net.Conn, error) {
			if failDial {
				return nil, errors.New("unreachable member")
			}
			return m.mux.Dial(ctx, addresses[node], transport.ALPNHTTP)
		})
		t.Cleanup(f.CloseIdleConnections)
		m.eng = &placementTestEngine{mockEngine: newMockEngine()}
		m.srv = New(m.eng, m.store, m.dir, WithNodeName(m.name), WithForwarder(f), WithClusterBarrier(m.node.Barrier))
		m.srv.clusterReady.Store(true) // both replicas passed the barrier; no local files to recover
		t.Cleanup(m.srv.Close)
		member := m.srv.MemberHandler()
		httpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if beforeRemote != nil {
				if err := beforeRemote(m, r); err != nil {
					errResp(w, 500, err.Error())
					return
				}
			}
			member.ServeHTTP(w, r)
		})}
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := httpSrv.Serve(m.mux.Listener(transport.ALPNHTTP)); !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("serve member: %v", err)
			}
		}()
		t.Cleanup(func() {
			_ = httpSrv.Close()
			<-done
		})
	}
	return ctx, a, b
}

func assertPlacementOwner(t *testing.T, ctx context.Context, m *placementTestMember, name, owner string) {
	t.Helper()
	sb, err := m.store.GetActiveSandboxByName(ctx, "owner", name)
	if err != nil || sb.Node != owner {
		t.Fatalf("sandbox %s owner = %+v, %v; want %s", name, sb, err, owner)
	}
}

// A burst of creates through one ingress must spread like the same creates one at a time, not all land on whichever
// member looked least loaded before any of them committed.
func TestClusterPlacementBurstSpreadsAcrossMembers(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, nil)
	const burst = 6
	var wg sync.WaitGroup
	codes := make([]int, burst)
	for i := range burst {
		wg.Go(func() {
			resp := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"burst-`+string(rune('a'+i))+`","cpus":2,"memory_mb":1024}`)
			codes[i] = resp.Code
		})
	}
	wg.Wait()
	counts := map[string]int{}
	for i := range burst {
		if codes[i] != http.StatusCreated {
			t.Fatalf("create %d: %d", i, codes[i])
		}
		sb, err := a.store.GetActiveSandboxByName(ctx, "owner", "burst-"+string(rune('a'+i)))
		placementMust(t, err)
		counts[sb.Node]++
	}
	// Equal threads and budgets: an even split, give or take one.
	if d := counts[a.name] - counts[b.name]; d < -1 || d > 1 {
		t.Fatalf("burst of %d placed %v, want an even split", burst, counts)
	}
}

type placementTestReplicator func(context.Context, []byte) ([]byte, error)

func (f placementTestReplicator) Propose(ctx context.Context, data []byte) ([]byte, error) {
	return f(ctx, data)
}

func setWeightedPlacementCapacity(t *testing.T, ctx context.Context, a, b *placementTestMember) {
	t.Helper()
	placementMust(t, a.store.SetMemberCapacity(ctx, a.name, 24, 32<<10, 48, 32<<10))
	placementMust(t, a.store.SetMemberCapacity(ctx, b.name, 12, 32<<10, 24, 32<<10))
	placementMust(t, b.node.Barrier(ctx))
}

func advertisePlacementVersions(t *testing.T, ctx context.Context, a, b *placementTestMember, peerVersion int) {
	t.Helper()
	members, err := a.store.ListMembers(ctx)
	placementMust(t, err)
	for _, m := range members {
		m.CommandVersions = a.store.MaxCommandVersions()
		if m.Name == b.name {
			m.CommandVersions["sandbox.reserve"] = peerVersion
		}
		placementMust(t, a.store.UpsertMember(ctx, m))
	}
	placementMust(t, b.node.Barrier(ctx))
	for _, m := range []*placementTestMember{a, b} {
		m.store.SetCommandGate(func(typ string, version int) error {
			members, err := m.store.ListMembers(ctx)
			if err != nil {
				return err
			}
			for _, peer := range members {
				if peer.CommandVersions[typ] < version {
					return fmt.Errorf("%s does not support %s v%d", peer.Name, typ, version)
				}
			}
			return nil
		})
	}
}

func TestClusterPlacementUsesVersionSupportedByAllMembers(t *testing.T) {
	t.Parallel()
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ctx, a, b := newPlacementPair(t, false, nil)
			advertisePlacementVersions(t, ctx, a, b, version)
			var proposals, proposedVersion atomic.Int32
			for _, m := range []*placementTestMember{a, b} {
				m.store.SetReplicator(placementTestReplicator(func(ctx context.Context, data []byte) ([]byte, error) {
					var cmd store.Command
					if err := json.Unmarshal(data, &cmd); err != nil {
						return nil, err
					}
					if cmd.Type == "sandbox.reserve" {
						proposedVersion.Store(int32(cmd.Version))
						proposals.Add(1)
					}
					return m.node.Propose(ctx, data)
				}))
			}
			resp := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"upgrade"}`)
			if resp.Code != http.StatusCreated {
				t.Fatalf("create with advertised v%d support: %d %s", version, resp.Code, resp.Body)
			}
			if n := proposals.Load(); n != 1 {
				t.Fatalf("create sent %d reservation proposals; want one", n)
			}
			if got := int(proposedVersion.Load()); got != version {
				t.Fatalf("proposed v%d; want v%d", got, version)
			}
		})
	}
}

func TestClusterPlacementBalancesAcrossIngresses(t *testing.T) {
	t.Parallel()
	for _, burst := range []int{6, 9} {
		t.Run(fmt.Sprint(burst), func(t *testing.T) {
			ctx, a, b := newPlacementPair(t, false, nil)
			setWeightedPlacementCapacity(t, ctx, a, b)
			counts := runWeightedPlacementBurst(t, ctx, a, b, burst)
			if counts[a.name] != 2*burst/3 || counts[b.name] != burst/3 {
				t.Fatalf("burst of %d placed %v, want %d/%d", burst, counts, 2*burst/3, burst/3)
			}
		})
	}
}

func TestClusterPlacementFillsCombinedBudgetAcrossIngresses(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, nil)
	setWeightedPlacementCapacity(t, ctx, a, b)
	for _, m := range []*placementTestMember{a, b} {
		m.srv.limiter = generousLimits()
	}
	if counts := runWeightedPlacementBurst(t, ctx, a, b, 18); counts[a.name] != 12 || counts[b.name] != 6 {
		t.Fatalf("burst did not fill both budgets: %v", counts)
	}
	resp := admissionRequest(b.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"over-budget","cpus":4,"memory_mb":1024}`)
	if resp.Code != http.StatusServiceUnavailable || !strings.Contains(resp.Body.String(), `"code":"capacity_unavailable"`) {
		t.Fatalf("after filling both budgets: %d %s", resp.Code, resp.Body)
	}
}

func runWeightedPlacementBurst(t *testing.T, ctx context.Context, a, b *placementTestMember, burst int) map[string]int {
	t.Helper()
	members := []*placementTestMember{a, b}
	var wg sync.WaitGroup
	start := make(chan struct{})
	responses := make([]*httptest.ResponseRecorder, burst)
	for i := range burst {
		wg.Go(func() {
			<-start
			body := fmt.Sprintf(`{"name":"burst-%d","cpus":4,"memory_mb":1024}`, i)
			responses[i] = admissionRequest(members[i%2].srv, ctx, http.MethodPost, "/sandboxes", body)
		})
	}
	close(start)
	wg.Wait()
	counts := make(map[string]int)
	for i, resp := range responses {
		if resp.Code != http.StatusCreated {
			t.Fatalf("create %d: %d %s while the cluster still has room for its reservation", i, resp.Code, resp.Body)
		}
		sb, err := a.store.GetActiveSandboxByName(ctx, "owner", fmt.Sprintf("burst-%d", i))
		placementMust(t, err)
		counts[sb.Node]++
	}
	return counts
}

func TestClusterPlacementRetainsCapacityHiddenByInflightTally(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, func(m *placementTestMember, r *http.Request) error {
		// The choice was valid when forwarded, but another boot won its room.
		return m.store.CreateSandbox(r.Context(), store.Sandbox{
			ID: "competing", Name: "competing", Node: m.name, Status: "running", CPUs: 12, MemoryMB: 1024,
		})
	})
	advertisePlacementVersions(t, ctx, a, b, 2)
	a.srv.placing.mu.Lock()
	a.srv.placing.record(a.name, 12, 1024, time.Now())
	a.srv.placing.mu.Unlock()
	resp := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"still-room"}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("in-flight estimate hid room on %s: %d %s", a.name, resp.Code, resp.Body)
	}
	// Bravo's replica may not have applied the commit yet when the ingress answers.
	placementMust(t, b.node.Barrier(ctx))
	assertPlacementOwner(t, ctx, b, "still-room", a.name)
}

func TestClusterPlacementUsesCommitCapacityWhenIngressSeemsFull(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, nil)
	for _, m := range []*placementTestMember{a, b} {
		placementMust(t, a.store.CreateSandbox(ctx, store.Sandbox{
			ID: m.name, Name: m.name, Node: m.name, Status: "running", CPUs: 12, MemoryMB: 1024,
		}))
	}
	a.store.SetReplicator(placementTestReplicator(func(ctx context.Context, data []byte) ([]byte, error) {
		var cmd store.Command
		if err := json.Unmarshal(data, &cmd); err != nil {
			return nil, err
		}
		if cmd.Type == "sandbox.reserve" {
			// Neither member fit at ingress. A stop wins the race with apply.
			if err := a.store.StopSandbox(ctx, a.name); err != nil {
				return nil, err
			}
		}
		return a.node.Propose(ctx, data)
	}))
	resp := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"opened-at-commit"}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("create with capacity freed before apply: %d %s", resp.Code, resp.Body)
	}
	assertPlacementOwner(t, ctx, a, "opened-at-commit", a.name)
}

func TestClusterPlacementReservationHeaderTrust(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, nil)
	r := store.Reservation{ID: "reserved", Name: "pending", UserID: "owner", Node: b.name, EngineID: "boot",
		CPUs: 1, MemoryMB: 1024, MaxSandboxes: 24, Lease: time.Minute}
	placementMust(t, a.store.ReserveSandbox(ctx, r))
	request := func(name string) *http.Request {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/sandboxes", strings.NewReader(fmt.Sprintf(`{"name":%q}`, name)))
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set(headerPlace, b.name)
		req.Header.Set(headerReservation, r.ID)
		return req
	}

	wrong := httptest.NewRecorder()
	placementMust(t, a.srv.forwarder.ForwardTo(wrong, request("other"), b.name))
	if wrong.Code != http.StatusMisdirectedRequest || b.eng.attempts.Load() != 0 {
		t.Fatalf("member reused a reservation for another name: %d %s", wrong.Code, wrong.Body)
	}

	forged := request("public")
	forged.Header.Set(headerForwardedBy, a.name)
	public := httptest.NewRecorder()
	b.srv.ServeHTTP(public, forged)
	if public.Code != http.StatusCreated {
		t.Fatalf("public request did not ignore forged member headers: %d %s", public.Code, public.Body)
	}
	created, err := a.store.GetActiveSandboxByName(ctx, r.UserID, "public")
	if err != nil || created.ID == r.ID {
		t.Fatalf("public request did not get its own sandbox: %+v, %v", created, err)
	}
	if pending, err := a.store.SandboxReservationPending(ctx, r.ID); err != nil || !pending {
		t.Fatalf("original reservation was lost: pending=%t, %v", pending, err)
	}
}

func TestClusterPlacementForwardedGeneratedNameUsesReservation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		features map[string]int
		reserved bool
	}{
		{"v2.8.5 baseline", nil, true},
		{"explicit support", MemberFeatures(), true},
		{"explicitly unsupported", map[string]int{store.FeatureForwardAPI: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reservationIDs := make(chan string, 1)
			ctx, a, b := newPlacementPair(t, false, func(_ *placementTestMember, r *http.Request) error {
				reservationIDs <- r.Header.Get(headerReservation)
				return nil
			})
			members, err := a.store.ListMembers(ctx)
			placementMust(t, err)
			for _, m := range members {
				if m.Name == b.name {
					m.Features = tc.features
					placementMust(t, a.store.UpsertMember(ctx, m))
				}
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/sandboxes", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testAPIKey)
			req.Header.Set("Connection", headerReservation) // ingress metadata must survive hop-by-hop header removal
			resp := httptest.NewRecorder()
			a.srv.ServeHTTP(resp, req)
			var created createdSandbox
			if err := json.Unmarshal(resp.Body.Bytes(), &created); resp.Code != http.StatusCreated || err != nil {
				t.Fatalf("anonymous forwarded create: %d %s, %v", resp.Code, resp.Body, err)
			}
			select {
			case id := <-reservationIDs:
				if (id != "") != tc.reserved || (id != "" && created.ID != id) {
					t.Fatalf("forwarded reservation %q (expected reservation: %t), created %+v", id, tc.reserved, created.Sandbox)
				}
			default:
				t.Fatal("anonymous create did not reach the chosen peer")
			}
			assertPlacementOwner(t, ctx, a, created.Name, b.name)
			if count, err := a.store.CountUserSandboxes(ctx, "owner"); err != nil || count != 1 {
				t.Fatalf("create left %d sandboxes or reservations, err = %v; want just the created sandbox", count, err)
			}
		})
	}
}

func TestClusterPlacementCreateAndResourceConstraints(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, nil)
	post := func(path, body string, want int) {
		t.Helper()
		resp := admissionRequest(a.srv, ctx, http.MethodPost, path, body)
		if resp.Code != want {
			t.Fatalf("POST %s: %d %s; want %d", path, resp.Code, resp.Body, want)
		}
	}
	post("/sandboxes", `{"name":"on-bravo", "env":{"marker":"forward the body"}}`, 201)
	assertPlacementOwner(t, ctx, a, "on-bravo", b.name)
	b.eng.mu.Lock()
	marker := b.eng.LastCreateSpec.Env["marker"]
	b.eng.mu.Unlock()
	if marker != "forward the body" || a.eng.nextID.Load() != 0 {
		t.Fatalf("wrong engine or lost request body: ingress boots=%d target env=%q", a.eng.nextID.Load(), marker)
	}

	// Alpha is now lighter, but neither the fork nor a request for Bravo's
	// image can run there. The fork mock checks its source exists locally.
	post("/sandboxes", `{"name":"forked","from":"on-bravo"}`, 201)
	assertPlacementOwner(t, ctx, a, "forked", b.name)
	placementMust(t, b.store.CreateImage(ctx, store.ImageRecord{
		ID: "image", UserID: "owner", Name: "private", Node: b.name, Source: "import:private", FilePath: filepath.Join(b.dir, "private.ext4"),
	}))
	post("/sandboxes", `{"name":"from-image","image":"private"}`, 201)
	assertPlacementOwner(t, ctx, a, "from-image", b.name)
	placementMust(t, a.store.CreateImage(ctx, store.ImageRecord{
		ID: "tier", Name: "test-tier", Source: "built-in", FilePath: filepath.Join(b.dir, "images", "rootfs-test-tier.ext4"),
	}))
	post("/sandboxes", `{"name":"from-tier","image":"test-tier"}`, 201)
	assertPlacementOwner(t, ctx, a, "from-tier", a.name)
	a.eng.mu.Lock()
	tierPath := a.eng.LastCreateSpec.BaseImage
	a.eng.mu.Unlock()
	if want := filepath.Join(a.dir, "images", "rootfs-test-tier.ext4"); tierPath != want {
		t.Fatalf("placed tier uses %q, want local path %q", tierPath, want)
	}

	for _, m := range []*placementTestMember{a, b} {
		placementMust(t, m.store.CreatePersistentVolume(ctx, store.PersistentVolume{
			ID: m.name, UserID: "owner", Name: m.name, Node: m.name, Status: "ready", FilePath: filepath.Join(m.dir, "data.ext4"),
		}))
	}
	post("/sandboxes", `{"name":"from-volume","persistent_volumes":[{"name":"bravo","mount":"/data"}]}`, 201)
	assertPlacementOwner(t, ctx, a, "from-volume", b.name)
	split := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes",
		`{"name":"split","persistent_volumes":[{"name":"alpha","mount":"/a"},{"name":"bravo","mount":"/b"}]}`)
	if split.Code != 409 || !strings.Contains(split.Body.String(), `"code":"volumes_on_different_nodes"`) {
		t.Fatalf("split volumes: %d %s", split.Code, split.Body)
	}

	placementMust(t, b.store.CreateSandbox(ctx, store.Sandbox{
		ID: "siblings", Name: "siblings", CreatedBy: "owner", Node: b.name, Status: "stopped", NetPolicy: []byte(`{"default":"deny","siblings":"allow"}`),
	}))
	post("/sandboxes", `{"name":"same-network","net_policy":{"siblings":"allow"}}`, 201)
	assertPlacementOwner(t, ctx, a, "same-network", b.name)
}

func TestClusterPlacementResumesOnlyReadyCopies(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, nil)
	manifest := `{"type":"memory","vcpus":1,"mem_mib":1024}`
	legacy := store.SnapshotRecord{ID: "legacy", UserID: "owner", Name: "legacy", MemPath: filepath.Join(a.dir, "legacy", "mem"), ManifestJSON: manifest}
	placementMust(t, a.store.CreateSnapshot(ctx, legacy))
	placementMust(t, b.node.Barrier(ctx))
	resp := admissionRequest(b.srv, ctx, http.MethodPost, "/snapshots/legacy/resume", `{"name":"old-restore"}`)
	if resp.Code != 201 {
		t.Fatalf("resume legacy snapshot: %d %s", resp.Code, resp.Body)
	}
	assertPlacementOwner(t, ctx, a, "old-restore", a.name)

	golden := store.SnapshotRecord{ID: "golden", UserID: "owner", Name: "golden", MemPath: filepath.Join(a.dir, "golden", "mem"), ManifestJSON: manifest}
	placementMust(t, a.store.CreateSnapshotWithCopy(ctx, golden, 1))
	attempt, err := b.store.BeginSnapshotCopy(ctx, golden.ID, a.name)
	placementMust(t, err)
	resp = admissionRequest(a.srv, ctx, http.MethodPost, "/snapshots/golden/resume", `{"name":"while-copying"}`)
	if resp.Code != 201 {
		t.Fatalf("resume while copying: %d %s", resp.Code, resp.Body)
	}
	assertPlacementOwner(t, ctx, a, "while-copying", a.name)

	placementMust(t, b.store.FinishSnapshotCopy(ctx, golden.ID, attempt, 1, false))
	resp = admissionRequest(a.srv, ctx, http.MethodPost, "/snapshots/golden/resume", `{"name":"on-replica"}`)
	if resp.Code != 201 {
		t.Fatalf("resume on replica: %d %s", resp.Code, resp.Body)
	}
	assertPlacementOwner(t, ctx, a, "on-replica", b.name)
	b.eng.mu.Lock()
	dir := b.eng.resumeDir
	b.eng.mu.Unlock()
	if dir != b.srv.snapshotReplicaDir("owner", golden.ID) {
		t.Fatalf("replica resumed from %q, not its local copy", dir)
	}
}

func TestClusterPlacementRetriesOnlyPreBootRefusal(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int32
	var fillErr error
	ready := make(chan struct{})
	var fill func()
	ctx, a, b := newPlacementPair(t, false, func(m *placementTestMember, r *http.Request) error {
		targetHits.Add(1)
		if r.Header.Get(headerPlace) != m.name {
			return errors.New("forward missing placement marker")
		}
		<-ready
		fill()
		return fillErr
	})
	advertisePlacementVersions(t, ctx, a, b, 2)
	fill = sync.OnceFunc(func() {
		fillErr = b.store.CreateSandbox(ctx, store.Sandbox{
			ID: "competing-boot", Name: "competing-boot", CreatedBy: "another-owner", Node: b.name,
			Status: "running", CPUs: 12, MemoryMB: 1024,
		})
	})
	close(ready)
	resp := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"fallback","env":{"marker":"kept"}}`)
	if resp.Code != 201 {
		t.Fatalf("no fallback after capacity refusal: %d %s", resp.Code, resp.Body)
	}
	assertPlacementOwner(t, ctx, a, "fallback", a.name)
	if targetHits.Load() != 1 || b.eng.nextID.Load() != 0 {
		t.Fatalf("expected one target refusal before boot: hits=%d boots=%d", targetHits.Load(), b.eng.nextID.Load())
	}
	a.eng.mu.Lock()
	marker := a.eng.LastCreateSpec.Env["marker"]
	a.eng.mu.Unlock()
	if marker != "kept" {
		t.Fatalf("local fallback lost body: %q", marker)
	}
	const tightKey = testAPIKey + "-tight"
	placementMust(t, a.store.CreateUser(ctx, store.User{
		ID: "tight", Name: "tight", APIKeyHash: sha256Hex(tightKey), SubnetIndex: 1,
		MaxSandboxes: 1, MaxCPUsPerSandbox: 4, MaxMemoryMBPerSandbox: 4096,
	}))
	placementMust(t, a.store.ReserveSandbox(ctx, store.Reservation{
		ID: "pending", Name: "pending", UserID: "tight", Node: a.name,
		MaxSandboxes: 1, CPUs: 1, MemoryMB: 1024, Lease: time.Minute,
	}))
	placementMust(t, a.store.CreateSandbox(ctx, store.Sandbox{
		ID: "saturation", Name: "saturation", CreatedBy: "another-owner", Node: a.name,
		Status: "running", CPUs: 10, MemoryMB: 1024,
	}))
	refused := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"over"}`)
	if refused.Code != 503 || refused.Header().Get("Retry-After") == "" ||
		refused.Body.String() != "{\"code\":\"capacity_unavailable\",\"error\":\"node capacity unavailable\"}\n" {
		t.Fatalf("no-fit response: %d %s headers %v", refused.Code, refused.Body, refused.Header())
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/sandboxes", strings.NewReader(`{"name":"different"}`))
	req.Header.Set("Authorization", "Bearer "+tightKey)
	quota := httptest.NewRecorder()
	a.srv.ServeHTTP(quota, req)
	if quota.Code != 429 || quota.Header().Get("Retry-After") != "5" ||
		quota.Body.String() != "{\"code\":\"quota_exceeded\",\"error\":\"sandbox limit reached (1/1)\"}\n" {
		t.Fatalf("no-fit placement masked quota refusal: %d %s headers %v", quota.Code, quota.Body, quota.Header())
	}
}

func TestClusterPlacementDoesNotRetryAfterEngineError(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, false, func(m *placementTestMember, _ *http.Request) error {
		m.eng.CreateErr = cluster.ErrNoQuorum
		return nil
	})
	resp := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"uncertain"}`)
	if resp.Code != 503 || !strings.Contains(resp.Body.String(), `"code":"cluster_unavailable"`) ||
		a.eng.attempts.Load() != 0 || b.eng.attempts.Load() != 1 {
		t.Fatalf("non-capacity 503 was retried or lost: %d %s, boot attempts %d/%d", resp.Code, resp.Body, a.eng.attempts.Load(), b.eng.attempts.Load())
	}
	if count, err := b.store.CountUserSandboxes(ctx, "owner"); err != nil || count != 0 {
		t.Fatalf("failed boot left a reservation: %d, %v", count, err)
	}
}

func TestClusterPlacementRetriesDialFailure(t *testing.T) {
	t.Parallel()
	ctx, a, b := newPlacementPair(t, true, nil)
	var selected []string
	a.store.SetReplicator(placementTestReplicator(func(ctx context.Context, data []byte) ([]byte, error) {
		var cmd store.Command
		if err := json.Unmarshal(data, &cmd); err != nil {
			return nil, err
		}
		result, err := a.node.Propose(ctx, data)
		if err == nil && cmd.Type == "sandbox.reserve" {
			var r store.CommandResult
			if err := json.Unmarshal(result, &r); err != nil {
				return nil, err
			}
			var node string
			if err := json.Unmarshal(r.Value, &node); err != nil {
				return nil, err
			}
			selected = append(selected, node)
		}
		return result, err
	}))
	resp := admissionRequest(a.srv, ctx, http.MethodPost, "/sandboxes", `{"name":"dial-fallback"}`)
	if resp.Code != 201 {
		t.Fatalf("no fallback on dial failure: %d %s", resp.Code, resp.Body)
	}
	assertPlacementOwner(t, ctx, a, "dial-fallback", a.name)
	if b.eng.nextID.Load() != 0 {
		t.Fatalf("dial failure booted on the unreachable member")
	}
	if len(selected) != 2 || selected[0] != b.name || selected[1] != a.name {
		t.Fatalf("dial failure did not release and re-reserve on the other member: %v", selected)
	}
}

func TestSingleMemberAdmissionMatchesUnclustered(t *testing.T) {
	ctx := t.Context()
	baseline, _ := setupAdmission(t, newMockEngine(), 4, WithNodeName("alpha"), WithAdmission(pkg.AdmissionConfig{VCPUs: 1}))
	placementMust(t, baseline.store.EnrollMember(ctx, store.Member{Name: "alpha", Address: "alpha:7443", Role: "member", Cordoned: true}))
	placementMust(t, baseline.store.EnrollMember(ctx, store.Member{Name: "witness", Address: "witness:7443", Role: "witness"}))
	placementMust(t, baseline.store.CreateSandbox(ctx, store.Sandbox{
		ID: "existing", Name: "existing", Node: "alpha", Status: "running", CreatedBy: "owner", CPUs: 1, MemoryMB: 1024,
	}))
	f := NewForwarder("alpha", func(context.Context, string) (net.Conn, error) {
		t.Error("single-member request tried to forward")
		return nil, errors.New("unexpected dial")
	})
	t.Cleanup(f.CloseIdleConnections)
	only := New(newMockEngine(), baseline.store, t.TempDir(), WithNodeName("alpha"), WithForwarder(f), WithAdmission(pkg.AdmissionConfig{VCPUs: 1}))
	t.Cleanup(only.Close)
	for _, body := range []string{`{`, `{"name":"existing"}`, `{"name":"missing-image","image":"missing"}`, `{"name":"over-capacity"}`} {
		before := admissionRequest(baseline, ctx, http.MethodPost, "/sandboxes", body)
		after := admissionRequest(only, ctx, http.MethodPost, "/sandboxes", body)
		if before.Code != after.Code || before.Body.String() != after.Body.String() ||
			before.Header().Get("Retry-After") != after.Header().Get("Retry-After") ||
			before.Header().Get("X-Bhatti-Existing") != after.Header().Get("X-Bhatti-Existing") {
			t.Fatalf("single-member request %s: %d %s; unclustered %d %s", body, after.Code, after.Body, before.Code, before.Body)
		}
	}
}
