package server

import (
	"context"
	"net"
)

type unixPeerUIDKey struct{}

// ControlConnContext is the Unix HTTP server's ConnContext hook. Peer identity
// comes from the accepted socket before HTTP parsing, never from a request.
func ControlConnContext(ctx context.Context, c net.Conn) context.Context {
	conn, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return ctx
	}
	var uid uint32
	var credErr error
	if err := raw.Control(func(fd uintptr) { uid, credErr = unixPeerUID(int(fd)) }); err != nil || credErr != nil {
		return ctx
	}
	return context.WithValue(ctx, unixPeerUIDKey{}, uid)
}
