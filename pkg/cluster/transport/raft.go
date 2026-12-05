package transport

import (
	"context"
	"net"
	"time"

	"github.com/hashicorp/raft"
)

type streamLayer struct {
	net.Listener
	mux Mux
}

// NewStreamLayer adapts the Raft sub-listener without taking ownership of the
// mux or any other protocol listener.
func NewStreamLayer(m Mux) raft.StreamLayer {
	return &streamLayer{Listener: m.Listener(ALPNRaft), mux: m}
}

func (s *streamLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.mux.Dial(ctx, string(address), ALPNRaft)
}

func (s *streamLayer) Addr() net.Addr {
	if m, ok := s.mux.(*mux); ok && m.advertise != "" {
		return advertisedAddr(m.advertise)
	}
	return s.Listener.Addr()
}

// Preserve advertised DNS names without resolving them on listener startup.
type advertisedAddr string

func (a advertisedAddr) Network() string { return "tcp" }
func (a advertisedAddr) String() string  { return string(a) }
