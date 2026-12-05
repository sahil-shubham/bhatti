package cluster

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

type advertisedAddress string

func (a advertisedAddress) Network() string { return raftALPN }
func (a advertisedAddress) String() string  { return string(a) }

type streamLayer struct {
	net.Listener
	mux       Mux
	ctx       context.Context
	advertise string

	mu     sync.Mutex
	closed bool
	conns  map[*raftConn]struct{}
}

func (s *streamLayer) Addr() net.Addr { return advertisedAddress(s.advertise) }

func (s *streamLayer) Dial(addr raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	conn, err := s.mux.Dial(ctx, string(addr), raftALPN)
	if err != nil {
		return nil, err
	}
	return s.track(conn)
}

func (s *streamLayer) Accept() (net.Conn, error) {
	conn, err := s.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return s.track(conn)
}

func (s *streamLayer) track(conn net.Conn) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	c := &raftConn{Conn: conn, layer: s}
	s.conns[c] = struct{}{}
	return c, nil
}

func (s *streamLayer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()
	err := s.Listener.Close()
	// Raft's transport closes the listener but can leave accepted and pooled
	// streams open. Close them explicitly to interrupt their readers.
	for c := range conns {
		_ = c.Conn.Close()
	}
	return err
}

type raftConn struct {
	net.Conn
	layer *streamLayer
}

func (c *raftConn) Close() error {
	c.layer.mu.Lock()
	delete(c.layer.conns, c)
	c.layer.mu.Unlock()
	return c.Conn.Close()
}

type peerContact struct {
	addr raft.ServerAddress
	at   time.Time
	term uint64
}

type raftTransport struct {
	*raft.NetworkTransport
	mu       sync.Mutex
	contacts map[raft.ServerID]peerContact
}

func (t *raftTransport) AppendEntries(id raft.ServerID, addr raft.ServerAddress, req *raft.AppendEntriesRequest, resp *raft.AppendEntriesResponse) error {
	if err := t.NetworkTransport.AppendEntries(id, addr, req, resp); err != nil {
		return err
	}
	// Heartbeats always use this method even when log replication uses the
	// pipeline, so they give us per-peer contact without another round trip.
	if resp.Term == req.Term {
		t.mu.Lock()
		if t.contacts[id].term <= req.Term {
			t.contacts[id] = peerContact{addr: addr, at: time.Now(), term: req.Term}
		}
		t.mu.Unlock()
	}
	return nil
}

func (t *raftTransport) lastContact(server raft.Server) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	contact := t.contacts[server.ID]
	if contact.addr != server.Address {
		return time.Time{}
	}
	return contact.at
}

func (t *raftTransport) contactInTerm(server raft.Server, term uint64) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	contact := t.contacts[server.ID]
	if contact.addr != server.Address || contact.term != term {
		return time.Time{}
	}
	return contact.at
}
