package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

const (
	waitCapacityFlag = "wait-capacity"
	waitCapacityEnv  = "BHATTI_WAIT_CAPACITY"
)

func addWaitCapacityFlag(cmd *cobra.Command) {
	cmd.Flags().Duration(waitCapacityFlag, 0, "How long to wait for sandbox quota or host capacity (overrides BHATTI_WAIT_CAPACITY; 0 disables)")
}

func capacityWaitDuration(cmd *cobra.Command) (time.Duration, error) {
	if cmd.Flags().Changed(waitCapacityFlag) {
		wait, _ := cmd.Flags().GetDuration(waitCapacityFlag)
		if wait < 0 {
			return 0, fmt.Errorf("--%s must not be negative", waitCapacityFlag)
		}
		return wait, nil
	}
	value := os.Getenv(waitCapacityEnv)
	if value == "" {
		return 0, nil
	}
	wait, err := time.ParseDuration(value)
	if err != nil || wait < 0 {
		return 0, fmt.Errorf("%s must be a nonnegative duration (e.g. 15m), got %q", waitCapacityEnv, value)
	}
	return wait, nil
}

// postSandbox is only used by create (including --from) and snapshot resume.
func postSandbox(cmd *cobra.Command, path string, body map[string]any, result any) (bool, error) {
	budget, err := capacityWaitDuration(cmd)
	if err != nil {
		return false, err
	}
	create := path == "/sandboxes"
	if create && budget > 0 && body["name"] == "" {
		// The server's name reservation is the replay key. Give even an
		// unnamed create one stable name before the request can reach it.
		body["name"] = "sandbox-" + strings.ToLower(rand.Text())
	}
	parent := cmd.Context()
	ctx := parent
	req, err := newAPIRequest(ctx, http.MethodPost, path, body)
	if err != nil {
		return false, err
	}
	var client *http.Client
	if budget == 0 {
		client = httpClient()
	} else {
		// The opt-in policy owns retries so the shared transport cannot
		// consume an admission response (or retry another code) first.
		client = &http.Client{Transport: timedAPITransport()}
	}

	var lastErr error
	var nextNotice time.Time
	backoff := 2 * time.Second
	replayed := false
	for {
		resp, err := client.Do(req)
		var refusal *apiError
		var after string
		retryCapacity := false
		if err == nil {
			checkServerVersion(resp)
			if resp.StatusCode < 400 {
				err = json.NewDecoder(resp.Body).Decode(result)
				resp.Body.Close()
				if err == nil {
					return resp.Header.Get("X-Bhatti-Existing") == "true", nil
				}
			} else {
				refusal = apiErrorFromResponse(resp)
				resp.Body.Close()
				err = refusal
				if create {
					err = errors.New(refusal.status + ": " + refusal.message)
				}
				if budget > 0 {
					retryCapacity = (resp.StatusCode == http.StatusTooManyRequests && refusal.code == "quota_exceeded") ||
						(resp.StatusCode == http.StatusServiceUnavailable && refusal.code == "capacity_unavailable")
					after = resp.Header.Get("Retry-After")
				}
			}
		}
		if err := parent.Err(); err != nil {
			return false, err
		}
		if lastErr != nil && ctx.Err() != nil && !retryCapacity && (refusal == nil || refusal.message == "") {
			return false, lastErr
		}
		if !retryCapacity && (budget == 0 || !create || replayed || refusal != nil || !lostCreateResponse(err)) {
			return false, err
		}
		if lastErr == nil {
			// A successful first boot need not fit into the retry budget.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(parent, budget)
			defer cancel()
		}
		lastErr = err
		if retryCapacity {
			if err := waitForCapacity(ctx, cmd.ErrOrStderr(), capacityRetryDelay(backoff, after), refusal.message, &nextNotice); err != nil {
				if parent.Err() != nil {
					return false, parent.Err()
				}
				return false, lastErr
			}
			backoff = min(2*backoff, 20*time.Second)
		} else {
			replayed = true
		}
		req = req.Clone(ctx)
		req.Body, _ = req.GetBody() // the JSON request is backed by a bytes.Reader
		if replayed {
			req.Header.Set("X-Bhatti-Create-Replay", "true")
		}
	}
}

func lostCreateResponse(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func capacityRetryDelay(backoff time.Duration, retryAfter string) time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	delay := backoff - mathrand.N(backoff/8)
	retryAfter = strings.TrimSpace(retryAfter)
	var after time.Duration
	if secs, err := strconv.ParseUint(retryAfter, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if secs > uint64(maxDuration/time.Second) {
			return maxDuration
		}
		after = time.Duration(secs) * time.Second
	} else if date, err := http.ParseTime(retryAfter); err == nil {
		after = time.Until(date)
	}
	if after > delay {
		// Retry-After is a lower bound, not a replacement for backoff.
		return after + min(mathrand.N(250*time.Millisecond), maxDuration-after)
	}
	return delay
}

func waitForCapacity(ctx context.Context, stderr io.Writer, delay time.Duration, message string, nextNotice *time.Time) error {
	for delay > 0 {
		now := time.Now()
		if !now.Before(*nextNotice) {
			fmt.Fprintf(stderr, "waiting for capacity: %s; retrying...\n", message)
			*nextNotice = now.Add(time.Minute)
		}
		part := min(delay, nextNotice.Sub(now))
		if err := sleepForCapacity(ctx, part); err != nil {
			return err
		}
		delay -= part
	}
	return nil
}
