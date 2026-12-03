package main

import (
	"testing"
	"time"
)

func TestSummarizeHostWindow(t *testing.T) {
	start := time.Unix(100, 0)
	end := start.Add(3 * time.Second)
	samples := []hostWindowSample{
		{start.Add(-time.Nanosecond), 1, 100, true},
		{start, 8192, 80, true},
		{start.Add(time.Second), 4096, 0, false},
		{end, 6144, 20, true},
		{end.Add(time.Nanosecond), 0, 100, true},
	}
	got := summarizeHostWindow(samples, start, end)
	for _, check := range []struct {
		name string
		got  *float64
		want float64
	}{
		{"CPU p50", got.CPUBusyP50Pct, 20},
		{"CPU max", got.CPUBusyMaxPct, 80},
		{"min MemAvailable", got.MinMemAvailableMiB, 4096},
	} {
		if check.got == nil {
			t.Errorf("%s not reported", check.name)
		} else if *check.got != check.want {
			t.Errorf("%s = %v; want %v", check.name, *check.got, check.want)
		}
	}

	got = summarizeHostWindow([]hostWindowSample{{start, 0, 0, false}}, start, end)
	if got.CPUBusyP50Pct != nil || got.CPUBusyMaxPct != nil || got.MinMemAvailableMiB == nil || *got.MinMemAvailableMiB != 0 {
		t.Error("window without a CPU delta must still report measured zero MemAvailable without inventing CPU statistics")
	}
}
