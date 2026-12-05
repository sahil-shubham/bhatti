package transport_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
)

const testTimeout = 2 * time.Second

var protocols = []string{transport.ALPNRaft, transport.ALPNRPC, transport.ALPNHTTP}

type credentials struct {
	ca, cert, key []byte
}

func newCA(t *testing.T, name string) *transport.CA {
	t.Helper()
	ca, err := transport.NewCA(name)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func nodeCredentials(t *testing.T, ca *transport.CA, name string) credentials {
	t.Helper()
	root, _, err := ca.PEM()
	if err != nil {
		t.Fatal(err)
	}
	key, csr, err := transport.NewNodeKey(name)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Sign(csr, name, "member", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return credentials{ca: root, cert: cert, key: key}
}

func listen(t *testing.T, creds credentials, member func(string) bool) transport.Mux {
	t.Helper()
	m, err := transport.Listen(transport.Config{
		Listen: "127.0.0.1:0", CAPEM: creds.ca, CertPEM: creds.cert, KeyPEM: creds.key, IsMember: member,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

func addr(m transport.Mux) string { return m.Listener(transport.ALPNRaft).Addr().String() }

func testMembers(name string) bool { return name == "alice" || name == "bob" }

func mustConn(t *testing.T) func(net.Conn, error) net.Conn {
	t.Helper()
	return func(c net.Conn, err error) net.Conn {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
}

func exchange(t *testing.T, listener net.Listener, client net.Conn, alpn string, clientName string) {
	t.Helper()
	type accepted struct {
		conn net.Conn
		err  error
	}
	var result = make(chan accepted)
	ctx := testContext(t)
	go func() {
		conn, err := listener.Accept()
		select {
		case result <- accepted{conn, err}:
		case <-ctx.Done():
			if conn != nil {
				conn.Close()
			}
		}
	}()
	var server net.Conn
	select {
	case v := <-result:
		if v.err != nil {
			t.Fatal(v.err)
		}
		server = v.conn
	case <-ctx.Done():
		t.Fatalf("accept %q: %v", alpn, ctx.Err())
	}
	defer server.Close()
	cs := server.(*tls.Conn).ConnectionState()
	if cs.NegotiatedProtocol != alpn || cs.Version != tls.VersionTLS13 {
		t.Fatalf("accepted ALPN %q and TLS version %x, want %q and TLS 1.3", cs.NegotiatedProtocol, cs.Version, alpn)
	}
	if clientName == "" {
		if len(cs.PeerCertificates) != 0 {
			t.Fatal("join connection presented a client certificate")
		}
	} else if len(cs.PeerCertificates) == 0 || cs.PeerCertificates[0].Subject.CommonName != clientName {
		t.Fatalf("server did not authenticate %q", clientName)
	}
	deadline, _ := ctx.Deadline()
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := server.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]net.Conn{{client, server}, {server, client}} {
		if _, err := pair[0].Write([]byte("bhatti")); err != nil {
			t.Fatal(err)
		}
		var got [6]byte
		if _, err := io.ReadFull(pair[1], got[:]); err != nil || string(got[:]) != "bhatti" {
			t.Fatalf("read payload = %q, %v", got, err)
		}
	}
}

// A TLS 1.3 client can complete its local handshake before the server has
// checked the client certificate. Read to observe the server's alert.
func requireRejected(t *testing.T, conn net.Conn, err error) {
	t.Helper()
	if err == nil {
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
			t.Fatal(err)
		}
		var data [1]byte
		_, err = conn.Read(data[:])
	}
	var ne net.Error
	if err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("want authentication failure, got %v", err)
	}
}

func TestMemberHandshakes(t *testing.T) {
	ca := newCA(t, "test")
	// Matching issuer names ensure the wrong-CA client actually sends its
	// certificate instead of declining the server's CertificateRequest.
	wrongCA := newCA(t, "test")
	aliceCreds := nodeCredentials(t, ca, "alice")
	alice := listen(t, aliceCreds, testMembers)
	bob := listen(t, nodeCredentials(t, ca, "bob"), testMembers)
	outsider := listen(t, nodeCredentials(t, ca, "outsider"), func(string) bool { return true })
	untrusted := nodeCredentials(t, wrongCA, "bob")
	wrongServer := listen(t, untrusted, testMembers)
	wrongClient := listen(t, credentials{ca: aliceCreds.ca, cert: untrusted.cert, key: untrusted.key}, testMembers)
	for _, alpn := range protocols {
		t.Run(alpn, func(t *testing.T) {
			ctx := testContext(t)
			exchange(t, alice.Listener(alpn), mustConn(t)(bob.Dial(ctx, addr(alice), alpn)), alpn, "bob")
			exchange(t, bob.Listener(alpn), mustConn(t)(alice.Dial(ctx, addr(bob), alpn)), alpn, "alice")

			c, err := outsider.Dial(ctx, addr(alice), alpn)
			requireRejected(t, c, err)
			if c, err := alice.Dial(ctx, addr(outsider), alpn); err == nil || !strings.Contains(err.Error(), `peer "outsider"`) {
				if c != nil {
					c.Close()
				}
				t.Fatalf("outbound dial must reject an unlisted server: %v", err)
			}
			c, err = wrongClient.Dial(ctx, addr(alice), alpn)
			requireRejected(t, c, err)
			if c, err := alice.Dial(ctx, addr(wrongServer), alpn); err == nil || !strings.Contains(err.Error(), "unknown authority") {
				if c != nil {
					c.Close()
				}
				t.Fatalf("outbound dial must reject a server on a different CA: %v", err)
			}
		})
	}
}

func TestJoinHandshakes(t *testing.T) {
	ca := newCA(t, "join")
	// The joining client cannot rely on either the membership callback or
	// a preinstalled root: only the fingerprint comes from the token.
	server := listen(t, nodeCredentials(t, ca, "alice"), nil)
	ctx := testContext(t)
	conn := mustConn(t)(transport.DialJoin(ctx, addr(server), ca.Fingerprint()))
	exchange(t, server.Listener(transport.ALPNJoin), conn, transport.ALPNJoin, "")
	conn, err := transport.DialJoin(ctx, addr(server), newCA(t, "wrong").Fingerprint())
	requireRejected(t, conn, err)

	for _, tc := range []struct {
		name  string
		alpns []string
		max   uint16
	}{
		{"no client certificate", []string{transport.ALPNRaft}, tls.VersionTLS13},
		{"no fallback from member to join", []string{transport.ALPNJoin, transport.ALPNRaft}, tls.VersionTLS13},
		{"unknown ALPN", []string{"unrecognized"}, tls.VersionTLS13},
		{"missing ALPN", nil, tls.VersionTLS13},
		{"TLS 1.2", []string{transport.ALPNJoin}, tls.VersionTLS12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialer := tls.Dialer{Config: &tls.Config{
				InsecureSkipVerify: true, NextProtos: tc.alpns, MaxVersion: tc.max,
			}}
			c, err := dialer.DialContext(testContext(t), "tcp", addr(server))
			requireRejected(t, c, err)
		})
	}
}

func TestJoinRequiresChainToPinnedRoot(t *testing.T) {
	ca, rogue := newCA(t, "trusted"), newCA(t, "rogue")
	creds := nodeCredentials(t, rogue, "alice")
	rootPEM, _, err := ca.PEM()
	if err != nil {
		t.Fatal(err)
	}
	// Just sending a copy of the public pinned root cannot authenticate a leaf.
	cert, err := tls.X509KeyPair(append(creds.cert, rootPEM...), creds.key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert}, NextProtos: []string{transport.ALPNJoin}, MinVersion: tls.VersionTLS13,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx := testContext(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			_ = conn.(*tls.Conn).HandshakeContext(ctx)
		}
	}()
	conn, err := transport.DialJoin(ctx, listener.Addr().String(), ca.Fingerprint())
	if err == nil || !strings.Contains(err.Error(), "unknown authority") {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("expected leaf chain verification error, got %v", err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestMemberRevocationAndIdentityInstallation(t *testing.T) {
	ca := newCA(t, "members")
	var bobAllowed atomic.Bool
	bobAllowed.Store(true)
	member := func(name string) bool { return name == "alice" || (name == "bob" && bobAllowed.Load()) }
	alice := listen(t, nodeCredentials(t, ca, "alice"), member)
	bob := listen(t, credentials{}, nil)
	ctx := testContext(t)
	c, err := bob.Dial(ctx, addr(alice), transport.ALPNRPC)
	requireRejected(t, c, err)
	c, err = transport.DialJoin(ctx, addr(bob), ca.Fingerprint())
	requireRejected(t, c, err)

	bobAddr := addr(bob)
	creds := nodeCredentials(t, ca, "bob")
	if err := transport.SetIdentity(bob, creds.ca, creds.cert, creds.key, testMembers); err != nil {
		t.Fatal(err)
	}
	if err := transport.SetIdentity(bob, creds.ca, creds.cert, []byte("bad key"), nil); err == nil {
		t.Fatal("rotating to a malformed key succeeded")
	}
	exchange(t, bob.Listener(transport.ALPNRPC), mustConn(t)(alice.Dial(ctx, bobAddr, transport.ALPNRPC)), transport.ALPNRPC, "alice")
	exchange(t, alice.Listener(transport.ALPNRPC), mustConn(t)(bob.Dial(ctx, addr(alice), transport.ALPNRPC)), transport.ALPNRPC, "bob")

	bobAllowed.Store(false)
	c, err = bob.Dial(ctx, addr(alice), transport.ALPNRPC)
	requireRejected(t, c, err)
	c, err = alice.Dial(ctx, bobAddr, transport.ALPNRPC)
	requireRejected(t, c, err)

	renewed := nodeCredentials(t, ca, "bob")
	if err := transport.SetIdentity(bob, renewed.ca, renewed.cert, renewed.key, func(name string) bool { return name == "bob" }); err != nil {
		t.Fatal(err)
	}
	bobAllowed.Store(true)
	c, err = alice.Dial(ctx, bobAddr, transport.ALPNRPC)
	requireRejected(t, c, err)
	// A new connection must present the renewed certificate, not the one
	// cached when the listener was created or when the first identity arrived.
	joined := mustConn(t)(transport.DialJoin(ctx, bobAddr, ca.Fingerprint()))
	if got := joined.(*tls.Conn).ConnectionState().PeerCertificates[0].Raw; !slices.Equal(got, certificate(t, renewed.cert).Raw) {
		t.Fatal("join handshake presented a stale node certificate")
	}
	exchange(t, bob.Listener(transport.ALPNJoin), joined, transport.ALPNJoin, "")
}

func TestSlowHandshakeDoesNotBlockAccept(t *testing.T) {
	ca := newCA(t, "slow")
	server := listen(t, nodeCredentials(t, ca, "alice"), testMembers)
	client := listen(t, nodeCredentials(t, ca, "bob"), testMembers)
	dialer := net.Dialer{}
	ctx := testContext(t)
	raw := mustConn(t)(dialer.DialContext(ctx, "tcp", addr(server)))
	requested := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	slow := tls.Client(raw, &tls.Config{
		InsecureSkipVerify: true, NextProtos: []string{transport.ALPNRaft}, MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			close(requested)
			<-release
			return &tls.Certificate{}, nil
		},
	})
	go func() { _ = slow.HandshakeContext(ctx) }()
	select {
	case <-requested:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	exchange(t, server.Listener(transport.ALPNRaft), mustConn(t)(client.Dial(ctx, addr(server), transport.ALPNRaft)), transport.ALPNRaft, "bob")
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Listener(transport.ALPNRaft).Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("accept after mux shutdown: %v", err)
	}
}

func TestStreamLayerRoundTrip(t *testing.T) {
	ca := newCA(t, "raft")
	creds := nodeCredentials(t, ca, "alice")
	alice, err := transport.Listen(transport.Config{
		Listen: "127.0.0.1:0", Advertise: "alice.example:7443", IsMember: testMembers,
		CAPEM: creds.ca, CertPEM: creds.cert, KeyPEM: creds.key,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	bob := listen(t, nodeCredentials(t, ca, "bob"), testMembers)
	a, b := transport.NewStreamLayer(alice), transport.NewStreamLayer(bob)
	if got := a.Addr().String(); got != "alice.example:7443" {
		t.Fatalf("raft advertised address = %q", got)
	}
	exchange(t, a, mustConn(t)(b.Dial(raft.ServerAddress(addr(alice)), testTimeout)), transport.ALPNRaft, "bob")
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("accept after raft listener shutdown: %v", err)
	}
	exchange(t, alice.Listener(transport.ALPNRPC), mustConn(t)(bob.Dial(testContext(t), addr(alice), transport.ALPNRPC)), transport.ALPNRPC, "bob")
}
