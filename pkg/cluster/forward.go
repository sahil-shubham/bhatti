package cluster

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

// DialMemberHTTP opens an HTTP/1.1 stream to this member's advertised address.
// The mux verifies cluster membership; also pin the peer name, since an old
// address can now belong to another valid member.
func DialMemberHTTP(ctx context.Context, mux Mux, st *store.Store, node string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	address, down, err := st.MemberEndpoint(ctx, node)
	if err != nil {
		return nil, err
	}
	if down {
		return nil, fmt.Errorf("cluster member %q is down", node)
	}
	conn, err := mux.Dial(ctx, address, transport.ALPNHTTP)
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*tls.Conn); ok && tc.ConnectionState().PeerCertificates[0].Subject.CommonName != node {
		_ = conn.Close()
		return nil, fmt.Errorf("cluster address %q does not authenticate member %q", address, node)
	}
	return conn, nil
}
