package cluster

import (
	"context"
	"errors"
	"net"
	"sync"
)

type testLink struct{ from, to, protocol string }

type testNetwork struct {
	mu      sync.Mutex
	nodes   map[string]*testMux
	blocked map[testLink]bool
	pipes   map[*testPipe]testLink
	closed  map[testLink]chan struct{}
}

func newTestNetwork() *testNetwork {
	return &testNetwork{
		nodes: make(map[string]*testMux), blocked: make(map[testLink]bool),
		pipes: make(map[*testPipe]testLink), closed: make(map[testLink]chan struct{}),
	}
}

func (n *testNetwork) register(address string) *testMux {
	m := &testMux{network: n, address: address, listeners: make(map[string]*testListener)}
	for _, protocol := range []string{raftALPN, rpcALPN} {
		m.listeners[protocol] = &testListener{
			addr: advertisedAddress("bind/" + address), queue: make(chan net.Conn), done: make(chan struct{}),
		}
	}
	n.mu.Lock()
	n.nodes[address] = m
	n.mu.Unlock()
	return m
}

func (n *testNetwork) block(from, to, protocol string, blocked bool) {
	link := testLink{from, to, protocol}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !blocked {
		delete(n.blocked, link)
		return
	}
	n.blocked[link] = true
	for pipe, path := range n.pipes {
		if path == link {
			// Pooled Raft connections have to be cut as well as new dials.
			_ = pipe.client.Close()
			delete(n.pipes, pipe)
		}
	}
}

func (n *testNetwork) onClientClose(from, to, protocol string) <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	link := testLink{from, to, protocol}
	ch := make(chan struct{})
	n.closed[link] = ch
	return ch
}

type testMux struct {
	network   *testNetwork
	address   string
	listeners map[string]*testListener
	once      sync.Once
}

func (m *testMux) Listener(alpn string) net.Listener { return m.listeners[alpn] }

func (m *testMux) Dial(ctx context.Context, addr, alpn string) (net.Conn, error) {
	n := m.network
	n.mu.Lock()
	link := testLink{m.address, addr, alpn}
	peer := n.nodes[addr]
	if peer == nil || peer.listeners[alpn] == nil || n.blocked[link] {
		n.mu.Unlock()
		return nil, errors.New("link unavailable")
	}
	p := new(testPipe)
	p.client, p.server = net.Pipe()
	n.pipes[p] = link
	n.mu.Unlock()

	listener := peer.listeners[alpn]
	client := &testPipeEnd{Conn: p.client, pipe: p, network: n, client: true, link: link}
	server := &testPipeEnd{Conn: p.server, pipe: p, network: n, link: link}
	select {
	case listener.queue <- server:
		return client, nil
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	case <-listener.done:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	}
}

func (m *testMux) Close() {
	m.once.Do(func() {
		for _, listener := range m.listeners {
			_ = listener.Close()
		}
		n := m.network
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.nodes[m.address] == m {
			delete(n.nodes, m.address)
			for pipe, link := range n.pipes {
				if link.from == m.address || link.to == m.address {
					_ = pipe.client.Close()
					delete(n.pipes, pipe)
				}
			}
		}
	})
}

type testListener struct {
	addr  net.Addr
	queue chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *testListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.queue:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *testListener) Addr() net.Addr { return l.addr }
func (l *testListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

type testPipe struct{ client, server net.Conn }

type testPipeEnd struct {
	net.Conn
	pipe    *testPipe
	network *testNetwork
	client  bool
	link    testLink
}

func (c *testPipeEnd) Close() error {
	n := c.network
	n.mu.Lock()
	delete(n.pipes, c.pipe)
	if c.client {
		if ch := n.closed[c.link]; ch != nil {
			delete(n.closed, c.link)
			close(ch)
		}
	}
	n.mu.Unlock()
	return c.Conn.Close()
}
