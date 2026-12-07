package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/agent"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/httpstream"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const (
	routingAPI  = "api.routing.test"
	routingZone = "routing.test"
	routingUser = "usr_routing"
	routingWait = time.Minute
)

// The fake replicator advances both real SQLite stores in order. A test can
// hold a replica behind until its API asks for a barrier, without sleeps or
// timing an election.
type routingReplication struct {
	mu       sync.Mutex
	index    uint64
	stores   [2]*store.Store
	lagged   [2]bool
	pending  [2][]routingEntry
	barriers [2]atomic.Int64
}

type routingEntry struct {
	index uint64
	data  []byte
}

type routingProposer struct {
	*routingReplication
	self int
}

func (p routingProposer) Propose(ctx context.Context, data []byte) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.index++
	var result []byte
	for i, st := range p.stores {
		if p.lagged[i] && i != p.self {
			p.pending[i] = append(p.pending[i], routingEntry{p.index, data})
			continue
		}
		res := st.ApplyCommand(ctx, p.index, data)
		if i == p.self {
			result = res
		}
	}
	return result, nil
}

func (p routingProposer) barrier(ctx context.Context) error {
	p.barriers[p.self].Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.pending[p.self] {
		p.stores[p.self].ApplyCommand(ctx, e.index, e.data)
	}
	p.pending[p.self] = nil
	p.lagged[p.self] = false
	return ctx.Err()
}

type routingEngine struct {
	*smokeEngine
	guest string
}

func (e *routingEngine) Tunnel(ctx context.Context, id string, port int) (io.ReadWriteCloser, error) {
	if port != 8123 || e.guest == "" {
		return e.mockEngine.Tunnel(ctx, id, port)
	}
	if _, err := e.Status(ctx, id); err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", e.guest)
}

type routingMember struct {
	name       string
	st         *store.Store
	eng        *routingEngine
	srv        *Server
	mux        transport.Mux
	pub        *httptest.Server
	memberHTTP *http.Server
	hops       atomic.Int64
	apiHops    atomic.Int64
}

func (m *routingMember) record(build string, features map[string]int) store.Member {
	return store.Member{
		Name: m.name, Address: m.mux.Listener(transport.ALPNHTTP).Addr().String(), Role: "member",
		Version: build, CommandVersions: m.st.MaxCommandVersions(), Features: features,
	}
}

func newRoutingPair(t *testing.T, guest string, opts ...ServerOption) ([2]*routingMember, *routingReplication) {
	t.Helper()
	ca, err := transport.NewCA("routing-test")
	mustRouteTest(t, err)
	caPEM, _, err := ca.PEM()
	mustRouteTest(t, err)
	group := &routingReplication{}
	var members [2]*routingMember
	for i, name := range []string{"first", "second"} {
		dir := t.TempDir()
		st, err := store.New(t.Context(), filepath.Join(dir, "state.db"))
		mustRouteTest(t, err)
		t.Cleanup(func() { st.Close() })
		group.stores[i] = st
		key, csr, err := transport.NewNodeKey(name)
		mustRouteTest(t, err)
		cert, err := ca.Sign(csr, name, "member", time.Hour)
		mustRouteTest(t, err)
		mux, err := transport.Listen(transport.Config{
			Listen: "127.0.0.1:0", CAPEM: caPEM, CertPEM: cert, KeyPEM: key,
			IsMember: func(name string) bool { return name == "first" || name == "second" },
		})
		mustRouteTest(t, err)
		t.Cleanup(func() { mux.Close() })
		forwarder := NewForwarder(name, func(ctx context.Context, target string) (net.Conn, error) {
			return cluster.DialMemberHTTP(ctx, mux, st, target)
		})
		t.Cleanup(forwarder.CloseIdleConnections)
		eng := &routingEngine{smokeEngine: &smokeEngine{mockEngine: newMockEngine(), files: make(map[string][]byte)}, guest: guest}
		eng.ExecResult.Stdout = name + " ran this\n"
		eng.TunnelPeer = make(chan net.Conn, 1)
		proposer := routingProposer{group, i}
		st.SetReplicator(proposer)
		srv := New(eng, st, dir, append([]ServerOption{
			WithNodeName(name), WithClusterBarrier(proposer.barrier), WithForwarder(forwarder),
			WithDomains(Domain{APIHost: routingAPI, ProxyZone: routingZone}),
		}, opts...)...)
		srv.clusterReady.Store(true)
		srv.SetPublicProxy(NewPublicProxyHandler(eng, st, srv.ResumeSem(), srv.TouchActivity, srv.EnsureHot))
		t.Cleanup(srv.Close)
		members[i] = &routingMember{name: name, st: st, eng: eng, srv: srv, mux: mux}
	}
	st := members[0].st
	mustRouteTest(t, st.CreateUser(t.Context(), store.User{
		ID: routingUser, Name: "routing-user", APIKeyHash: sha256Hex(testAPIKey),
		MaxSandboxes: 50, MaxCPUsPerSandbox: 4, MaxMemoryMBPerSandbox: 4096, SubnetIndex: 1,
	}))
	for _, member := range members {
		ln := member.mux.Listener(transport.ALPNHTTP)
		mustRouteTest(t, st.UpsertMember(t.Context(), member.record("v2.8.5", nil)))
		api := member.srv.MemberHandler()
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		memberHTTP := &http.Server{Protocols: protocols, ConnContext: httpstream.ConnContext, Handler: httpstream.EarlyResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			member.hops.Add(1)
			if r.Header.Get(headerForwardAPI) == "1" {
				member.apiHops.Add(1)
			}
			api.ServeHTTP(w, r)
		}))}
		member.memberHTTP = memberHTTP
		go func() { _ = memberHTTP.Serve(ln) }()
		t.Cleanup(func() { memberHTTP.Close() })
		member.pub = httptest.NewUnstartedServer(httpstream.EarlyResponses(member.srv))
		member.pub.Config.ConnContext = httpstream.ConnContext
		member.pub.Listener = httpstream.ServerListener(member.pub.Listener)
		member.pub.Start()
		t.Cleanup(member.pub.Close)
	}
	return members, group
}

func mustRouteTest(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func routingSandbox(t *testing.T, publisher, owner *routingMember, id, name string) store.Sandbox {
	t.Helper()
	info, err := owner.eng.Create(t.Context(), engine.SandboxSpec{Name: name})
	mustRouteTest(t, err)
	sb := store.Sandbox{
		ID: id, Name: name, EngineID: info.EngineID, Status: "running", CreatedBy: routingUser, Node: owner.name,
		NetPolicy: json.RawMessage(`{"default":"public"}`),
	}
	mustRouteTest(t, publisher.st.CreateSandbox(t.Context(), sb))
	return sb
}

type routingResponse struct {
	status int
	body   string
	header http.Header
}

func routingRequest(t *testing.T, base, host, method, path string, body io.Reader, headers http.Header) routingResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), routingWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	mustRouteTest(t, err)
	req.Host = host
	if headers != nil {
		req.Header = headers.Clone()
	}
	if host == routingAPI {
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
	}
	resp, err := testHTTPClient.Do(req)
	mustRouteTest(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	mustRouteTest(t, err)
	return routingResponse{resp.StatusCode, string(data), resp.Header}
}

func routingWS(t *testing.T, member *routingMember, host, path string, auth bool) *websocket.Conn {
	t.Helper()
	header := http.Header{"Host": {host}}
	if auth {
		header.Set("Authorization", "Bearer "+testAPIKey)
	}
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = routingWait
	ws, resp, err := dialer.Dial("ws"+strings.TrimPrefix(member.pub.URL, "http")+path, header)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			t.Fatalf("%s WS %s: %v (status %d)", host, path, err, resp.StatusCode)
		}
		t.Fatal(err)
	}
	mustRouteTest(t, ws.SetReadDeadline(time.Now().Add(routingWait)))
	mustRouteTest(t, ws.SetWriteDeadline(time.Now().Add(routingWait)))
	return ws
}

func TestClusterOwnerRoutingHTTPAndWebSockets(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	sb := routingSandbox(t, m[1], m[1], "sandbox-two", "owner-sandbox")
	base := "/sandboxes/" + sb.Name
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", base + "/exec", `{"cmd":["echo"]}`, 200},
		{"POST", base + "/exec", `{}`, 400},
		{"PUT", base + "/files?path=%2Fdata", "forwarded file\x00", 200},
		{"GET", base + "/files?path=%2Fdata", "", 200},
		{"GET", base + "/files?path=%2Fmissing", "", 404},
	} {
		local := routingRequest(t, m[1].pub.URL, routingAPI, tc.method, tc.path, strings.NewReader(tc.body), nil)
		via := routingRequest(t, m[0].pub.URL, routingAPI, tc.method, tc.path, strings.NewReader(tc.body), nil)
		if local.status != tc.status || via.status != local.status || via.body != local.body ||
			via.header.Get("Content-Type") != local.header.Get("Content-Type") || len(via.header.Values("X-Request-ID")) != 1 {
			t.Fatalf("%s %s: local %+v, forwarded %+v", tc.method, tc.path, local, via)
		}
	}
	mustRouteTest(t, m[1].st.SetShellToken(t.Context(), sb.ID, sha256Hex("shared-shell-token")))
	var localShell, localPrompt string
	for _, member := range []*routingMember{m[1], m[0]} {
		func() {
			ws := routingWS(t, member, routingAPI, "/_shell/"+sb.ID+"/ws", false)
			defer ws.Close()
			mustRouteTest(t, ws.WriteJSON(map[string]string{"type": "auth", "token": "shared-shell-token"}))
			_, hello, err := ws.ReadMessage()
			mustRouteTest(t, err)
			_, prompt, err := ws.ReadMessage()
			mustRouteTest(t, err)
			if member == m[1] {
				localShell, localPrompt = string(hello), string(prompt)
			}
			if string(hello) != localShell || !strings.Contains(localShell, `"type":"connected"`) || string(prompt) != localPrompt || !strings.Contains(localPrompt, "$") {
				t.Fatalf("shell returned %s / %s, direct shell %s / %s", hello, prompt, localShell, localPrompt)
			}
		}()
		func() {
			ws := routingWS(t, member, routingAPI, base+"/tunnel?port=8080", true)
			defer ws.Close()
			var guest net.Conn
			select {
			case guest = <-m[1].eng.TunnelPeer:
			case <-time.After(routingWait):
				t.Fatal("tunnel never reached the owner")
			}
			defer guest.Close()
			mustRouteTest(t, guest.SetDeadline(time.Now().Add(routingWait)))
			mustRouteTest(t, ws.WriteMessage(websocket.BinaryMessage, []byte("ping")))
			var data [4]byte
			_, err := io.ReadFull(guest, data[:])
			mustRouteTest(t, err)
			if string(data[:]) != "ping" {
				t.Fatalf("guest received %q", data)
			}
			_, err = guest.Write([]byte("pong"))
			mustRouteTest(t, err)
			typ, msg, err := ws.ReadMessage()
			mustRouteTest(t, err)
			if typ != websocket.BinaryMessage || string(msg) != "pong" {
				t.Fatalf("tunnel sent frame %d %q", typ, msg)
			}
		}()
	}
}

type routingFileWriteRejector struct {
	*routingEngine
	prefix bool
	calls  atomic.Int64
}

const (
	routingUploadSize   = 64 << 30
	routingUploadPrefix = 32 << 10
	routingNoSpace      = "no space: need 64 GiB"
	routingRefusalBody  = `{"error":"` + routingNoSpace + `: guest filesystem out of space"}` + "\n"
)

func (e *routingFileWriteRejector) FileWrite(_ context.Context, _, _, _ string, size int64, body io.Reader) error {
	if size != routingUploadSize {
		return fmt.Errorf("received Content-Length %d, want %d", size, int64(routingUploadSize))
	}
	if e.prefix {
		// Old lohar preflights the size before reading any frames, but the
		// host has already started reading HTTP when it discovers the refusal.
		if _, err := io.CopyN(io.Discard, body, routingUploadPrefix); err != nil {
			return err
		}
	}
	e.calls.Add(1)
	return fmt.Errorf("%s: %w", routingNoSpace, agent.ErrNoSpace)
}

func TestClusterFileWriteEarlyResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix bool
	}{
		{"before continue", false},
		{"during upload", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rejecting *routingFileWriteRejector
			m, _ := newRoutingPair(t, "", WithRateLimits(pkg.RateLimits{Exec: pkg.RateBucket{PerMinute: 600, Burst: 100}}), func(s *Server) {
				if s.nodeName == "second" {
					rejecting = &routingFileWriteRejector{routingEngine: s.engine.(*routingEngine), prefix: tc.prefix}
					s.engine = rejecting
				}
			})
			sb := routingSandbox(t, m[0], m[1], "upload-target", "upload")
			client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
			t.Cleanup(client.CloseIdleConnections)
			attempts := int64(20)
			if tc.prefix {
				attempts = 100
			}
			for i := range attempts {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
					m[0].pub.URL+"/sandboxes/"+sb.ID+"/files?path=/workspace/huge", io.LimitReader(zeroReader{}, routingUploadSize))
				mustRouteTest(t, err)
				req.ContentLength = routingUploadSize
				req.Host = routingAPI
				req.Header.Set("Authorization", "Bearer "+testAPIKey)
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("attempt %d: upload failed instead of returning the owner's 507: %v", i, err)
					continue
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusInsufficientStorage || string(body) != routingRefusalBody || err != nil {
					t.Errorf("attempt %d: upload returned %d %q (%v); want 507 %q", i, resp.StatusCode, body, err, routingRefusalBody)
				}
			}
			if got := rejecting.calls.Load(); got != attempts {
				t.Errorf("owner refused %d requests; want %d", got, attempts)
			}
		})
	}
}

type routingUploadRaceConn struct {
	net.Conn
	wroteHeaders bool
	sentBody     int
	reads        int
	response     chan struct{}
	writeFailed  chan struct{}
	deliver      chan struct{}
}

func (c *routingUploadRaceConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.reads++
	if c.reads == 2 { // the first TLS record was the owner's 100 Continue
		close(c.response)
		<-c.deliver
	}
	return n, err
}

func (c *routingUploadRaceConn) Write(p []byte) (int, error) {
	if c.sentBody >= routingUploadPrefix {
		<-c.response
		close(c.writeFailed)
		return 0, syscall.EPIPE
	}
	n, err := c.Conn.Write(p)
	if c.wroteHeaders {
		c.sentBody += n
	}
	c.wroteHeaders = true
	return n, err
}

func TestClusterFileWriteResponseBeatsUploadWriteError(t *testing.T) {
	var fault *routingUploadRaceConn
	forwarder := NewForwarder("first", func(context.Context, string) (net.Conn, error) { return fault, nil })
	t.Cleanup(forwarder.CloseIdleConnections)
	m, _ := newRoutingPair(t, "", func(s *Server) {
		if s.nodeName == "first" {
			s.forwarder = forwarder
		} else {
			s.engine = &routingFileWriteRejector{routingEngine: s.engine.(*routingEngine), prefix: true}
		}
	})
	sb := routingSandbox(t, m[0], m[1], "upload-race", "upload")
	conn, err := cluster.DialMemberHTTP(t.Context(), m[0].mux, m[0].st, m[1].name)
	mustRouteTest(t, err)
	t.Cleanup(func() { conn.Close() })
	mustRouteTest(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	synctest.Test(t, func(t *testing.T) {
		fault = &routingUploadRaceConn{
			Conn: conn, response: make(chan struct{}), writeFailed: make(chan struct{}), deliver: make(chan struct{}),
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut,
			"http://"+routingAPI+"/sandboxes/"+sb.ID+"/files?path=/workspace/huge", io.LimitReader(zeroReader{}, routingUploadSize))
		req.ContentLength = routingUploadSize
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			m[0].srv.ServeHTTP(rec, req)
			close(done)
		}()
		select {
		case <-fault.writeFailed:
			// The final response is already off the wire, but transport's
			// reader hasn't been given it yet. Force the racing upload write
			// to fail first without relying on TCP reset timing.
			synctest.Wait()
		case <-done:
			close(fault.deliver)
			t.Fatalf("request ended before the racing write: %d %s", rec.Code, rec.Body)
		}
		close(fault.deliver)
		<-done
		if rec.Code != http.StatusInsufficientStorage || rec.Body.String() != routingRefusalBody {
			t.Fatalf("racing upload returned %d %q; want 507 %q", rec.Code, rec.Body, routingRefusalBody)
		}
	})
}

func TestClusterMixedVersionOperations(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	ctx := t.Context()
	mustRouteTest(t, m[0].st.UpsertMember(ctx, m[0].record("dev", MemberFeatures())))
	for _, member := range m {
		mustRouteTest(t, m[0].st.SetMemberCapacity(ctx, member.name, 8, 8192, 8, 8192))
	}
	secret := routingRequest(t, m[0].pub.URL, routingAPI, "POST", "/secrets", strings.NewReader(`{"name":"APP_TOKEN","value":"token"}`), nil)
	if secret.status != http.StatusCreated {
		t.Fatalf("set secret: %+v", secret)
	}
	for i, owner := range m {
		t.Run(owner.name, func(t *testing.T) {
			ingress := m[1-i]
			name := "mixed-" + owner.name
			mustRouteTest(t, owner.st.SetMemberCordoned(ctx, ingress.name, true))
			create := routingRequest(t, ingress.pub.URL, routingAPI, "POST", "/sandboxes",
				strings.NewReader(fmt.Sprintf(`{"name":%q,"net_policy":{"default":"public"}}`, name)), nil)
			mustRouteTest(t, owner.st.SetMemberCordoned(ctx, ingress.name, false))
			var sb store.Sandbox
			if err := json.Unmarshal([]byte(create.body), &sb); create.status != http.StatusCreated || err != nil {
				t.Fatalf("create through %s onto %s: %+v (%v)", ingress.name, owner.name, create, err)
			}
			stored, err := owner.st.GetSandbox(ctx, routingUser, sb.ID)
			if err != nil || stored.Node != owner.name {
				t.Fatalf("create through %s did not land on %s: %+v (%v)", ingress.name, owner.name, stored, err)
			}
			base := "/sandboxes/" + name
			for _, op := range []struct{ method, path, body, want string }{
				{"POST", base + "/exec", `{"cmd":["echo"]}`, owner.name + " ran this"},
				{"PUT", base + "/files?path=%2Fdata", "mixed-version file\x00", ""},
				{"GET", base + "/files?path=%2Fdata", "", "mixed-version file\x00"},
			} {
				via := routingRequest(t, ingress.pub.URL, routingAPI, op.method, op.path, strings.NewReader(op.body), nil)
				localPath := op.path
				if op.method == http.MethodPut {
					localPath += "-direct" // this write must not repair the forwarded write
				}
				local := routingRequest(t, owner.pub.URL, routingAPI, op.method, localPath, strings.NewReader(op.body), nil)
				if local.status != http.StatusOK || via.status != local.status || via.body != local.body || !strings.Contains(via.body, op.want) {
					t.Fatalf("%s %s: forwarded %+v; direct %+v", op.method, op.path, via, local)
				}
			}
			mustRouteTest(t, owner.st.SetShellToken(ctx, sb.ID, sha256Hex("mixed-shell-token")))
			shell := func(member *routingMember) [2]string {
				ws := routingWS(t, member, routingAPI, "/_shell/"+sb.ID+"/ws", false)
				defer ws.Close()
				mustRouteTest(t, ws.WriteJSON(map[string]string{"type": "auth", "token": "mixed-shell-token"}))
				var frames [2]string
				for j := range frames {
					_, frame, err := ws.ReadMessage()
					mustRouteTest(t, err)
					frames[j] = string(frame)
				}
				return frames
			}
			direct, via := shell(owner), shell(ingress)
			if via != direct || !strings.Contains(via[0], `"type":"connected"`) || !strings.Contains(via[1], "$") {
				t.Fatalf("shell frames: forwarded %q; direct %q", via, direct)
			}
			grant := routingRequest(t, ingress.pub.URL, routingAPI, "POST", "/secrets/APP_TOKEN/grants",
				strings.NewReader(fmt.Sprintf(`{"sandbox":%q,"hosts":["api.example.com"]}`, name)), nil)
			var g grantJSON
			if err := json.Unmarshal([]byte(grant.body), &g); grant.status != http.StatusCreated || err != nil || g.ID == "" || g.SandboxID != sb.ID {
				t.Fatalf("grant through %s onto %s: %+v (%v)", ingress.name, owner.name, grant, err)
			}
		})
	}
	for _, path := range []string{"/sandboxes", "/secrets/grants"} {
		first := routingRequest(t, m[0].pub.URL, routingAPI, "GET", path, nil, nil)
		second := routingRequest(t, m[1].pub.URL, routingAPI, "GET", path, nil, nil)
		if first.status != http.StatusOK || first.status != second.status || first.body != second.body {
			t.Fatalf("%s: first %+v; second %+v", path, first, second)
		}
		if path == "/sandboxes" && strings.Count(first.body, `"thermal":"hot"`) != len(m) {
			t.Fatalf("list through mixed versions did not include both thermal states: %s", first.body)
		}
		if path == "/secrets/grants" {
			var grants []grantJSON
			mustRouteTest(t, json.Unmarshal([]byte(first.body), &grants))
			if len(grants) != len(m) {
				t.Fatalf("want one routed grant per owner, got %s", first.body)
			}
		}
	}
}

// A legacy owner still routes by Host on its mTLS listener. The unix ingress
// must supply a Host the owner accepts instead of requiring the new header.
func TestClusterUnixSocketIngressForwardsAPI(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	sb := routingSandbox(t, m[1], m[1], "sandbox-unix", "unix-owned")
	dir, err := os.MkdirTemp("/tmp", "bs") // AF_UNIX path cap rules out t.TempDir()
	mustRouteTest(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	mustRouteTest(t, err)
	hs := &http.Server{Handler: m[0].srv}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() { hs.Close() })
	client := &http.Client{Timeout: routingWait, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	t.Cleanup(client.CloseIdleConnections)
	for _, tc := range []struct {
		build    string
		features map[string]int
		apiHops  int64
	}{
		{build: "v2.8.1"},
		{build: "v2.8.5", features: map[string]int{}},
		{build: "dev", features: MemberFeatures(), apiHops: 1},
	} {
		mustRouteTest(t, m[0].st.UpsertMember(t.Context(), m[1].record(tc.build, tc.features)))
		before := m[1].apiHops.Load()
		req, err := http.NewRequestWithContext(t.Context(), "POST", "http://unix/sandboxes/"+sb.Name+"/exec", strings.NewReader(`{"cmd":["echo"]}`))
		mustRouteTest(t, err)
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		resp, err := client.Do(req)
		mustRouteTest(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		mustRouteTest(t, err)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "second ran this") {
			t.Fatalf("exec through the first member's unix socket to %s: %d %s", tc.build, resp.StatusCode, body)
		}
		if got := m[1].apiHops.Load() - before; got != tc.apiHops {
			t.Errorf("%s with features %v received %d API markers, want %d", tc.build, tc.features, got, tc.apiHops)
		}
	}
}

func TestClusterOwnerRoutingAfterBarrier(t *testing.T) {
	for _, staleOwner := range []bool{false, true} {
		name := "missing"
		if staleOwner {
			name = "misdirected"
		}
		t.Run(name, func(t *testing.T) {
			m, group := newRoutingPair(t, "")
			owner := m[1]
			if staleOwner {
				routingSandbox(t, m[1], m[1], "gone", "recent")
				owner = m[0]
			}
			group.mu.Lock()
			group.lagged[0] = true
			group.mu.Unlock()
			if staleOwner {
				mustRouteTest(t, m[1].st.DeleteSandbox(t.Context(), routingUser, "gone"))
			}
			routingSandbox(t, m[1], owner, "new-id", "recent")
			// The incoming body cannot be rewound. A 421 is retryable because
			// the member refuses ownership before asking us to read any bytes.
			body := io.NopCloser(strings.NewReader(`{"cmd":["run once"]}`))
			resp := routingRequest(t, m[0].pub.URL, routingAPI, "POST", "/sandboxes/recent/exec", body, nil)
			if resp.status != 200 || !strings.Contains(resp.body, owner.name+" ran this") || resp.header.Get(headerMisdirected) != "" {
				t.Fatalf("request across stale replicas = %+v", resp)
			}
			if group.barriers[0].Load() != 1 || m[1].hops.Load() != 1 || m[0].hops.Load() != 0 {
				t.Fatalf("want one catch-up and no forwarding loop: barriers=%d ingress=%d peer=%d", group.barriers[0].Load(), m[0].hops.Load(), m[1].hops.Load())
			}
		})
	}
}

func TestClusterForwardedRequestSpendsOnlyOwnersBudget(t *testing.T) {
	m, _ := newRoutingPair(t, "", WithRateLimits(pkg.RateLimits{Exec: pkg.RateBucket{PerMinute: 1, Burst: 1}}))
	routingSandbox(t, m[0], m[0], "sandbox-local", "local")
	routingSandbox(t, m[1], m[1], "sandbox-remote", "remote")
	for _, tc := range []struct {
		path    string
		status  int
		content string
	}{
		{"/sandboxes/local/exec", 200, "first ran this"},
		{"/sandboxes/remote/exec", 200, "second ran this"},
		{"/sandboxes/remote/exec", 429, `"code":"rate_limited"`},
	} {
		spoofed := http.Header{headerForwardedBy: {"second"}, headerPlace: {"first"}}
		resp := routingRequest(t, m[0].pub.URL, routingAPI, "POST", tc.path, strings.NewReader(`{"cmd":["echo"]}`), spoofed)
		if resp.status != tc.status || !strings.Contains(resp.body, tc.content) {
			t.Fatalf("%s: want %d %q, got %+v", tc.path, tc.status, tc.content, resp)
		}
	}
}

func TestClusterAliasForwardingAndApplyInvalidation(t *testing.T) {
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/refuse" {
			w.Header().Set(headerMisdirected, "1")
			w.WriteHeader(http.StatusMisdirectedRequest)
			_, _ = io.WriteString(w, "app refused")
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			u := websocket.Upgrader{}
			ws, err := u.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			ws.SetReadDeadline(time.Now().Add(routingWait))
			ws.SetWriteDeadline(time.Now().Add(routingWait))
			if kind, payload, err := ws.ReadMessage(); err == nil {
				_ = ws.WriteMessage(kind, payload)
			}
			return
		}
		_, _ = fmt.Fprintf(w, "%s|%s|%s|%s", r.URL.RequestURI(), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Forwarded-For"), r.Header.Get(headerPlace))
	}))
	t.Cleanup(guest.Close)
	m, group := newRoutingPair(t, guest.Listener.Addr().String())
	sb := routingSandbox(t, m[0], m[0], "published", "app")
	mustRouteTest(t, m[0].st.CreatePublishRule(t.Context(), store.PublishRule{
		ID: "rule", Alias: "app", Port: 8123, SandboxID: sb.ID, UserID: routingUser,
	}))
	host := "app." + routingZone
	spoofed := http.Header{headerForwardedBy: {"first"}, headerClientAddr: {"203.0.113.8:1234"}, headerPlace: {"second"}, headerProxyPath: {"1"}}
	for _, member := range m {
		resp := routingRequest(t, member.pub.URL, host, "GET", "/index?query=%3F", nil, spoofed)
		if resp.status != 200 || !strings.HasPrefix(resp.body, "/index?query=%3F|http|127.0.0.1") || strings.Contains(resp.body, "203.0.113.8") || !strings.HasSuffix(resp.body, "|") {
			t.Fatalf("public alias at %s got %+v", member.name, resp)
		}
	}
	pathProxy := httptest.NewServer(http.HandlerFunc(m[1].srv.publicProxy.ServeHTTPPathBased))
	t.Cleanup(pathProxy.Close)
	pathResponse := routingRequest(t, pathProxy.URL, "localhost", "GET", "/app/index?query=%3F", nil, spoofed)
	if pathResponse.status != 200 || !strings.HasPrefix(pathResponse.body, "/index?query=%3F|http|127.0.0.1") {
		t.Fatalf("path-based alias = %+v", pathResponse)
	}
	ws := routingWS(t, m[1], host, "/socket", false)
	defer ws.Close()
	mustRouteTest(t, ws.WriteMessage(websocket.TextMessage, []byte("alias websocket")))
	_, got, err := ws.ReadMessage()
	mustRouteTest(t, err)
	if string(got) != "alias websocket" {
		t.Fatalf("alias websocket got %q", got)
	}
	mustRouteTest(t, ws.Close())

	before := m[0].hops.Load()
	resp := routingRequest(t, m[1].pub.URL, host, "GET", "/refuse", nil, nil)
	if resp.status != 421 || resp.body != "app refused" || resp.header.Get(headerMisdirected) != "" || group.barriers[1].Load() != 0 || m[0].hops.Load() != before+1 {
		t.Fatalf("app's 421 was retried or rewritten: %+v", resp)
	}
	removed := routingRequest(t, m[0].pub.URL, routingAPI, "DELETE", "/sandboxes/"+sb.ID+"/publish/8123", nil, nil)
	if removed.status != 204 {
		t.Fatalf("unpublish = %+v", removed)
	}
	before = m[0].hops.Load()
	resp = routingRequest(t, m[1].pub.URL, host, "GET", "/index", nil, nil)
	if resp.status != 404 || m[0].hops.Load() != before {
		t.Fatalf("replica still forwarded a now-unpublished alias: %+v", resp)
	}
}

func TestStandaloneDoesNotForwardForeignNodeColumn(t *testing.T) {
	srv, ts := setup(t)
	sb := createSandbox(t, ts, "standalone")
	// A standalone daemon uses its engine regardless of a legacy node value.
	mustRouteTest(t, srv.store.StampNode(t.Context(), "old-name"))
	resp := routingRequest(t, ts.URL, routingAPI, "POST", "/sandboxes/"+sb.ID+"/exec", strings.NewReader(`{"cmd":["echo"]}`), nil)
	if resp.status != 200 || !strings.Contains(resp.body, "mock output") {
		t.Fatalf("standalone exec = %+v", resp)
	}
}

func TestClusterSandboxListThermal(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	hot := routingSandbox(t, m[0], m[0], "thermal-local", "local")
	mustRouteTest(t, m[0].eng.EnsureHot(t.Context(), hot.EngineID))
	type state struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Thermal string `json:"thermal"`
	}
	list := func(member *routingMember, want ...state) time.Duration {
		t.Helper()
		start := time.Now()
		resp := routingRequest(t, member.pub.URL, routingAPI, "GET", "/sandboxes", nil, nil)
		elapsed := time.Since(start)
		if resp.status != http.StatusOK {
			t.Fatalf("list through %s: %+v", member.name, resp)
		}
		var rows []state
		mustRouteTest(t, json.Unmarshal([]byte(resp.body), &rows))
		if len(rows) != len(want) {
			t.Fatalf("list through %s: got %v, want %v", member.name, rows, want)
		}
		for _, entry := range want {
			if !slices.Contains(rows, entry) {
				t.Errorf("list through %s: missing %+v in %+v", member.name, entry, rows)
			}
		}
		return elapsed
	}
	local := state{"thermal-local", "running", "hot"}
	list(m[0], local)
	if got := m[1].hops.Load(); got != 0 {
		t.Errorf("local-only list made %d member requests", got)
	}

	warm := routingSandbox(t, m[0], m[1], "thermal-remote", "remote")
	mustRouteTest(t, m[1].eng.Pause(t.Context(), warm.EngineID))
	other := routingSandbox(t, m[0], m[1], "thermal-other", "other")
	mustRouteTest(t, m[1].eng.EnsureHot(t.Context(), other.EngineID))
	live := []state{local, {warm.ID, "running", "warm"}, {other.ID, "running", "hot"}}
	for i, member := range m {
		owner := m[1-i]
		before := owner.hops.Load()
		list(member, live...)
		if got := owner.hops.Load() - before; got != 1 {
			t.Errorf("list through %s made %d requests to %s, want one", member.name, got, owner.name)
		}
	}

	mustRouteTest(t, m[0].st.UpsertMember(t.Context(), m[1].record("v2.8.5", map[string]int{})))
	before := m[1].hops.Load()
	list(m[0], local, state{warm.ID, "running", ""}, state{other.ID, "running", ""})
	if got := m[1].hops.Load() - before; got != 0 {
		t.Errorf("list made %d thermal requests to a member that does not advertise thermal.query", got)
	}
	mustRouteTest(t, m[0].st.UpsertMember(t.Context(), m[1].record("v2.8.5", nil)))

	median := func(want ...state) time.Duration {
		var elapsed [9]time.Duration
		for i := range elapsed {
			elapsed[i] = list(m[0], want...)
		}
		slices.Sort(elapsed[:])
		return elapsed[len(elapsed)/2]
	}
	available := median(live...)
	mustRouteTest(t, m[0].st.SetMemberDown(t.Context(), m[1].name, true))
	before = m[1].hops.Load()
	noRPC := median(local, state{warm.ID, "unknown", ""}, state{other.ID, "unknown", ""})
	if got := m[1].hops.Load() - before; got != 0 {
		t.Errorf("list made %d requests to a member marked down", got)
	}
	t.Logf("loopback list median: %s with pooled thermal RPC, %s without RPC, delta %s", available, noRPC, available-noRPC)

	mustRouteTest(t, m[0].st.SetMemberDown(t.Context(), m[1].name, false))
	mustRouteTest(t, m[1].memberHTTP.Close())
	list(m[0], local, state{warm.ID, "running", ""}, state{other.ID, "running", ""})

	body := strings.NewReader(fmt.Sprintf(`[%q]`, hot.EngineID))
	resp := routingRequest(t, m[0].pub.URL, routingAPI, "POST", memberThermalPath, body, http.Header{
		headerForwardedBy: {m[1].name},
	})
	if resp.status != http.StatusNotFound {
		t.Errorf("public API exposed member thermal path: %+v", resp)
	}
}

func TestClusterSandboxInspectThermal(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	sb := routingSandbox(t, m[0], m[0], "inspect-thermal", "inspect")
	mustRouteTest(t, m[0].eng.Pause(t.Context(), sb.EngineID))
	for _, member := range m {
		resp := routingRequest(t, member.pub.URL, routingAPI, "GET", "/sandboxes/"+sb.Name, nil, nil)
		if resp.status != http.StatusOK || !strings.Contains(resp.body, `"thermal":"warm"`) {
			t.Errorf("inspect through %s: %+v, want thermal warm", member.name, resp)
		}
	}
	mustRouteTest(t, m[0].st.RemoveMember(t.Context(), m[1].name))
	resp := routingRequest(t, m[0].pub.URL, routingAPI, "GET", "/sandboxes/"+sb.Name, nil, nil)
	if resp.status != http.StatusOK || strings.Contains(resp.body, `"thermal"`) {
		t.Errorf("single-member inspect changed shape: %+v", resp)
	}
}

func TestClusterGrantFollowsSandboxOwner(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	m[0].eng.GuestFeatureErr = errors.New("guest capability check ran on the ingress")
	sb := routingSandbox(t, m[1], m[1], "grant-target", "live")
	mustRouteTest(t, m[1].st.PutSandboxCA(t.Context(), store.SandboxCA{SandboxID: sb.ID, UserID: routingUser, KeyEnc: []byte("test")}))
	secret := routingRequest(t, m[0].pub.URL, routingAPI, "POST", "/secrets", strings.NewReader(`{"name":"APP_TOKEN","value":"test-token"}`), nil)
	if secret.status != 201 {
		t.Fatalf("set secret = %+v", secret)
	}
	resp := routingRequest(t, m[0].pub.URL, routingAPI, "POST", "/secrets/APP_TOKEN/grants",
		io.NopCloser(strings.NewReader(`{"sandbox":"live","hosts":["api.example.com"]}`)),
		http.Header{headerGrantSandbox: {"spoofed"}})
	if resp.status != 201 {
		t.Fatalf("create grant on the sandbox's owner = %+v", resp)
	}
	var grant grantJSON
	mustRouteTest(t, json.Unmarshal([]byte(resp.body), &grant))
	if grant.SandboxID != sb.ID || grant.Secret != "APP_TOKEN" || len(grant.Hosts) != 1 || grant.Hosts[0] != "api.example.com" {
		t.Fatalf("wrong grant created: %+v", grant)
	}
}

func TestClusterRoutedVolumeDoesNotActWhenOwnerUnavailable(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	path := filepath.Join(t.TempDir(), "owner-volume.ext4")
	mustRouteTest(t, os.WriteFile(path, []byte("owner disk contents"), 0600))
	mustRouteTest(t, m[1].st.CreatePersistentVolume(t.Context(), store.PersistentVolume{
		ID: "volume", UserID: routingUser, Node: m[1].name, Name: "workspace",
		FilePath: path, Status: "ready", SizeMB: 16,
	}))
	mustRouteTest(t, m[0].st.SetMemberDown(t.Context(), m[1].name, true))
	resp := routingRequest(t, m[0].pub.URL, routingAPI, "DELETE", "/volumes/workspace", nil, nil)
	if resp.status != 503 || !strings.Contains(resp.body, `"code":"node_unavailable"`) || resp.header.Get("Retry-After") == "" {
		t.Fatalf("delete while owner is down = %+v", resp)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("delete while owner was down changed its disk: %v", err)
	}
	mustRouteTest(t, m[0].st.SetMemberDown(t.Context(), m[1].name, false))
	warm := routingRequest(t, m[0].pub.URL, routingAPI, "GET", "/volumes/workspace", nil, nil)
	if warm.status != 200 {
		t.Fatalf("initial lookup through live owner = %+v", warm)
	}
	mustRouteTest(t, m[0].st.RemoveMember(t.Context(), m[1].name))
	resp = routingRequest(t, m[0].pub.URL, routingAPI, "DELETE", "/volumes/workspace", nil, nil)
	if resp.status != 503 || !strings.Contains(resp.body, `"code":"node_unavailable"`) {
		t.Fatalf("used a pooled connection to a removed member: %+v", resp)
	}
	mustRouteTest(t, m[0].st.UpsertMember(t.Context(), store.Member{
		Name: m[1].name, Address: m[1].mux.Listener(transport.ALPNHTTP).Addr().String(), Role: "member",
	}))
	resp = routingRequest(t, m[0].pub.URL, routingAPI, "DELETE", "/volumes/workspace", nil, nil)
	if resp.status != 200 {
		t.Fatalf("delete through a live owner = %+v", resp)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner's disk was not removed: %v", err)
	}
}

func TestClusterRemovedSandboxOwnerReadsUnknownAndTombstones(t *testing.T) {
	m, _ := newRoutingPair(t, "")
	sb := routingSandbox(t, m[0], m[1], "lost", "lost")
	mustRouteTest(t, m[0].st.RemoveMember(t.Context(), m[1].name))
	path := "/sandboxes/" + sb.ID
	for _, lookup := range []string{path, "/sandboxes"} {
		got := routingRequest(t, m[0].pub.URL, routingAPI, "GET", lookup, nil, nil)
		if got.status != http.StatusOK || !strings.Contains(got.body, `"status":"unknown"`) {
			t.Fatalf("GET %s for a removed owner: %+v", lookup, got)
		}
	}
	got := routingRequest(t, m[0].pub.URL, routingAPI, "DELETE", path, nil, nil)
	if got.status != http.StatusOK {
		t.Fatalf("destroy for a removed owner: %+v", got)
	}
	tombstones, err := m[0].st.ListNodeSandboxTombstones(t.Context(), m[1].name)
	if err != nil || len(tombstones) != 1 || tombstones[0].ID != sb.ID {
		t.Fatalf("lost sandbox was not tombstoned: %+v, %v", tombstones, err)
	}
}
