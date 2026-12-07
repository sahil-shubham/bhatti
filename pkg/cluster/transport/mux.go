// Package transport authenticates and multiplexes bhatti cluster connections.
package transport

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/httpstream"
)

const (
	ALPNRaft = "bhatti-raft"
	ALPNRPC  = "bhatti-rpc"
	ALPNHTTP = "http/1.1"
	ALPNJoin = "bhatti-join"

	handshakeTimeout     = 5 * time.Second
	maxPendingHandshakes = 128
)

var memberProtocols = []string{ALPNRaft, ALPNRPC, ALPNHTTP}

type Config struct {
	Listen, Advertise      string
	CAPEM, CertPEM, KeyPEM []byte
	// IsMember runs concurrently on incoming and outgoing handshakes. A nil
	// callback denies member traffic until the membership view is installed.
	IsMember func(nodeName string) bool
}

type Mux interface {
	// Listener returns nil for an unknown protocol. Closing a protocol
	// listener stops only that protocol.
	Listener(alpn string) net.Listener
	Dial(ctx context.Context, addr, alpn string) (net.Conn, error)
	Close() error
}

type mux struct {
	listener  net.Listener
	advertise string
	protocols map[string]*protocolListener
	identity  atomic.Pointer[identity]

	ctx    context.Context
	cancel context.CancelFunc
	stop   sync.Once
	err    error
	wg     sync.WaitGroup
}

type identity struct {
	memberServer *tls.Config
	joinServer   *tls.Config
	clients      map[string]*tls.Config
}

type protocolListener struct {
	mux      *mux
	closed   chan struct{}
	incoming chan net.Conn
	once     sync.Once
}

func Listen(cfg Config) (Mux, error) {
	if cfg.Advertise != "" {
		if _, _, err := net.SplitHostPort(cfg.Advertise); err != nil {
			return nil, fmt.Errorf("cluster advertise address: %w", err)
		}
	}
	id, err := newIdentity(cfg.CAPEM, cfg.CertPEM, cfg.KeyPEM, cfg.IsMember)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen for cluster connections: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &mux{listener: listener, advertise: cfg.Advertise, ctx: ctx, cancel: cancel}
	m.identity.Store(id)
	m.protocols = make(map[string]*protocolListener, len(memberProtocols)+1)
	for _, alpn := range memberProtocols {
		m.protocols[alpn] = m.newListener()
	}
	m.protocols[ALPNJoin] = m.newListener()
	m.wg.Go(m.accept)
	return m, nil
}

// SetIdentity atomically replaces the trust and identity used by subsequent
// handshakes. A joining node can start Listen without credentials and install
// its signed certificate without rebinding the port.
func SetIdentity(m Mux, caPEM, certPEM, keyPEM []byte, isMember func(string) bool) error {
	impl, ok := m.(*mux)
	if !ok {
		return errors.New("cannot set identity on a mux not created by transport.Listen")
	}
	id, err := newIdentity(caPEM, certPEM, keyPEM, isMember)
	if err != nil {
		return err
	}
	impl.identity.Store(id)
	return nil
}

func newIdentity(caPEM, certPEM, keyPEM []byte, isMember func(string) bool) (*identity, error) {
	var ca *x509.Certificate
	if len(caPEM) != 0 {
		var err error
		ca, err = parseRoot(caPEM)
		if err != nil {
			return nil, err
		}
	}
	if len(certPEM) == 0 && len(keyPEM) == 0 {
		return nil, nil
	}
	if ca == nil {
		return nil, errors.New("a node certificate requires the cluster CA")
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load cluster node identity: %w", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	memberServer := tls13(memberProtocols)
	memberServer.Certificates = []tls.Certificate{cert}
	memberServer.ClientCAs = roots
	memberServer.ClientAuth = tls.RequireAndVerifyClientCert
	memberServer.VerifyConnection = func(cs tls.ConnectionState) error {
		return verifyMember(cs.PeerCertificates[0], isMember)
	}

	joinServer := tls13([]string{ALPNJoin})
	// A joiner knows only the fingerprint, so it must receive the root DER
	// during TLS even though members already have that certificate locally.
	joinCert := cert
	if !slices.ContainsFunc(cert.Certificate, func(der []byte) bool { return slices.Equal(der, ca.Raw) }) {
		joinCert.Certificate = slices.Concat(cert.Certificate, [][]byte{ca.Raw})
	}
	joinServer.Certificates = []tls.Certificate{joinCert}

	clients := make(map[string]*tls.Config, len(memberProtocols))
	for _, alpn := range memberProtocols {
		client := tls13([]string{alpn})
		// The peer's identity is a name in the cluster membership view, not
		// the DNS name or IP address we dialed. Verify the chain explicitly.
		client.InsecureSkipVerify = true
		client.Certificates = memberServer.Certificates
		client.VerifyConnection = func(cs tls.ConnectionState) error {
			if err := verifyServerChain(cs.PeerCertificates, roots); err != nil {
				return err
			}
			return verifyMember(cs.PeerCertificates[0], isMember)
		}
		clients[alpn] = client
	}
	return &identity{memberServer: memberServer, joinServer: joinServer, clients: clients}, nil
}

func verifyMember(cert *x509.Certificate, isMember func(string) bool) error {
	if name := cert.Subject.CommonName; !cert.IsCA && name != "" && isMember != nil && isMember(name) {
		return nil
	}
	return fmt.Errorf("peer %q is not a cluster member", cert.Subject.CommonName)
}

func verifyServerChain(certs []*x509.Certificate, roots *x509.CertPool) error {
	if len(certs) == 0 || certs[0].IsCA {
		return errors.New("cluster server did not present a leaf certificate")
	}
	opts := x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if len(certs) > 1 {
		opts.Intermediates = x509.NewCertPool()
		for _, cert := range certs[1:] {
			opts.Intermediates.AddCert(cert)
		}
	}
	if _, err := certs[0].Verify(opts); err != nil {
		return fmt.Errorf("verify cluster server certificate: %w", err)
	}
	return nil
}

func tls13(alpns []string) *tls.Config {
	// Disallow resumption so every connection presents its current identity.
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		NextProtos: alpns, SessionTicketsDisabled: true,
	}
}

func (m *mux) Dial(ctx context.Context, addr, alpn string) (net.Conn, error) {
	if !slices.Contains(memberProtocols, alpn) {
		return nil, fmt.Errorf("unsupported cluster member protocol %q", alpn)
	}
	if err := m.ctx.Err(); err != nil {
		return nil, net.ErrClosed
	}
	id := m.identity.Load()
	if id == nil {
		return nil, errors.New("cluster node identity is not installed")
	}
	return dialTLS(ctx, addr, alpn, id.clients[alpn])
}

func DialJoin(ctx context.Context, addr, caFP string) (net.Conn, error) {
	fp, err := parseFingerprint(caFP)
	if err != nil {
		return nil, err
	}
	cfg := tls13([]string{ALPNJoin})
	cfg.InsecureSkipVerify = true // Verify the chain using only the pinned root.
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		for _, cert := range cs.PeerCertificates {
			if cert.IsCA && sha256.Sum256(cert.Raw) == fp {
				roots := x509.NewCertPool()
				roots.AddCert(cert)
				return verifyServerChain(cs.PeerCertificates, roots)
			}
		}
		return errors.New("cluster server did not present the pinned CA")
	}
	return dialTLS(ctx, addr, ALPNJoin, cfg)
}

func dialTLS(ctx context.Context, addr, alpn string, cfg *tls.Config) (net.Conn, error) {
	dialer := tls.Dialer{Config: cfg}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if conn.(*tls.Conn).ConnectionState().NegotiatedProtocol != alpn {
		conn.Close()
		return nil, fmt.Errorf("cluster server did not negotiate %q", alpn)
	}
	return conn, nil
}

func (m *mux) accept() {
	defer m.close()
	cfg := tls13(nil)
	cfg.GetConfigForClient = m.configForClient
	pending := make(chan struct{}, maxPendingHandshakes)
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			if m.ctx.Err() == nil {
				slog.Debug("cluster.transport.accept_failed", "error", err)
			}
			return
		}
		select {
		case pending <- struct{}{}:
			m.wg.Go(func() {
				defer func() { <-pending }()
				m.handshake(conn, cfg)
			})
		default:
			slog.Debug("cluster.transport.handshake_limit", "peer", conn.RemoteAddr())
			conn.Close()
		}
	}
}

func (m *mux) configForClient(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	id := m.identity.Load()
	if id == nil {
		return nil, errors.New("cluster node identity is not installed")
	}
	// Never fall back to unauthenticated join if the peer offers a member protocol.
	for _, alpn := range memberProtocols {
		if slices.Contains(hello.SupportedProtos, alpn) {
			if m.protocols[alpn].isClosed() {
				return nil, net.ErrClosed
			}
			return id.memberServer, nil
		}
	}
	if slices.Contains(hello.SupportedProtos, ALPNJoin) {
		if m.protocols[ALPNJoin].isClosed() {
			return nil, net.ErrClosed
		}
		return id.joinServer, nil
	}
	return nil, errors.New("no supported cluster ALPN offered")
}

func (m *mux) handshake(raw net.Conn, cfg *tls.Config) {
	ctx, cancel := context.WithTimeout(m.ctx, handshakeTimeout)
	defer cancel()
	conn := tls.Server(httpstream.ServerConn(raw), cfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		slog.Debug("cluster.transport.handshake_failed", "peer", raw.RemoteAddr(), "error", err)
		raw.Close()
		return
	}
	listener := m.protocols[conn.ConnectionState().NegotiatedProtocol]
	select {
	case listener.incoming <- conn:
		// The protocol now owns the connection.
	case <-listener.closed:
		raw.Close()
	case <-ctx.Done():
		raw.Close()
	}
}

func (m *mux) newListener() *protocolListener {
	return &protocolListener{mux: m, closed: make(chan struct{}), incoming: make(chan net.Conn)}
}

func (m *mux) Listener(alpn string) net.Listener {
	if l := m.protocols[alpn]; l != nil {
		return l
	}
	return nil
}

func (m *mux) Close() error {
	m.close()
	m.wg.Wait()
	return m.err
}

func (m *mux) close() {
	m.stop.Do(func() {
		m.cancel()
		m.err = m.listener.Close()
	})
}

func (l *protocolListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-l.mux.ctx.Done():
		return nil, net.ErrClosed
	}
}

func (l *protocolListener) Addr() net.Addr { return l.mux.listener.Addr() }

func (l *protocolListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *protocolListener) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}
