package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/sahil-shubham/bhatti/pkg/store"
)

func serveRootAdmin(srv *Server, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, &net.UnixAddr{Net: "unix"})
	ctx = context.WithValue(ctx, unixPeerUIDKey{}, uint32(0))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r.WithContext(ctx))
	return w
}

func decodeLocalAdmin(t *testing.T, w *httptest.ResponseRecorder, status int, out any) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d: %s", w.Code, status, w.Body)
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLocalAdminRequiresRootUnix(t *testing.T) {
	srv, _ := setup(t)
	for _, tc := range []struct {
		name   string
		addr   net.Addr
		uid    any
		status int
	}{
		{"root Unix", &net.UnixAddr{Net: "unix"}, uint32(0), http.StatusOK},
		{"nonroot Unix", &net.UnixAddr{Net: "unix"}, uint32(1000), http.StatusNotFound},
		{"unknown Unix peer", &net.UnixAddr{Net: "unix"}, nil, http.StatusNotFound},
		{"TCP", &net.TCPAddr{}, uint32(0), http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://unix/_local/users", nil)
			ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, tc.addr)
			if tc.uid != nil {
				ctx = context.WithValue(ctx, unixPeerUIDKey{}, tc.uid)
			}
			if tc.status == http.StatusNotFound {
				r.Header.Set("Authorization", "Bearer "+testAPIKey)
				r.Header.Set("X-Peer-UID", "0")
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r.WithContext(ctx))
			decodeLocalAdmin(t, w, tc.status, nil)
			if tc.status == http.StatusNotFound && (w.Header().Get("Allow") != "" || jsonBody(t, w)["error"] != "not found") {
				t.Fatalf("private route leaked: %s, %v", w.Body, w.Header())
			}
		})
	}
	decodeLocalAdmin(t, serveAs(srv, "", http.MethodPost, "/_local/user-key"), http.StatusNotFound, nil)
}

func TestLocalAdminUnixPeerUID(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("peer credentials are unsupported on this OS")
	}
	// t.TempDir can exceed the Unix socket address limit on macOS.
	dir, err := os.MkdirTemp("/tmp", "bh-peer-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := (&net.Dialer{}).DialContext(t.Context(), "unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := ControlConnContext(t.Context(), conn)
	if uid, ok := ctx.Value(unixPeerUIDKey{}).(uint32); !ok || uid != uint32(os.Geteuid()) {
		t.Fatalf("accepted socket UID = %d (present: %t), want %d", uid, ok, os.Geteuid())
	}
}

func TestLocalAdminUserRoundTrip(t *testing.T) {
	srv, _ := setup(t)
	srv.StartEventRecorder()
	var created LocalUserCredential
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodPost, "/_local/users",
		`{"name":"alice / .","max_sandboxes":10,"max_cpus_per_sandbox":2,"max_memory_mb_per_sandbox":2048}`), http.StatusCreated, &created)
	if !strings.HasPrefix(created.ID, "usr_") || len(created.ID) != 12 || created.SubnetIndex != 2 ||
		!strings.HasPrefix(created.APIKey, "bht_") || len(created.APIKey) != 68 {
		t.Fatal("create did not return the expected user identity and one-time key")
	}
	decodeLocalAdmin(t, serveAs(srv, created.APIKey, http.MethodGet, "/images"), http.StatusOK, nil)
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodPost, "/_local/users", `{"name":"alice / ."}`), http.StatusConflict, nil)

	w := serveRootAdmin(srv, http.MethodGet, "/_local/users?counts=1", "")
	var list LocalUserList
	decodeLocalAdmin(t, w, http.StatusOK, &list)
	if strings.Contains(w.Body.String(), created.APIKey) || strings.Contains(w.Body.String(), sha256Hex(created.APIKey)) {
		t.Fatal("list revealed the new credential")
	}
	if len(list.Users) != 2 || len(list.SandboxCounts) != 2 {
		t.Fatalf("list = %+v", list)
	}
	var listed *store.User
	for i, u := range list.Users {
		if u.ID == created.ID {
			listed = &list.Users[i]
			if list.SandboxCounts[i] != 0 {
				t.Fatalf("new user has %d sandboxes", list.SandboxCounts[i])
			}
		}
	}
	if listed == nil || listed.Name != created.Name || listed.MaxSandboxes != 10 || listed.MaxCPUsPerSandbox != 2 ||
		listed.MaxMemoryMBPerSandbox != 2048 || listed.SubnetIndex != created.SubnetIndex {
		t.Fatalf("created user not listed with its assigned limits: %+v", listed)
	}

	name := url.QueryEscape(created.Name)
	var rotated LocalUserCredential
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodPost, "/_local/user-key?name="+name, ""), http.StatusOK, &rotated)
	decodeLocalAdmin(t, serveAs(srv, created.APIKey, http.MethodGet, "/images"), http.StatusUnauthorized, nil)
	decodeLocalAdmin(t, serveAs(srv, rotated.APIKey, http.MethodGet, "/images"), http.StatusOK, nil)
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodDelete, "/_local/users?name="+name, ""), http.StatusNoContent, nil)
	decodeLocalAdmin(t, serveAs(srv, rotated.APIKey, http.MethodGet, "/images"), http.StatusUnauthorized, nil)
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodPost, "/_local/user-key?name="+name, ""), http.StatusNotFound, nil)

	srv.events.Close() // Wait for the final audit batch without a wall-clock sleep.
	events, err := srv.store.QueryEvents(t.Context(), store.EventFilter{UserID: created.ID})
	if err != nil {
		t.Fatal(err)
	}
	types := make(map[string]bool, len(events))
	for _, e := range events {
		types[e.Type] = true
		if e.Meta["name"] != created.Name {
			t.Errorf("audit event %q has the wrong user name: %v", e.Type, e.Meta)
		}
	}
	if len(events) != 3 || !types["user.created"] || !types["user.key_rotated"] || !types["user.deleted"] {
		t.Fatalf("missing user audit events: %v", events)
	}
}

func TestLocalAdminConcurrentSubnets(t *testing.T) {
	srv, _ := setup(t)
	const n = 20
	var responses [n]*httptest.ResponseRecorder
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range responses {
		wg.Go(func() {
			<-start
			responses[i] = serveRootAdmin(srv, http.MethodPost, "/_local/users", fmt.Sprintf(`{"name":"user-%d"}`, i))
		})
	}
	close(start)
	wg.Wait()

	var list LocalUserList
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodGet, "/_local/users", ""), http.StatusOK, &list)
	if len(list.Users) != n+1 {
		t.Errorf("listed %d users, want %d", len(list.Users), n+1)
	}
	indexes := make(map[int]string, len(list.Users))
	for _, u := range list.Users {
		if previous, exists := indexes[u.SubnetIndex]; exists {
			t.Errorf("%s and %s both received subnet %d", previous, u.Name, u.SubnetIndex)
		}
		indexes[u.SubnetIndex] = u.Name
	}
	for _, response := range responses {
		decodeLocalAdmin(t, response, http.StatusCreated, nil)
	}
}

func TestLocalAdminImageSharing(t *testing.T) {
	srv, _ := setup(t)
	if err := srv.store.CreateImage(t.Context(), store.ImageRecord{ID: "img_owned", Name: "owned", UserID: "usr_test"}); err != nil {
		t.Fatal(err)
	}
	var user LocalUserCredential
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodPost, "/_local/users", `{"name":"other"}`), http.StatusCreated, &user)
	decodeLocalAdmin(t, serveAs(srv, user.APIKey, http.MethodGet, "/images/owned"), http.StatusNotFound, nil)

	const shares = "/_local/image-shares"
	const grant = `{"name":"owned","users":["other"]}`
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodPost, shares, grant), http.StatusNoContent, nil)
	decodeLocalAdmin(t, serveAs(srv, user.APIKey, http.MethodGet, "/images/owned"), http.StatusOK, nil)
	var names []string
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodGet, shares+"?name=owned", ""), http.StatusOK, &names)
	if len(names) != 1 || names[0] != "other" {
		t.Fatalf("shared user names = %v, want [other]", names)
	}
	decodeLocalAdmin(t, serveRootAdmin(srv, http.MethodDelete, shares, grant), http.StatusNoContent, nil)
	decodeLocalAdmin(t, serveAs(srv, user.APIKey, http.MethodGet, "/images/owned"), http.StatusNotFound, nil)
}
