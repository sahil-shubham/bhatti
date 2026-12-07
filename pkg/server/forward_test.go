package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMemberForwarderNeverReplaysDeliveredRequest(t *testing.T) {
	var attempts atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/lost-response" {
			attempts.Add(1)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = io.WriteString(w, "ready")
	}))
	t.Cleanup(backend.Close)
	var dials atomic.Int64
	f := NewForwarder("source", func(ctx context.Context, _ string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", backend.Listener.Addr().String())
	})
	t.Cleanup(f.CloseIdleConnections)
	for range 2 {
		r := httptest.NewRequestWithContext(t.Context(), "GET", "/ready", nil)
		w := httptest.NewRecorder()
		mustRouteTest(t, f.ForwardTo(w, r, "destination"))
		if w.Code != 200 || w.Body.String() != "ready" {
			t.Fatalf("warm-up response = %d %q", w.Code, w.Body)
		}
	}
	if dials.Load() != 1 {
		t.Fatalf("successive requests did not reuse the connection: %d dials", dials.Load())
	}
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/lost-response", nil)
	w := httptest.NewRecorder()
	mustRouteTest(t, f.ForwardTo(w, r, "destination"))
	if w.Code != http.StatusBadGateway || attempts.Load() != 1 || dials.Load() != 1 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("ambiguous response: status=%d attempts=%d dials=%d headers=%v", w.Code, attempts.Load(), dials.Load(), w.Header())
	}
}

func TestMemberForwarderDialFailureLeavesBodyAndResponseUntouched(t *testing.T) {
	dialErr := errors.New("test dial failed")
	f := NewForwarder("source", func(context.Context, string) (net.Conn, error) { return nil, dialErr })
	t.Cleanup(f.CloseIdleConnections)
	r := httptest.NewRequestWithContext(t.Context(), "POST", "/some-path", strings.NewReader("streamed input"))
	rw := trackWriter(httptest.NewRecorder())
	err := f.ForwardTo(rw, r, "destination")
	var notSent *memberDialError
	if !errors.As(err, &notSent) || !errors.Is(err, dialErr) || rw.wroteHeader || len(rw.Header()) != 0 {
		t.Fatalf("dial failure wrote a response: err=%v wrote=%v header=%v", err, rw.wroteHeader, rw.Header())
	}
	data, err := io.ReadAll(r.Body)
	mustRouteTest(t, err)
	if string(data) != "streamed input" {
		t.Fatalf("dial failure consumed body: %q", data)
	}
}

func TestMemberForwarderStreamsBeforeUploadCompletes(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.EnableFullDuplex(); err != nil {
			t.Error(err)
			return
		}
		var prefix [3]byte
		if _, err := io.ReadFull(r.Body, prefix[:]); err != nil {
			t.Error(err)
			return
		}
		if _, err := w.Write(prefix[:]); err != nil {
			t.Error(err)
			return
		}
		if err := rc.Flush(); err != nil {
			t.Error(err)
			return
		}
		if _, err := io.Copy(w, r.Body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(backend.Close)
	f := NewForwarder("source", func(ctx context.Context, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", backend.Listener.Addr().String())
	})
	t.Cleanup(f.CloseIdleConnections)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := f.ForwardTo(w, r, "destination"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(proxy.Close)
	ctx, cancel := context.WithTimeout(t.Context(), routingWait)
	defer cancel()
	pr, pw := io.Pipe()
	defer pw.Close()
	req, err := http.NewRequestWithContext(ctx, "POST", proxy.URL, pr)
	mustRouteTest(t, err)
	prefixSent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pw, "one")
		prefixSent <- err
	}()
	resp, err := testHTTPClient.Do(req)
	mustRouteTest(t, err)
	defer resp.Body.Close()
	var prefix [3]byte
	_, err = io.ReadFull(resp.Body, prefix[:])
	mustRouteTest(t, err)
	mustRouteTest(t, <-prefixSent)
	if string(prefix[:]) != "one" {
		t.Fatalf("response before upload completion = %q", prefix)
	}
	_, err = io.WriteString(pw, "two")
	mustRouteTest(t, err)
	mustRouteTest(t, pw.Close())
	rest, err := io.ReadAll(resp.Body)
	mustRouteTest(t, err)
	if string(rest) != "two" {
		t.Fatalf("rest of streamed response = %q", rest)
	}
}
