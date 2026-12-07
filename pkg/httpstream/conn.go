// Package httpstream protects HTTP/1 responses that end an in-flight upload.
package httpstream

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	responseGrace = 500 * time.Millisecond
	maxDiscard    = 256 << 10
)

type closeWriter interface{ CloseWrite() error }

func closeWrite(c net.Conn) error {
	if w, ok := c.(closeWriter); ok {
		return w.CloseWrite()
	}
	return http.ErrNotSupported
}

// ClientConn gives an already active response read priority over a peer-closed
// write. Without this, net/http can select the write error and close the
// connection even after the reader has parsed a final response.
func ClientConn(c net.Conn) net.Conn { return &clientConn{Conn: c} }

const (
	idle uint32 = iota
	uploading
	responseStarted
)

type clientConn struct {
	net.Conn
	state atomic.Uint32
	mu    sync.Mutex
	done  chan struct{} // allocated only if a peer-close write races the reader
	dead  bool
}

func (c *clientConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil || c.state.Load() != responseStarted || !(errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)) {
		return n, err
	}
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return n, err
	}
	if c.done == nil {
		c.done = make(chan struct{})
	}
	done := c.done
	c.mu.Unlock()
	// An interim 100 may be the first bytes we saw. Let the read loop decide
	// whether a final response or an error follows, but never stall indefinitely.
	timer := time.NewTimer(responseGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	return n, err
}

func (c *clientConn) Close() error {
	c.mu.Lock()
	if !c.dead {
		c.dead = true
		if c.done != nil {
			close(c.done)
		}
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

func (c *clientConn) CloseWrite() error { return closeWrite(c.Conn) }

// UploadRequest enables response priority only during an HTTP/1 upload, not on
// TLS handshakes, reused idle sockets, HTTP/2 streams or WebSocket upgrades.
func UploadRequest(r *http.Request) *http.Request {
	if r.Body == nil || r.Body == http.NoBody {
		return r
	}
	var upload atomic.Pointer[clientConn]
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			conn := info.Conn
			for {
				tc, ok := conn.(*tls.Conn)
				if !ok {
					break
				}
				if tc.ConnectionState().NegotiatedProtocol == "h2" {
					return
				}
				conn = tc.NetConn()
			}
			if c, ok := conn.(*clientConn); ok {
				upload.Store(c)
				c.state.Store(uploading)
			}
		},
		GotFirstResponseByte: func() {
			if c := upload.Load(); c != nil {
				c.state.CompareAndSwap(uploading, responseStarted)
			}
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			if c := upload.Swap(nil); c != nil {
				c.state.Store(idle)
			}
		},
	}
	return r.WithContext(httptrace.WithClientTrace(r.Context(), trace))
}

type serverConn struct {
	net.Conn
	partial atomic.Bool
}

// ServerConn must wrap the raw connection, below TLS: tls.CloseWrite sends
// close_notify but does not send the TCP FIN that leaves the read half open.
func ServerConn(c net.Conn) net.Conn { return &serverConn{Conn: c} }

func (c *serverConn) CloseWrite() error { return closeWrite(c.Conn) }

func (c *serverConn) Close() error {
	if c.partial.Swap(false) && c.CloseWrite() == nil {
		until := time.Now().Add(responseGrace)
		if c.Conn.SetReadDeadline(until) == nil {
			if _, err := io.CopyN(io.Discard, c.Conn, maxDiscard); err == nil {
				// Don't reopen the receive window by continuing to discard a
				// large upload. Give the peer the same grace to see our FIN.
				time.Sleep(time.Until(until))
			}
		}
	}
	return c.Conn.Close()
}

type listener struct{ net.Listener }

// ServerListener wraps sockets before http.Server performs TLS.
func ServerListener(ln net.Listener) net.Listener { return listener{ln} }

func (l listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return ServerConn(c), nil
}

type connKey struct{}

// ConnContext makes the raw socket available without hiding *tls.Conn from
// net/http, which needs it for TLS state and authenticated member identity.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	if sc, ok := c.(*serverConn); ok {
		return context.WithValue(ctx, connKey{}, sc)
	}
	return ctx
}

// EarlyResponses preserves a final response if the peer is still writing. In
// Go 1.26 net/http's own half-close check misses Expect: 100-continue bodies.
func EarlyResponses(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Context().Value(connKey{}).(*serverConn)
		if c != nil {
			c.partial.Store(false)
			if r.ProtoMajor == 1 && r.ContentLength != 0 && r.Body != nil && r.Body != http.NoBody {
				body := &pendingBody{ReadCloser: r.Body}
				body.remaining.Store(r.ContentLength)
				// Leave net/http's original Expect reader in place for its
				// automatic Continue and request framing/cleanup logic.
				r = r.WithContext(r.Context())
				r.Body = body
				next.ServeHTTP(w, r)
				c.partial.Store(body.remaining.Load() != 0)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type pendingBody struct {
	io.ReadCloser
	remaining atomic.Int64
}

func (b *pendingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.remaining.Store(0)
	} else if n != 0 && b.remaining.Load() > 0 {
		b.remaining.Add(-int64(n))
	}
	return n, err
}
