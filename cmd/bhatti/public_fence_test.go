package main

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type fenceTestListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *fenceTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *fenceTestListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *fenceTestListener) Addr() net.Addr { return publicListenerAddr(":80") }

func TestPublicFenceClosesBindingsWithoutClosingStreams(t *testing.T) {
	g := newPublicFence()
	bindings := make(chan *fenceTestListener, 2)
	l, err := g.listen(":80", func() (net.Listener, error) {
		bound := &fenceTestListener{connections: make(chan net.Conn, 1), closed: make(chan struct{})}
		bindings <- bound
		return bound, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	first := <-bindings
	type accept struct {
		conn net.Conn
		err  error
	}
	result := make(chan accept, 1)
	acceptOne := func() { c, err := l.Accept(); result <- accept{conn: c, err: err} }
	wait := func() accept {
		t.Helper()
		select {
		case c := <-result:
			return c
		case <-time.After(time.Second):
			t.Fatal("listener did not unblock")
			return accept{}
		}
	}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go acceptOne()
	first.connections <- server
	old := wait()
	if old.err != nil || old.conn != server {
		t.Fatalf("initial Accept = %+v", old)
	}
	go acceptOne()
	g.setFenced(true)
	select {
	case <-first.closed:
	default:
		t.Fatal("fenced TCP binding was still open")
	}
	select {
	case conn := <-result:
		t.Fatalf("logical Accept returned while fenced: %+v", conn)
	case next := <-bindings:
		t.Fatalf("listener rebound while fenced: %v", next)
	default:
	}
	// Neither close() nor fencing the socket should touch this accepted pair.
	if err := server.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() { _, err := io.WriteString(client, "x"); wrote <- err }()
	var buf [1]byte
	if _, err := io.ReadFull(old.conn, buf[:]); err != nil || buf[0] != 'x' {
		t.Fatalf("fenced existing stream: read %q, %v", buf, err)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}

	g.setFenced(false)
	var replacement *fenceTestListener
	select {
	case replacement = <-bindings:
	case <-time.After(time.Second):
		t.Fatal("old Accept did not reopen on restored contact")
	}
	freshClient, freshServer := net.Pipe()
	defer freshClient.Close()
	defer freshServer.Close()
	replacement.connections <- freshServer
	fresh := wait()
	if fresh.err != nil || fresh.conn != freshServer {
		t.Fatalf("Accept after unfencing = %+v", fresh)
	}

	g.setFenced(true)
	go acceptOne()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if got := wait(); !errors.Is(got.err, net.ErrClosed) {
		t.Fatalf("Accept after shutdown = %+v, want net.ErrClosed", got)
	}
}
