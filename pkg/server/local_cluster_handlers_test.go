package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type statusClusterAdmin struct{ LocalClusterAdmin }

func (statusClusterAdmin) List(context.Context) ([]cluster.MemberStatus, error) {
	return []cluster.MemberStatus{{Member: store.Member{Name: "first", Role: "member"}, Suffrage: "voter"}}, nil
}

func (statusClusterAdmin) CreateToken(context.Context, string, time.Duration) (string, error) {
	return "", &store.ClusterUpgradePending{Type: "join_token.create", Version: 2, Cause: errors.New("first still supports version 1")}
}

func TestLocalClusterRequiresRootUnixAndRestrictsWitness(t *testing.T) {
	admin := statusClusterAdmin{}
	srv := New(nil, nil, t.TempDir(), WithLocalClusterAdmin(admin))
	defer srv.Close()
	witness := WitnessControl(admin)
	for _, h := range []struct {
		name string
		api  http.Handler
	}{
		{"member", srv}, {"witness", witness},
	} {
		t.Run(h.name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				addr net.Addr
				uid  uint32
				want int
			}{
				{"unix root", &net.UnixAddr{Net: "unix"}, 0, http.StatusOK},
				{"unix non-root", &net.UnixAddr{Net: "unix"}, 1000, http.StatusNotFound},
				{"TCP", &net.TCPAddr{}, 0, http.StatusNotFound},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r := httpClusterRequest(http.MethodGet, "/_local/cluster", "", tc.addr, tc.uid)
					w := httptest.NewRecorder()
					h.api.ServeHTTP(w, r)
					decodeLocalAdmin(t, w, tc.want, nil)
					if tc.want == http.StatusOK && (!strings.Contains(w.Body.String(), `"first"`) || w.Header().Get("Cache-Control") != "no-store") {
						t.Fatalf("cluster status did not return the private member list: %s", w.Body)
					}
				})
			}
		})
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/_local/cluster?op=token", http.StatusNotFound},
		{http.MethodPost, "/_local/cluster?op=remove&name=first", http.StatusNotFound},
		{http.MethodGet, "/_local/users", http.StatusNotFound},
		{http.MethodGet, "/sandboxes", http.StatusNotFound},
		{http.MethodGet, "/health", http.StatusOK},
	} {
		w := httptest.NewRecorder()
		witness.ServeHTTP(w, httpClusterRequest(tc.method, tc.path, "", &net.UnixAddr{Net: "unix"}, 0))
		decodeLocalAdmin(t, w, tc.want, nil)
	}
	w := serveRootAdmin(srv, http.MethodPost, "/_local/cluster?op=token", `{"role":"member","ttl":3600000000000}`)
	decodeLocalAdmin(t, w, http.StatusServiceUnavailable, nil)
	if got := jsonBody(t, w)["code"]; got != "cluster_upgrade_pending" {
		t.Fatalf("join token upgrade error code = %q", got)
	}
}

func httpClusterRequest(method, path, body string, addr net.Addr, uid uint32) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, addr)
	ctx = context.WithValue(ctx, unixPeerUIDKey{}, uid)
	return r.WithContext(ctx)
}
