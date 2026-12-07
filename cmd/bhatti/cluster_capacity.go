package main

import (
	"context"
	"log/slog"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type memberCapacity struct {
	threads, memoryMB          int
	vcpuBudget, memoryBudgetMB int
}

func calculateMemberCapacity(threads, memoryMB int, limits pkg.AdmissionConfig) memberCapacity {
	// Guest vCPUs are not dedicated threads; admit light oversubscription by default.
	cpu, memory := 2*threads, max(0, memoryMB-max((memoryMB+19)/20, 1024))
	if limits.VCPUs > 0 {
		// Capacity is advertised in whole vCPUs; never round an operator's
		// configured cap up.
		if limits.VCPUs >= float64(math.MaxInt) {
			cpu = math.MaxInt
		} else {
			cpu = int(limits.VCPUs)
		}
	}
	if limits.MemoryMB > 0 {
		memory = limits.MemoryMB
	}
	return memberCapacity{threads: threads, memoryMB: memoryMB, vcpuBudget: cpu, memoryBudgetMB: memory}
}

func hostMemoryMB() int {
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			value, ok := strings.CutPrefix(line, "MemTotal:")
			if !ok {
				continue
			}
			fields := strings.Fields(value)
			if len(fields) == 2 && fields[1] == "kB" {
				if kb, err := strconv.Atoi(fields[0]); err == nil && kb >= 1024 {
					return kb / 1024
				}
			}
			break
		}
	}
	// The fallback keeps local development usable without treating unknown
	// memory as unlimited; the operator can override the budget.
	return 4 * 1024
}

type capacityAdvertiser struct {
	path              string
	configFile        os.FileInfo
	current, reported memberCapacity
}

func newCapacityAdvertiser(cfg *pkg.Config) capacityAdvertiser {
	return capacityAdvertiser{
		path: cfg.ConfigPath, current: calculateMemberCapacity(runtime.NumCPU(), hostMemoryMB(), cfg.Admission),
	}
}

func (a *capacityAdvertiser) refresh(ctx context.Context, st *store.Store, name string) {
	if a.path != "" {
		if info, err := os.Stat(a.path); err == nil && (a.configFile == nil || !os.SameFile(info, a.configFile) ||
			!info.ModTime().Equal(a.configFile.ModTime()) || info.Size() != a.configFile.Size()) {
			a.configFile = info
			limits, err := loadCapacityLimits(a.path)
			if err != nil {
				slog.Warn("cluster.capacity_config_invalid", "node", name, "error", err)
			} else {
				a.current = calculateMemberCapacity(a.current.threads, a.current.memoryMB, limits)
			}
		}
	}
	if a.current == a.reported {
		return
	}
	db, build, err := st.PendingMigrations(ctx)
	if err != nil || db != build {
		return
	}
	c := a.current
	if err := st.SetMemberCapacity(ctx, name, c.threads, c.memoryMB, c.vcpuBudget, c.memoryBudgetMB); err != nil {
		slog.Debug("cluster.capacity_advertise_failed", "node", name, "error", err)
		return
	}
	a.reported = c
}

func loadCapacityLimits(path string) (pkg.AdmissionConfig, error) {
	var cfg struct {
		Admission pkg.AdmissionConfig `yaml:"admission"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg.Admission, err
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg.Admission, err
	}
	return cfg.Admission, cfg.Admission.Validate()
}

func expireReservationLeases(ctx context.Context, st *store.Store, at time.Time) {
	ctx = store.WithTime(ctx, at)
	pending, err := st.HasExpiredReservations(ctx)
	if err == nil && pending {
		err = st.ExpireReservations(ctx)
	}
	if err != nil {
		slog.Debug("cluster.reservation_expiry_failed", "error", err)
	}
}
