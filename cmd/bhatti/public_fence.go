package main

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/httpstream"
)

// Keep one logical listener and http.Server per address. Fencing closes
// only the bound TCP sockets: accepted connections remain owned by net/http.
type publicFence struct {
	mu        sync.Mutex
	fenced    bool
	changed   chan struct{}
	listeners map[*fencedListener]struct{}
}

func newPublicFence() *publicFence {
	return &publicFence{changed: make(chan struct{}), listeners: make(map[*fencedListener]struct{})}
}

func startPublicFence(node *cluster.Node) (*publicFence, func()) {
	g := newPublicFence()
	update := func() {
		fenced := node.ShouldFence()
		g.setFenced(fenced)
		node.SetPublicFenced(fenced)
	}
	update()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				update()
			}
		}
	}()
	return g, func() { cancel(); <-done }
}

func (g *publicFence) setFenced(fenced bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fenced == fenced {
		return
	}
	g.fenced = fenced
	if fenced {
		for l := range g.listeners {
			if l.bound != nil {
				_ = l.bound.Close()
				l.bound = nil
			}
		}
	}
	g.signal()
}

// A generation channel wakes Accept even if the listener has no TCP socket
// to close. The caller holds mu.
func (g *publicFence) signal() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *publicFence) listen(addr string, bind func() (net.Listener, error)) (*fencedListener, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	l := &fencedListener{gate: g, addr: publicListenerAddr(addr), bind: bind}
	if !g.fenced {
		bound, err := bind()
		if err != nil {
			return nil, err
		}
		l.bound = bound
	}
	g.listeners[l] = struct{}{}
	return l, nil
}

type publicListenerAddr string

func (a publicListenerAddr) Network() string { return "tcp" }
func (a publicListenerAddr) String() string  { return string(a) }

type fencedListener struct {
	gate   *publicFence
	addr   net.Addr
	bind   func() (net.Listener, error)
	bound  net.Listener // guarded by gate.mu
	closed bool
}

func (l *fencedListener) Accept() (net.Conn, error) {
	g := l.gate
	for {
		g.mu.Lock()
		if l.closed {
			g.mu.Unlock()
			return nil, net.ErrClosed
		}
		if g.fenced {
			changed := g.changed
			g.mu.Unlock()
			<-changed
			continue
		}
		bound := l.bound
		if bound == nil {
			var err error
			bound, err = l.bind()
			if err != nil {
				g.mu.Unlock()
				return nil, err
			}
			l.bound = bound
		}
		g.mu.Unlock()

		conn, err := bound.Accept()
		g.mu.Lock()
		current := l.bound == bound
		g.mu.Unlock()
		if current {
			return conn, err
		}
		// A connection accepted by the old listener at the fencing boundary
		// never enters net/http. Only already accepted streams survive.
		if conn != nil {
			_ = conn.Close()
		}
	}
}

func (l *fencedListener) Addr() net.Addr {
	l.gate.mu.Lock()
	defer l.gate.mu.Unlock()
	if l.bound != nil {
		return l.bound.Addr()
	}
	return l.addr
}

func (l *fencedListener) Close() error {
	g := l.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if l.closed {
		return net.ErrClosed
	}
	l.closed = true
	delete(g.listeners, l)
	g.signal()
	if l.bound != nil {
		err := l.bound.Close()
		l.bound = nil
		return err
	}
	return nil
}

func servePublic(gate *publicFence, srv *http.Server, tls bool) error {
	bind := func() (net.Listener, error) { return net.Listen("tcp", srv.Addr) }
	var ln net.Listener
	var err error
	if gate == nil {
		ln, err = bind()
	} else {
		ln, err = gate.listen(srv.Addr, bind)
	}
	if err != nil {
		return err
	}
	defer ln.Close()
	ln = httpstream.ServerListener(ln)
	srv.ConnContext = httpstream.ConnContext
	srv.Handler = httpstream.EarlyResponses(srv.Handler)
	if tls {
		return srv.ServeTLS(ln, "", "")
	}
	return srv.Serve(ln)
}
