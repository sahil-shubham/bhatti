package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// retryPolicy bounds the short automatic retries for pre-handler refusals.
// Admission quota and capacity have their own opt-in deadline.
type retryPolicy struct {
	maxRetries int
	maxWait    time.Duration // cap on a single Retry-After wait
	jitter     time.Duration // up to this much extra, so parallel scripts spread out
	sleep      func(ctx context.Context, d time.Duration) error
}

var rateLimitRetry = retryPolicy{
	maxRetries: 3,
	maxWait:    10 * time.Second,
	jitter:     250 * time.Millisecond,
	sleep:      sleepCtx,
}

var sleepForCapacity = sleepCtx

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// delay reports how long to wait before retry number retries+1, or false when
// resp must be handed to the caller as is.
func (p retryPolicy) delay(resp *http.Response, retries int) (time.Duration, bool) {
	if resp == nil || retries >= p.maxRetries ||
		(resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return 0, false
	}
	secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After")))
	if err != nil || secs < 0 {
		return 0, false
	}
	var code string
	if resp.Body != nil {
		code = retryResponseCode(resp)
	}
	if code == "quota_exceeded" ||
		(resp.StatusCode == http.StatusServiceUnavailable && code != "cluster_unavailable" && code != "node_unavailable") {
		return 0, false
	}
	// Compared in seconds first so an absurd header cannot overflow Duration.
	d := p.maxWait
	if time.Duration(secs) <= p.maxWait/time.Second {
		d = time.Duration(secs) * time.Second
	}
	if p.jitter > 0 {
		d += rand.N(p.jitter)
	}
	return d, true
}

// Inspect the code without consuming the body needed by the caller.
func retryResponseCode(resp *http.Response) string {
	var prefix bytes.Buffer
	var problem struct {
		Code string `json:"code"`
	}
	err := json.NewDecoder(io.TeeReader(io.LimitReader(resp.Body, 4096), &prefix)).Decode(&problem)
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(&prefix, resp.Body), resp.Body}
	if err != nil {
		return ""
	}
	return problem.Code
}

// rateLimitTransport retries safe rate-limit and cluster refusals. A body with
// no GetBody is sent once: re-sending a half-consumed stream would corrupt it.
type rateLimitTransport struct {
	inner  http.RoundTripper
	policy retryPolicy
}

func (t *rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	for retries := 0; ; retries++ {
		resp, err := t.inner.RoundTrip(req)
		if err != nil || !replayable {
			return resp, err
		}
		d, ok := t.policy.delay(resp, retries)
		if !ok {
			return resp, nil
		}
		next := req.Clone(req.Context())
		if req.GetBody != nil {
			if next.Body, err = req.GetBody(); err != nil {
				return resp, nil
			}
		}
		// Drain so the connection can be reused for the retry.
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if err := t.policy.sleep(req.Context(), d); err != nil {
			if req.GetBody != nil && next.Body != nil {
				next.Body.Close()
			}
			return nil, err
		}
		req = next
	}
}

// dialWS retries handshake refusals under the same policy as HTTP. When the
// budget runs out, callers still receive the server's last response.
func dialWS(ctx context.Context, d *websocket.Dialer, endpoint string, header http.Header) (*websocket.Conn, *http.Response, error) {
	for retries := 0; ; retries++ {
		conn, resp, err := d.DialContext(ctx, endpoint, header)
		if err == nil {
			return conn, resp, nil
		}
		wait, ok := rateLimitRetry.delay(resp, retries)
		if !ok {
			return nil, resp, err
		}
		resp.Body.Close()
		if err := rateLimitRetry.sleep(ctx, wait); err != nil {
			return nil, nil, err
		}
	}
}
