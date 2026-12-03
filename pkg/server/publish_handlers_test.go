package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/store"
)

// ==========================================================================
// Publish / Unpublish
// ==========================================================================

func TestPublishHTTP(t *testing.T) {
	_, ts := setup(t)
	sb := createSandbox(t, ts, uniqueName(t, "pub"))

	resp := doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
		"port":  3000,
		"alias": "test-app",
	})
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201, got %d: %s", resp.StatusCode, body)
	}
	var result map[string]interface{}
	decodeJSON(t, resp, &result)
	if result["alias"] != "test-app" {
		t.Errorf("alias: %v", result["alias"])
	}
	if result["port"].(float64) != 3000 {
		t.Errorf("port: %v", result["port"])
	}
}

func TestPublishAutoAlias(t *testing.T) {
	_, ts := setup(t)
	sb := createSandbox(t, ts, uniqueName(t, "pub"))

	resp := doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
		"port": 3000,
	})
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201, got %d: %s", resp.StatusCode, body)
	}
	var result map[string]interface{}
	decodeJSON(t, resp, &result)
	if result["alias"] == nil || result["alias"] == "" {
		t.Fatal("expected auto-generated alias")
	}
}

func TestPublishDuplicateAlias(t *testing.T) {
	_, ts := setup(t)
	sb1 := createSandbox(t, ts, uniqueName(t, "pub1"))
	sb2 := createSandbox(t, ts, uniqueName(t, "pub2"))

	doReq(t, ts, "POST", "/sandboxes/"+sb1.ID+"/publish", map[string]interface{}{
		"port": 3000, "alias": "dup-alias",
	})
	resp := doReq(t, ts, "POST", "/sandboxes/"+sb2.ID+"/publish", map[string]interface{}{
		"port": 3000, "alias": "dup-alias",
	})
	defer resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("expected 409, got %d", resp.StatusCode)
	}
}

func TestPublishDuplicatePort(t *testing.T) {
	_, ts := setup(t)
	sb := createSandbox(t, ts, uniqueName(t, "pub"))

	resp1 := doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
		"port": 3000, "alias": "first",
	})
	var rule1 map[string]interface{}
	decodeJSON(t, resp1, &rule1)

	// Duplicate port on same sandbox — idempotent, returns existing rule
	resp := doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
		"port": 3000, "alias": "second",
	})
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 (idempotent), got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Bhatti-Existing") != "true" {
		t.Error("missing X-Bhatti-Existing header")
	}
	var rule2 map[string]interface{}
	decodeJSON(t, resp, &rule2)
	if rule2["alias"] != "first" {
		t.Errorf("expected original alias 'first', got %v", rule2["alias"])
	}
}

func TestUnpublishHTTP(t *testing.T) {
	_, ts := setup(t)
	sb := createSandbox(t, ts, uniqueName(t, "pub"))

	doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
		"port": 3000, "alias": "to-delete",
	})
	resp := doReq(t, ts, "DELETE", "/sandboxes/"+sb.ID+"/publish/3000", nil)
	defer resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("expected 204, got %d", resp.StatusCode)
	}
}

func TestListPublishHTTP(t *testing.T) {
	_, ts := setup(t)
	sb := createSandbox(t, ts, uniqueName(t, "pub"))

	doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{"port": 3000, "alias": "a1"})
	doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{"port": 3001, "alias": "a2"})

	resp := doReq(t, ts, "GET", "/sandboxes/"+sb.ID+"/publish", nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var rules []map[string]interface{}
	decodeJSON(t, resp, &rules)
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(rules))
	}
}

func TestDestroyCleanupPublish(t *testing.T) {
	srv, ts := setup(t)
	sb := createSandbox(t, ts, uniqueName(t, "pub"))

	doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{"port": 3000, "alias": "cleanup"})

	// Destroy (bypass cleanup registered by createSandbox)
	resp := doReq(t, ts, "DELETE", "/sandboxes/"+sb.ID, nil)
	resp.Body.Close()

	rules, _ := srv.store.ListPublishRules(t.Context(), sb.ID)
	if len(rules) != 0 {
		t.Fatalf("expected 0 rules after destroy, got %d", len(rules))
	}
}

func TestAliasValidation(t *testing.T) {
	_, ts := setup(t)
	sb := createSandbox(t, ts, uniqueName(t, "pub"))

	tests := []struct {
		alias string
		want  int
	}{
		{"UPPERCASE", 400},
		{"-leading-dash", 400},
		{"has spaces", 400},
		{"api", 400}, // reserved
		{"www", 400}, // reserved
		{"valid-alias", 201},
	}

	for _, tt := range tests {
		resp := doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
			"port": 3000 + len(tt.alias), "alias": tt.alias,
		})
		resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("alias %q: got %d, want %d", tt.alias, resp.StatusCode, tt.want)
		}
	}
}

func TestPublishNonexistentSandbox(t *testing.T) {
	_, ts := setup(t)
	resp := doReq(t, ts, "POST", "/sandboxes/nonexistent/publish", map[string]interface{}{
		"port": 3000, "alias": "nope",
	})
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
}

// ==========================================================================
// Phase 2: Domain Mode — Host-Based Routing
// ==========================================================================

func setupDomainMode(t *testing.T, domains ...Domain) (*Server, *httptest.Server) {
	t.Helper()
	if len(domains) == 0 {
		domains = []Domain{{APIHost: "api.test.sh", ProxyZone: "test.sh"}}
	}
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
	srv := New(eng, st, dir, WithDomains(domains...))
	pub := NewPublicProxyHandler(eng, st, srv.ResumeSem(),
		func(engineID string) { srv.TouchActivity(engineID) },
		func(ctx context.Context, engineID string) error { return srv.EnsureHot(ctx, engineID) },
	)
	srv.SetPublicProxy(pub)

	ts := httptest.NewServer(srv)
	t.Cleanup(func() { srv.Close(); ts.Close(); st.Close() })
	return srv, ts
}

func doReqWithHost(t *testing.T, ts *httptest.Server, method, host, path string, auth bool) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, nil)
	req.Host = host
	if auth {
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
	}
	// Don't follow redirects
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestHostBasedRouting(t *testing.T) {
	srv, ts := setupDomainMode(t)

	// Create a sandbox and publish it
	sb := createSandbox(t, ts, uniqueName(t, "domain"))
	resp := doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
		"port": 8080, "alias": "my-app",
	})
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("publish: %d", resp.StatusCode)
	}
	_ = srv // used for setup

	// Request with proxy zone host should hit public proxy, NOT demand auth.
	// The mock engine's Tunnel returns a pipe that blocks, so use a short
	// client timeout. We only care about routing: status != 401.
	shortClient := &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req.Host = "my-app.test.sh"
	proxyResp, err := shortClient.Do(req)
	if err != nil {
		// Timeout is expected (mock pipe blocks). That proves routing
		// reached the proxy (not auth). If it hit auth, we'd get 401 instantly.
		t.Logf("proxy request timed out as expected (mock pipe): %v", err)
	} else {
		proxyResp.Body.Close()
		if proxyResp.StatusCode == 401 {
			t.Fatal("proxy zone request should NOT require auth")
		}
		t.Logf("proxy zone routed correctly, status=%d", proxyResp.StatusCode)
	}
}

func TestAPIHostRouting(t *testing.T) {
	_, ts := setupDomainMode(t)

	// Request with API host goes through auth
	resp := doReqWithHost(t, ts, "GET", "api.test.sh", "/health", false)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("health on api host: expected 200, got %d", resp.StatusCode)
	}

	// Authenticated request to API host works
	resp = doReqWithHost(t, ts, "GET", "api.test.sh", "/sandboxes", true)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("sandboxes on api host: expected 200, got %d", resp.StatusCode)
	}
}

// Two names on one daemon: each API host is the API, aliases resolve under
// every zone (the longest one when zones nest), and URLs in API answers use
// the name the request came in on.
func TestDomainsRouteEachNameAndAnswerWithItsOwn(t *testing.T) {
	srv, ts := setupDomainMode(t,
		Domain{APIHost: "api.test.sh", ProxyZone: "test.sh"},
		Domain{APIHost: "api.other.dev", ProxyZone: "other.dev"},
		Domain{APIHost: "api.edge.test.sh", ProxyZone: "edge.test.sh"},
	)
	for host, want := range map[string]int{"api.other.dev": 401, "api.test.sh": 401, "nope.example.com": 404} {
		resp := doReqWithHost(t, ts, "GET", host, "/sandboxes", false)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET /sandboxes on %s without a key: %d, want %d", host, resp.StatusCode, want)
		}
	}
	for host, want := range map[string]string{"app.other.dev": "app", "app.test.sh": "app", "app.edge.test.sh": "app", "a.b.test.sh": "a.b"} {
		if got, ok := srv.aliasFor(host); !ok || got != want {
			t.Errorf("aliasFor(%s) = %q, %v; want %q", host, got, ok, want)
		}
	}
	if _, ok := srv.aliasFor("other.dev"); ok {
		t.Error("a zone's own name is not an alias")
	}

	sb := createSandbox(t, ts, uniqueName(t, "domains"))
	req, _ := http.NewRequest("POST", ts.URL+"/sandboxes/"+sb.ID+"/publish", strings.NewReader(`{"port":8080,"alias":"two-names"}`))
	req.Host = "api.other.dev"
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := testHTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var published struct{ URL string }
	decodeJSON(t, resp, &published)
	if published.URL != "https://two-names.other.dev" {
		t.Errorf("publish via api.other.dev answered %q", published.URL)
	}
	resp = doReqWithHost(t, ts, "GET", "api.test.sh", "/sandboxes", true)
	var list []struct {
		ID   string
		URLs []string
	}
	decodeJSON(t, resp, &list)
	found := false
	for _, s := range list {
		if s.ID != sb.ID {
			continue
		}
		found = true
		if len(s.URLs) != 1 || s.URLs[0] != "https://two-names.test.sh" {
			t.Errorf("list via api.test.sh answered %v", s.URLs)
		}
	}
	if !found {
		t.Errorf("list via api.test.sh lacks %s", sb.ID)
	}
}

func TestUnknownHostReturns404(t *testing.T) {
	_, ts := setupDomainMode(t)

	resp := doReqWithHost(t, ts, "GET", "evil.example.com", "/", false)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("unknown host: expected 404, got %d", resp.StatusCode)
	}
}

func TestLocalhostBypassesDomainCheck(t *testing.T) {
	_, ts := setupDomainMode(t)

	// localhost should pass through to normal auth flow (for internal API)
	resp := doReqWithHost(t, ts, "GET", "localhost", "/health", false)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("localhost health: expected 200, got %d", resp.StatusCode)
	}
}

// TestUnixSocketBypassesDomainRouting: in domain mode the local CLI talks over
// the unix control socket with Host "unix". That must reach the API (auth), not
// the Host router's "unknown host" 404 — otherwise the on-box CLI is dead the
// moment a domain is configured.
func TestUnixSocketBypassesDomainRouting(t *testing.T) {
	srv, _ := setupDomainMode(t)
	dir, err := os.MkdirTemp("/tmp", "bs") // AF_UNIX path cap (104 B on macOS) rules out t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })

	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	req, _ := http.NewRequest("GET", "http://unix/sandboxes", nil)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /sandboxes over unix socket in domain mode: got %d, want 200", resp.StatusCode)
	}
}

func TestHostPolicyAllowsAPIHost(t *testing.T) {
	srv, _ := setupDomainMode(t)
	if err := srv.HostPolicy(context.Background(), "api.test.sh"); err != nil {
		t.Fatalf("HostPolicy should allow API host: %v", err)
	}
}

func TestHostPolicyAllowsPublishedAlias(t *testing.T) {
	srv, ts := setupDomainMode(t)
	sb := createSandbox(t, ts, uniqueName(t, "hp"))
	resp := doReq(t, ts, "POST", "/sandboxes/"+sb.ID+"/publish", map[string]interface{}{
		"port": 3000, "alias": "hp-test",
	})
	resp.Body.Close()

	if err := srv.HostPolicy(context.Background(), "hp-test.test.sh"); err != nil {
		t.Fatalf("HostPolicy should allow published alias: %v", err)
	}
}

func TestHostPolicyRejectsUnknown(t *testing.T) {
	srv, _ := setupDomainMode(t)
	if err := srv.HostPolicy(context.Background(), "nonexistent.test.sh"); err == nil {
		t.Fatal("HostPolicy should reject unknown alias")
	}
	if err := srv.HostPolicy(context.Background(), "evil.example.com"); err == nil {
		t.Fatal("HostPolicy should reject unknown host")
	}
}
