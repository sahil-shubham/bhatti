package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/httpstream"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const (
	headerForwardedBy  = "Bhatti-Forwarded-By"
	headerClientAddr   = "Bhatti-Client-Addr"
	headerPlace        = "Bhatti-Place"
	headerReservation  = "Bhatti-Reservation"
	headerProxyPath    = "Bhatti-Proxy-Path"
	headerGrantSandbox = "Bhatti-Grant-Sandbox"
	headerMisdirected  = "Bhatti-Misdirected"
	// headerForwardAPI marks a request the ingress already routed to the API. The owner must not route it by Host
	// again: a call from the ingress's unix socket carries Host "unix", which domain mode would answer with 404.
	headerForwardAPI = "Bhatti-Forward-API"
)

const memberThermalPath = "/_cluster/thermal"

// MemberFeatures is the member HTTP protocol this binary serves. Gate each
// new wire behavior with SupportsFeature at the sender before advertising it.
func MemberFeatures() map[string]int {
	return map[string]int{
		store.FeatureForwardAPI:       1,
		store.FeaturePlaceReservation: 1,
		store.FeatureThermalQuery:     1,
	}
}

func (s *Server) forwardAPI(w http.ResponseWriter, r *http.Request, node string, tagged bool) error {
	if tagged {
		r.Header.Set(headerForwardAPI, "1")
		defer r.Header.Del(headerForwardAPI)
	} else if viaUnixSocket(r) && !s.isAPIHost(stripPort(r.Host)) {
		// Legacy owners route by Host over mTLS. The unix socket accepted
		// this as API traffic even though its Host is not an API name.
		out := *r
		out.Host = "localhost"
		r = &out
	}
	return s.forwarder.ForwardTo(w, r, node)
}

// Forwarder sends requests to other members.
type Forwarder interface {
	Self() string
	// ForwardTo returns an error only if nothing reached the member and no
	// response was written; only then is it safe to choose another node.
	ForwardTo(w http.ResponseWriter, r *http.Request, node string) error
	ThermalStates(ctx context.Context, node string, engineIDs []string) (map[string]string, error)
}

func WithForwarder(f Forwarder) ServerOption {
	if f != nil && f.Self() == "" {
		f = nil
	}
	return func(s *Server) { s.forwarder = f }
}

type memberForwarder struct {
	self      string
	transport *http.Transport
}

// NewForwarder pools HTTP/1.1 connections by member name. The dialer already
// negotiates TLS with the cluster mux; HTTP must not start a second handshake.
func NewForwarder(self string, dial func(context.Context, string) (net.Conn, error)) *memberForwarder {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &memberForwarder{self: self, transport: &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			node, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			conn, err := dial(ctx, node)
			if err != nil {
				return nil, &memberDialError{err}
			}
			return httpstream.ClientConn(conn), nil
		},
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
		Protocols:           protocols,
		// The member reads the body (net/http sends 100) only after accepting
		// ownership. An early ownership refusal leaves even a streamed body
		// untouched. The request context still cancels the wait on disconnect.
		ExpectContinueTimeout: time.Duration(math.MaxInt64),
	}}
}

func (f *memberForwarder) Self() string { return f.self }

func (f *memberForwarder) CloseIdleConnections() { f.transport.CloseIdleConnections() }

func (f *memberForwarder) ThermalStates(ctx context.Context, node string, engineIDs []string) (map[string]string, error) {
	body, _ := json.Marshal(engineIDs)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+node+memberThermalPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set(headerForwardedBy, f.self)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("member thermal lookup: HTTP %d", resp.StatusCode)
	}
	var states map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&states); err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return nil, err
	}
	return states, nil
}

func (f *memberForwarder) ForwardTo(w http.ResponseWriter, r *http.Request, node string) error {
	rw, ok := w.(*memberResponseWriter)
	if !ok {
		rw = newMemberResponseWriter(w, false)
	}
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		_ = http.NewResponseController(w).EnableFullDuplex()
		r = r.WithContext(r.Context())
		r.Body = &forwardBody{ReadCloser: r.Body}
	}
	var dialErr error
	proxy := httputil.ReverseProxy{
		Transport: f.transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			out := p.Out
			out.URL.Scheme = "http"
			out.URL.Host = node
			out.URL.RawQuery = p.In.URL.RawQuery
			out.GetBody = nil
			out.Proto, out.ProtoMajor, out.ProtoMinor = "HTTP/1.1", 1, 1
			out.Header.Set(headerForwardedBy, f.self)
			out.Header.Set(headerClientAddr, p.In.RemoteAddr)
			out.Header.Set("X-Forwarded-Proto", schemeOf(p.In))
			if place := p.In.Header.Get(headerPlace); place != "" {
				out.Header.Set(headerPlace, place)
				if id := p.In.Header.Get(headerReservation); id != "" {
					out.Header.Set(headerReservation, id)
				}
			}
			if ref := p.In.Header.Get(headerGrantSandbox); ref != "" {
				out.Header.Set(headerGrantSandbox, ref)
			}
			if p.In.Context().Value(pathProxyKey) != nil {
				out.Header.Set(headerProxyPath, "1")
			}
			if p.In.Header.Get(headerForwardAPI) == "1" {
				out.Header.Set(headerForwardAPI, "1")
			}
			if out.Body != nil {
				out.Header.Set("Expect", "100-continue")
				if out.ContentLength < 0 {
					out.TransferEncoding = chunkedTransferEncoding
				}
				p.Out = httpstream.UploadRequest(out)
			} else {
				out.Header.Del("Expect")
				// Transport otherwise replays bodyless GETs (and requests with
				// idempotency keys) on a reused socket after an ambiguous IO
				// failure. An empty non-rewindable body sends no body framing.
				out.Body = noReplayBody{}
				out.TransferEncoding = identityTransferEncoding
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var notSent *memberDialError
			if errors.As(err, &notSent) {
				dialErr = notSent
				return
			}
			slog.Warn("cluster.forward_failed", "node", node, "error", err)
			if rw.wroteHeader {
				panic(http.ErrAbortHandler)
			}
			errResp(w, http.StatusBadGateway, "member request failed")
		},
	}
	proxy.ServeHTTP(rw, r)
	return dialErr
}

type memberDialError struct{ error }

func (e *memberDialError) Unwrap() error { return e.error }

var (
	identityTransferEncoding = []string{"identity"}
	chunkedTransferEncoding  = []string{"chunked"}
)

type noReplayBody struct{}

func (noReplayBody) Read([]byte) (int, error) { return 0, io.EOF }
func (noReplayBody) Close() error             { return nil }

// The transport closes even on a failed dial or before 100 Continue; don't
// close the caller's unread body in either case.
type forwardBody struct {
	io.ReadCloser
	state atomic.Uint32
}

const (
	bodyUnread uint32 = iota
	bodyReading
	bodyClosed
)

func (b *forwardBody) Read(p []byte) (int, error) {
	if !b.state.CompareAndSwap(bodyUnread, bodyReading) && b.state.Load() == bodyClosed {
		return 0, io.ErrClosedPipe
	}
	return b.ReadCloser.Read(p)
}

func (b *forwardBody) Close() error {
	if b.state.Swap(bodyClosed) == bodyReading {
		return b.ReadCloser.Close()
	}
	return nil
}

// Stage headers until we know whether we're forwarding an app response or
// consuming a member-only decision. Body bytes always go straight to the
// caller, except for the small misdirected response we discard.
type memberResponseWriter struct {
	*statusWriter
	headers          http.Header
	catchMisdirected bool
	misdirected      bool
	continued        bool
	sentHeaders      bool
}

func newMemberResponseWriter(w http.ResponseWriter, catchMisdirected bool) *memberResponseWriter {
	return &memberResponseWriter{statusWriter: trackWriter(w), catchMisdirected: catchMisdirected}
}

func (w *memberResponseWriter) Header() http.Header {
	if w.sentHeaders {
		return w.statusWriter.Header()
	}
	if w.headers == nil {
		w.headers = make(http.Header)
	}
	return w.headers
}

func (w *memberResponseWriter) WriteHeader(code int) {
	if code == http.StatusContinue {
		// Reading the original body sends its own 100 if the client asked.
		w.continued = true
		return
	}
	isDecision := w.headers.Get(headerMisdirected) == "1"
	w.headers.Del(headerMisdirected)
	if code == http.StatusMisdirectedRequest && isDecision && w.catchMisdirected && !w.continued {
		w.misdirected = true
		return
	}
	dst := w.statusWriter.Header()
	if code < 200 && code != http.StatusSwitchingProtocols {
		original := maps.Clone(dst)
		maps.Copy(dst, w.headers)
		w.statusWriter.WriteHeader(code)
		clear(dst)
		maps.Copy(dst, original)
		return
	}
	maps.Copy(dst, w.headers)
	w.sentHeaders = true
	w.statusWriter.WriteHeader(code)
}

func (w *memberResponseWriter) Write(p []byte) (int, error) {
	if w.misdirected {
		return len(p), nil
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.statusWriter.Write(p)
}

func (w *memberResponseWriter) FlushError() error {
	if w.misdirected {
		return nil
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.statusWriter).Flush()
}

func stripMemberHeaders(h http.Header) {
	h.Del(headerForwardedBy)
	h.Del(headerClientAddr)
	h.Del(headerPlace)
	h.Del(headerReservation)
	h.Del(headerProxyPath)
	h.Del(headerForwardAPI)
	h.Del(headerGrantSandbox)
	h.Del(headerMisdirected)
}
