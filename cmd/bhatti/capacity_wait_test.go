package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func setCLIFlagForTest(t *testing.T, cmd *cobra.Command, name, value string) {
	t.Helper()
	flags := cmd.Flags()
	flag := flags.Lookup(name)
	if flag == nil {
		t.Fatalf("missing --%s on %s", name, cmd.Name())
	}
	old, changed := flag.Value.String(), flag.Changed
	t.Cleanup(func() {
		_ = flags.Set(name, old)
		flag.Changed = changed
	})
	if err := flags.Set(name, value); err != nil {
		t.Fatal(err)
	}
}

func provisionCLIForTest(t *testing.T, command *cobra.Command, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := *command
	cmd.SetContext(t.Context())
	var logs bytes.Buffer
	cmd.SetErr(&logs)
	stdout = captureStdout(t, func() { err = cmd.RunE(&cmd, args) })
	return stdout, logs.String(), err
}

func TestProvisionWaitsForCapacity(t *testing.T) {
	for _, tc := range []struct {
		name, code, path, after, from string
		command                       *cobra.Command
		args                          []string
		status                        int
		minimum                       time.Duration
	}{
		{"create quota", "quota_exceeded", "/sandboxes", "5", "", createCmd, nil, 429, 5 * time.Second},
		{"fork capacity", "capacity_unavailable", "/sandboxes", "", "base", createCmd, nil, 503, time.Second},
		{"resume capacity", "capacity_unavailable", "/snapshots/base/resume", "1", "", snapshotResumeCmd, []string{"base"}, 503, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BHATTI_WAIT_CAPACITY", "15m")
			if tc.from != "" {
				setCLIFlagForTest(t, tc.command, "from", tc.from)
			}
			var mu sync.Mutex
			var posts [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != tc.path {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				posts = append(posts, body)
				if len(posts) == 1 {
					w.Header().Set("Retry-After", tc.after)
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `{"code":%q,"error":"temporarily full"}`, tc.code)
					return
				}
				w.WriteHeader(http.StatusCreated)
				io.WriteString(w, `{"id":"vm1","name":"winner"}`)
			}))
			defer srv.Close()
			useTestAPI(t, srv.URL)
			oldSleep := sleepForCapacity
			t.Cleanup(func() { sleepForCapacity = oldSleep })
			var waits []time.Duration
			sleepForCapacity = func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return nil
			}
			out, logs, err := provisionCLIForTest(t, tc.command, tc.args...)
			if err != nil || !strings.Contains(out, "winner") {
				t.Fatalf("provision returned %q (%v)", out, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(posts) != 2 || !bytes.Equal(posts[0], posts[1]) ||
				(tc.from != "" && !bytes.Contains(posts[0], []byte(`"from":"base"`))) {
				t.Fatalf("requests did not replay the same operation: %q", posts)
			}
			if len(waits) != 1 || waits[0] < tc.minimum || !strings.Contains(logs, "waiting for capacity: temporarily full; retrying...") {
				t.Fatalf("expected a reported wait of at least %s; got %v and %q", tc.minimum, waits, logs)
			}
		})
	}
}

func TestProvisionCapacityDeadlineReturnsRefusal(t *testing.T) {
	t.Setenv("BHATTI_WAIT_CAPACITY", "")
	setCLIFlagForTest(t, snapshotResumeCmd, "wait-capacity", "20ms")
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"code":"quota_exceeded","error":"sandbox limit reached (12/12)"}`)
	}))
	defer srv.Close()
	useTestAPI(t, srv.URL)
	_, logs, err := provisionCLIForTest(t, snapshotResumeCmd, "base")
	if err == nil || !strings.Contains(err.Error(), "429 Too Many Requests: sandbox limit reached (12/12)") ||
		!strings.Contains(logs, "waiting for capacity: sandbox limit reached (12/12)") || attempts.Load() != 1 {
		t.Fatalf("deadline: %d attempts, err=%v, stderr=%q", attempts.Load(), err, logs)
	}
}

func TestProvisionDeadlineReturnsLatestRefusal(t *testing.T) {
	t.Setenv("BHATTI_WAIT_CAPACITY", "15m")
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"code":"capacity_unavailable","error":"all nodes full"}`)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"code":"quota_exceeded","error":"sandbox limit reached (12/12)"}`)
	}))
	defer srv.Close()
	useTestAPI(t, srv.URL)
	oldSleep := sleepForCapacity
	t.Cleanup(func() { sleepForCapacity = oldSleep })
	sleepForCapacity = func(_ context.Context, _ time.Duration) error {
		if attempts.Load() == 1 {
			return nil
		}
		return context.DeadlineExceeded
	}
	_, _, err := provisionCLIForTest(t, snapshotResumeCmd, "base")
	if attempts.Load() != 2 || err == nil || !strings.Contains(err.Error(), "429 Too Many Requests: sandbox limit reached (12/12)") {
		t.Fatalf("deadline after two different refusals: %d attempts, err=%v", attempts.Load(), err)
	}
}

func TestProvisionOnlyRetriesAdmissionRefusalsWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name, env, code string
		status          int
	}{
		{"default does not retry quota", "", "quota_exceeded", 429},
		{"conflict", "15m", "name_conflict", 409},
		{"invalid request", "15m", "quota_exceeded", 400},
		{"rate limiter", "15m", "rate_limited", 429},
		{"unavailable owner", "15m", "node_unavailable", 503},
		{"internal error", "15m", "capacity_unavailable", 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BHATTI_WAIT_CAPACITY", tc.env)
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `{"code":%q,"error":"original error"}`, tc.code)
					return
				}
				w.WriteHeader(http.StatusCreated)
				io.WriteString(w, `{"id":"vm2","name":"unexpected"}`)
			}))
			defer srv.Close()
			useTestAPI(t, srv.URL)
			_, logs, err := provisionCLIForTest(t, createCmd)
			if attempts.Load() != 1 || err == nil || !strings.Contains(err.Error(), "original error") || logs != "" {
				t.Fatalf("%d attempts, err=%v, stderr=%q, want one attempt and original error", attempts.Load(), err, logs)
			}
		})
	}
}

func TestProvisionCapacityEnvAndFlag(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":"vm1","name":"healthy"}`)
	}))
	defer srv.Close()
	useTestAPI(t, srv.URL)
	for _, env := range []string{"15", "tomorrow", "-1s"} {
		t.Setenv("BHATTI_WAIT_CAPACITY", env)
		if _, _, err := provisionCLIForTest(t, createCmd); err == nil || !strings.Contains(err.Error(), "BHATTI_WAIT_CAPACITY") || attempts.Load() != 0 {
			t.Fatalf("BHATTI_WAIT_CAPACITY=%q: %d requests, err=%v", env, attempts.Load(), err)
		}
	}
	setCLIFlagForTest(t, createCmd, "wait-capacity", "0")
	if _, _, err := provisionCLIForTest(t, createCmd); err != nil || attempts.Load() != 1 {
		t.Fatalf("--wait-capacity 0 did not override invalid env: %d requests, err=%v", attempts.Load(), err)
	}
}

func TestCreateRecoversLostResponseBySameName(t *testing.T) {
	for _, truncated := range []bool{false, true} {
		t.Run(fmt.Sprintf("truncated=%t", truncated), func(t *testing.T) {
			t.Setenv("BHATTI_WAIT_CAPACITY", "15m")
			var mu sync.Mutex
			var firstBody []byte
			var savedName string
			var attempts int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read create request: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				attempts++
				if attempts == 1 {
					firstBody = body
					var req struct{ Name string }
					if err := json.Unmarshal(body, &req); err != nil || req.Name == "" {
						t.Errorf("create lacked a stable name: %s (%v)", body, err)
					}
					savedName = req.Name
					conn, buf, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Errorf("hijack: %v", err)
						return
					}
					if truncated {
						buf.WriteString("HTTP/1.1 201 Created\r\nContent-Length: 128\r\n\r\n{\"id\":")
						buf.Flush()
					}
					conn.Close()
					return
				}
				if !bytes.Equal(body, firstBody) || savedName == "" || r.Header.Get("X-Bhatti-Create-Replay") != "true" {
					w.WriteHeader(http.StatusConflict)
					io.WriteString(w, `{"error":"different create"}`)
					return
				}
				w.Header().Set("X-Bhatti-Existing", "true")
				fmt.Fprintf(w, `{"id":"committed","name":%q}`, savedName)
			}))
			defer srv.Close()
			useTestAPI(t, srv.URL)
			out, _, err := provisionCLIForTest(t, createCmd)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || attempts != 2 || !strings.Contains(out, "sandbox/"+savedName+" unchanged (already exists)") {
				t.Fatalf("lost response: %d requests, stdout=%q, err=%v", attempts, out, err)
			}
		})
	}
}
