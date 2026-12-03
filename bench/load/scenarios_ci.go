package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	ciMeminfoPath = "/proc/meminfo"
	ciGuardPeriod = 5 * time.Second
	maxCmdTimeout = 24 * time.Hour // daemon's timeout_sec limit
)

type ciOptions struct {
	snapshot, command, abortFile string
	cmdTimeout, settle           time.Duration
	rounds                       int
	levels                       []int
	minMemAvailable              uint64
	skipMemoryGuard              bool
}

func (c *ciOptions) bindFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.snapshot, "snapshot", "", "existing memory snapshot name (required)")
	fs.StringVar(&c.command, "cmd", "", "guest command run through /bin/sh -c (required)")
	fs.IntVar(&c.rounds, "rounds", 1, "sequential repetitions of each concurrency level")
	fs.DurationVar(&c.cmdTimeout, "cmd-timeout", 30*time.Minute, "per-command timeout, up to 24h (instead of -timeout)")
	fs.DurationVar(&c.settle, "settle", 30*time.Second, "pause after cleanup between level-rounds")
	fs.Uint64Var(&c.minMemAvailable, "min-mem-available", 4096, "abort below this host MemAvailable threshold in MiB")
	fs.StringVar(&c.abortFile, "abort-file", "", "abort if this file exists")
}

func (c *ciOptions) validate(levels string) error {
	if strings.TrimSpace(c.snapshot) == "" || strings.TrimSpace(c.command) == "" {
		return errors.New("ci requires -snapshot and -cmd")
	}
	if c.rounds < 1 || c.settle < 0 {
		return errors.New("ci requires -rounds >= 1 and -settle >= 0")
	}
	if c.cmdTimeout <= 0 || c.cmdTimeout > maxCmdTimeout {
		return errors.New("-cmd-timeout must be positive and at most 24h")
	}
	var err error
	c.levels, err = parsePositiveLevels(levels)
	return err
}

func (c *ciOptions) checkGuard() error {
	if c.abortFile != "" {
		if _, err := os.Lstat(c.abortFile); err == nil {
			return errors.New("abort-file")
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check abort-file: %w", err)
		}
	}
	if c.skipMemoryGuard {
		return nil
	}
	data, err := os.ReadFile(ciMeminfoPath)
	if err != nil {
		return fmt.Errorf("memory guard: %w", err)
	}
	available, ok := meminfoKiB(data, "MemAvailable:")
	if !ok {
		return errors.New("memory guard: /proc/meminfo has no valid MemAvailable")
	}
	if available/1024 < c.minMemAvailable {
		return fmt.Errorf("MemAvailable %.3f MiB below %d MiB", float64(available)/1024, c.minMemAvailable)
	}
	return nil
}

func (r *run) ci() error {
	cfg := r.cfg.ci
	commandAPI := r.api.withTimeout(cfg.cmdTimeout)
	// Round up the daemon's whole-second timeout; the HTTP client enforces the exact bound.
	timeoutSec := int((cfg.cmdTimeout + time.Second - 1) / time.Second)
	argv := []string{"/bin/sh", "-c", cfg.command}
	execCmd := func(ctx context.Context, id string) error {
		_, err := commandAPI.execWithTimeout(ctx, id, timeoutSec, argv...)
		return err
	}

	batches := []ciBatchSummary{}
	defer func() { r.extra["batches"] = batches }()
	var errs []error
	abort := func(reason string) {
		r.extra["abort_reason"] = reason
		fmt.Printf("CI stopped: %s\n", reason)
	}
	for _, level := range cfg.levels {
		for i := range cfg.rounds {
			if len(batches) > 0 && cfg.settle > 0 {
				select {
				case <-time.After(cfg.settle):
				case <-r.ctx.Done():
				}
			}
			if err := r.ctx.Err(); err != nil {
				abort(err.Error())
				return errors.Join(append(errs, err)...)
			}
			if err := cfg.checkGuard(); err != nil {
				abort(err.Error())
				return errors.Join(append(errs, err)...)
			}

			batch, err := r.ciBatch(level, i+1, execCmd)
			batches = append(batches, batch)
			batch.print()
			if err != nil {
				errs = append(errs, err)
			}
			if batch.AbortReason != "" {
				abort(batch.AbortReason)
			}
			if batch.needsSweep {
				// A cancelled or failed response may have left a sandbox the client cannot identify by ID.
				ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
				err := r.cleanupSandboxes(ctx)
				cancel()
				if err != nil {
					return errors.Join(append(errs, err)...)
				}
			}
			if batch.AbortReason != "" {
				return errors.Join(errs...)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *run) ciBatch(level, round int, execCmd func(context.Context, string) error) (ciBatchSummary, error) {
	ctx, cancel := context.WithCancelCause(r.ctx)
	defer cancel(nil)
	done, guardDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(guardDone)
		ticker := time.NewTicker(ciGuardPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := r.cfg.ci.checkGuard(); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()

	// Destroy must still reach the daemon after cancellation, with the ordinary API timeout.
	cleanCtx := context.WithoutCancel(ctx)
	firstSample := len(r.samples)
	prefix := fmt.Sprintf("%s-ci-l%d-r%d-", r.prefix, level, round)
	if r.sampler != nil {
		r.sampler.startWindow()
	}
	results, start, wall := burst(level, func(i int) error {
		name := prefix + strconv.Itoa(i)
		resumeStart := time.Now()
		sb, err := r.api.resume(ctx, r.cfg.ci.snapshot, name)
		if err == nil && sb.ID == "" {
			err = errors.New("resume returned no sandbox id")
		}
		r.record("resume", resumeStart, err, nil)
		if err != nil {
			return err
		}
		r.track(sb.ID)
		if r.sampler != nil && sb.CreatedBy != "" && r.cfg.ownerID == "" {
			r.sampler.SetBenchOwner(sb.CreatedBy)
		}

		cmdStart := time.Now()
		cmdErr := execCmd(ctx, sb.ID)
		cmdEnd := time.Now()
		r.recordAt("cmd", cmdStart, ms(cmdEnd.Sub(cmdStart)), cmdErr, nil)
		r.recordAt("run", resumeStart, ms(cmdEnd.Sub(resumeStart)), cmdErr, nil)
		return errors.Join(cmdErr, r.destroyMeasured(cleanCtx, "destroy", sb.ID))
	})
	close(done)
	<-guardDone

	ops := summarize(r.samples[firstSample:], wall)
	out := ciBatchSummary{
		Level: level, Round: round, WallMS: ms(wall), Resume: ciOperation(ops["resume"]),
		Cmd: ciOperation(ops["cmd"]), Run: ciOperation(ops["run"]), needsSweep: ops["destroy"].OK != level,
	}
	if r.sampler != nil {
		out.Host = r.sampler.endWindow(start, start.Add(wall))
	}
	cause := context.Cause(ctx)
	if cause != nil {
		out.AbortReason = cause.Error()
	}
	batchErr := errors.Join(errors.Join(results...), cause)
	completed := 0
	for _, err := range results {
		if err == nil {
			completed++
		}
	}
	r.recordAt("batch_ci", start, out.WallMS, batchErr, map[string]float64{
		"level": float64(level), "round": float64(round), "requested": float64(level),
		"completed": float64(completed), "ops_per_s": float64(completed) / wall.Seconds(),
	})
	return out, batchErr
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

type ciBatchSummary struct {
	Level       int               `json:"level"`
	Round       int               `json:"round"`
	WallMS      float64           `json:"wall_ms"`
	Resume      ciOpSummary       `json:"resume"`
	Cmd         ciOpSummary       `json:"cmd"`
	Run         ciOpSummary       `json:"run"`
	Host        hostWindowSummary `json:"host"`
	AbortReason string            `json:"abort_reason,omitempty"`
	needsSweep  bool
}

type ciOpSummary struct {
	OK     int     `json:"ok"`
	Errors int     `json:"errors"`
	P50MS  float64 `json:"p50_ms"`
	P90MS  float64 `json:"p90_ms"`
	MaxMS  float64 `json:"max_ms"`
}

func ciOperation(op OpSummary) ciOpSummary {
	return ciOpSummary{op.OK, op.Count - op.OK, op.P50MS, op.P90MS, op.MaxMS}
}

func (b ciBatchSummary) print() {
	value := func(f *float64) string {
		if f == nil {
			return "-"
		}
		return fmt.Sprintf("%.2f", *f)
	}
	fmt.Printf("\nCI level %d round %d: wall %.2f ms, host CPU busy p50/max %s/%s %%, min MemAvailable %s MiB\n",
		b.Level, b.Round, b.WallMS, value(b.Host.CPUBusyP50Pct), value(b.Host.CPUBusyMaxPct), value(b.Host.MinMemAvailableMiB))
	fmt.Printf("%-8s %6s %6s %12s %12s %12s\n", "op", "ok", "err", "p50 ms", "p90 ms", "max ms")
	for _, row := range [...]struct {
		op string
		s  ciOpSummary
	}{{"resume", b.Resume}, {"cmd", b.Cmd}, {"run", b.Run}} {
		fmt.Printf("%-8s %6d %6d %12.2f %12.2f %12.2f\n", row.op, row.s.OK, row.s.Errors, row.s.P50MS, row.s.P90MS, row.s.MaxMS)
	}
}

type hostWindowSample struct {
	at                time.Time
	memAvailableMiB   float64
	cpuPercent        float64
	cpuDeltaAvailable bool
}

type hostWindowSummary struct {
	CPUBusyP50Pct      *float64 `json:"cpu_busy_p50_pct"`
	CPUBusyMaxPct      *float64 `json:"cpu_busy_max_pct"`
	MinMemAvailableMiB *float64 `json:"min_mem_available_mib"`
}

// summarizeHostWindow consumes samples, using their storage to sort valid CPU deltas.
func summarizeHostWindow(samples []hostWindowSample, start, end time.Time) hostWindowSummary {
	var out hostWindowSummary
	var minMem float64
	haveMem := false
	cpu := samples[:0]
	for _, s := range samples {
		if s.at.Before(start) || s.at.After(end) {
			continue
		}
		if !haveMem || s.memAvailableMiB < minMem {
			minMem, haveMem = s.memAvailableMiB, true
		}
		if s.cpuDeltaAvailable {
			cpu = append(cpu, s)
		}
	}
	if haveMem {
		out.MinMemAvailableMiB = &minMem
	}
	if len(cpu) > 0 {
		slices.SortFunc(cpu, func(a, b hostWindowSample) int { return cmp.Compare(a.cpuPercent, b.cpuPercent) })
		p50, maxCPU := cpu[nearestRankIndex(len(cpu), .50)].cpuPercent, cpu[len(cpu)-1].cpuPercent
		out.CPUBusyP50Pct, out.CPUBusyMaxPct = &p50, &maxCPU
	}
	return out
}
