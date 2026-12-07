package main

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahil-shubham/bhatti/pkg/httpstream"
	"github.com/sahil-shubham/bhatti/pkg/server"
)

const noSpaceBody = `{"error":"no space: need 68719476736 bytes (64.0G), 1288490188 bytes (1.2G) available"}`

// The daemon rejects a write the guest cannot hold and answers without draining
// the body; the CLI must show that answer, not the write error from the
// connection the server closed under it.
func TestFileWriteShowsRejectionWhileStreamingHugeBody(t *testing.T) {
	huge := filepath.Join(t.TempDir(), "huge.img")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(64 << 30); err != nil { // sparse: no disk or RAM needed
		t.Skipf("filesystem cannot make a sparse 64 GiB file: %v", err)
	}

	reject := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 64<<30 {
			t.Errorf("Content-Length = %d; want the file size streamed, not buffered", r.ContentLength)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInsufficientStorage)
		io.WriteString(w, noSpaceBody)
	})

	check := func(t *testing.T) {
		t.Helper()
		for i := range 10 {
			err := putFile("sb", "/home/lohar/huge", f)
			if err == nil || !strings.Contains(err.Error(), "507") || !strings.Contains(err.Error(), "no space: need 68719476736 bytes") {
				t.Fatalf("attempt %d: putFile = %v; want the server's 507 message", i, err)
			}
			if strings.Contains(err.Error(), `{"error"`) {
				t.Fatalf("error shows the raw JSON body: %v", err)
			}
		}
	}

	for _, transport := range []string{"tcp", "unix"} {
		t.Run(transport, func(t *testing.T) {
			prevURL, prevToken, prevSock := apiURL, apiToken, unixSocketPath
			t.Cleanup(func() { apiURL, apiToken, unixSocketPath = prevURL, prevToken, prevSock })
			apiToken = ""
			if transport == "tcp" {
				srv := httptest.NewServer(reject)
				t.Cleanup(srv.Close)
				apiURL, unixSocketPath = srv.URL, ""
			} else {
				dir, err := os.MkdirTemp("/tmp", "bh-cli-") // sockaddr_un length limit
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.RemoveAll(dir) })
				sock := filepath.Join(dir, "api.sock")
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatal(err)
				}
				srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: reject}}
				srv.Start()
				t.Cleanup(srv.Close)
				apiURL, unixSocketPath = "http://unix", sock
			}

			check(t)
		})
	}
	t.Run("forwarded mid-upload over HTTPS", func(t *testing.T) {
		serveTLS := func(handler http.Handler) *httptest.Server {
			srv := httptest.NewUnstartedServer(httpstream.EarlyResponses(handler))
			srv.Config.ConnContext = httpstream.ConnContext
			srv.Listener = httpstream.ServerListener(srv.Listener)
			srv.StartTLS()
			t.Cleanup(srv.Close)
			return srv
		}
		owner := serveTLS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Make the owner send 100 and obtain actual upload bytes before
			// rejecting so both HTTP/1 connections have active writers.
			if _, err := io.CopyN(io.Discard, r.Body, 32<<10); err != nil {
				t.Error(err)
				return
			}
			reject.ServeHTTP(w, r)
		}))
		dial := tls.Dialer{Config: owner.Client().Transport.(*http.Transport).TLSClientConfig}
		forwarder := server.NewForwarder("ingress", func(ctx context.Context, _ string) (net.Conn, error) {
			return dial.DialContext(ctx, "tcp", owner.Listener.Addr().String())
		})
		t.Cleanup(forwarder.CloseIdleConnections)
		ingress := serveTLS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := forwarder.ForwardTo(w, r, "owner"); err != nil {
				t.Error(err)
			}
		}))
		prevURL, prevToken, prevSock, prevTransport := apiURL, apiToken, unixSocketPath, remoteHTTPTransport
		t.Cleanup(func() {
			remoteHTTPTransport.CloseIdleConnections()
			apiURL, apiToken, unixSocketPath, remoteHTTPTransport = prevURL, prevToken, prevSock, prevTransport
		})
		apiURL, apiToken, unixSocketPath = ingress.URL, "", ""
		remoteHTTPTransport = prevTransport.Clone()
		remoteHTTPTransport.TLSClientConfig = ingress.Client().Transport.(*http.Transport).TLSClientConfig
		check(t)
	})
}

// A regular-file stdin is streamed from its current offset with the matching
// Content-Length; a pipe is buffered. Both deliver the same bytes.
func TestPutFileSendsRemainingBytesOfFileAndPipe(t *testing.T) {
	var got string
	var length int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, length = string(b), r.ContentLength
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	prevURL, prevToken, prevSock := apiURL, apiToken, unixSocketPath
	defer func() { apiURL, apiToken, unixSocketPath = prevURL, prevToken, prevSock }()
	apiURL, apiToken, unixSocketPath = srv.URL, "", ""

	file, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}
	file.WriteString("0123456789")
	file.Seek(4, io.SeekStart)
	if err := putFile("sb", "/x", file); err != nil || got != "456789" || length != 6 {
		t.Fatalf("file: err=%v body=%q length=%d; want the 6 bytes after the offset", err, got, length)
	}

	r, w, _ := os.Pipe()
	go func() { w.WriteString("from a pipe"); w.Close() }()
	if err := putFile("sb", "/x", r); err != nil || got != "from a pipe" || length != 11 {
		t.Fatalf("pipe: err=%v body=%q length=%d", err, got, length)
	}

	empty, _ := os.CreateTemp(t.TempDir(), "empty")
	if err := putFile("sb", "/x", empty); err != nil || got != "" || length != 0 {
		t.Fatalf("empty: err=%v body=%q length=%d", err, got, length)
	}
}
