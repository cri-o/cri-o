//go:build linux

package oci

import (
	"context"
	"strings"
	"testing"

	cgroupsV1 "github.com/containerd/cgroups/stats/v1"
	cgroupsV2 "github.com/containerd/cgroups/v2/stats"
	"github.com/opencontainers/cgroups"

	"github.com/cri-o/cri-o/internal/lib/stats"
)

func fullV1Metrics() *cgroupsV1.Metrics {
	return &cgroupsV1.Metrics{
		Hugetlb: []*cgroupsV1.HugetlbStat{{
			Pagesize: "2MB",
			Usage:    4096,
			Max:      8192,
		}},
		Pids: &cgroupsV1.PidsStat{
			Current: 2,
			Limit:   100,
		},
		CPU: &cgroupsV1.CPUStat{
			Usage: &cgroupsV1.CPUUsage{
				Total:  1000,
				Kernel: 400,
				User:   600,
				PerCPU: []uint64{500, 500},
			},
			Throttling: &cgroupsV1.Throttle{
				Periods:          10,
				ThrottledPeriods: 2,
				ThrottledTime:    100,
			},
		},
		Memory: &cgroupsV1.MemoryStat{
			Cache:             1,
			RSS:               2,
			MappedFile:        3,
			TotalMappedFile:   4,
			TotalInactiveFile: 5,
			Usage: &cgroupsV1.MemoryEntry{
				Usage:   100,
				Max:     200,
				Failcnt: 1,
				Limit:   300,
			},
			Swap: &cgroupsV1.MemoryEntry{
				Usage:   10,
				Max:     20,
				Failcnt: 1,
				Limit:   30,
			},
			Kernel: &cgroupsV1.MemoryEntry{Usage: 6},
			KernelTCP: &cgroupsV1.MemoryEntry{
				Usage: 7,
			},
		},
	}
}

func fullV2Metrics() *cgroupsV2.Metrics {
	return &cgroupsV2.Metrics{
		Hugetlb: []*cgroupsV2.HugeTlbStat{{
			Pagesize: "2MB",
			Current:  4096,
			Max:      8192,
		}},
		Pids: &cgroupsV2.PidsStat{
			Current: 2,
			Limit:   100,
		},
		CPU: &cgroupsV2.CPUStat{
			UsageUsec:     1000,
			UserUsec:      400,
			SystemUsec:    600,
			NrPeriods:     10,
			NrThrottled:   2,
			ThrottledUsec: 100,
		},
		Memory: &cgroupsV2.MemoryStat{
			Anon:         1,
			File:         2,
			KernelStack:  3,
			InactiveFile: 4,
			FileMapped:   5,
			Pgfault:      6,
			Pgmajfault:   7,
			Usage:        8,
			UsageLimit:   9,
			SwapUsage:    10,
			SwapLimit:    11,
		},
	}
}

func TestMetricsV1ToCgroupStats(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*cgroupsV1.Metrics)
		wantErr string
		check   func(*testing.T, *stats.CgroupStats)
	}{
		{
			name: "full payload is converted unchanged",
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.CpuStats.CpuUsage.TotalUsage != 1000 {
					t.Errorf("TotalUsage = %d, want 1000", got.CpuStats.CpuUsage.TotalUsage)
				}

				if len(got.CpuStats.CpuUsage.PercpuUsage) != 2 {
					t.Errorf(
						"PercpuUsage = %v, want two entries",
						got.CpuStats.CpuUsage.PercpuUsage,
					)
				}

				if got.CpuStats.ThrottlingData.Periods != 10 {
					t.Errorf(
						"ThrottlingData.Periods = %d, want 10",
						got.CpuStats.ThrottlingData.Periods,
					)
				}

				if got.MemoryStats.Usage.Usage != 100 || got.MemoryStats.Usage.Limit != 300 {
					t.Errorf("Usage = %+v, want usage 100 limit 300", got.MemoryStats.Usage)
				}

				if got.MemoryStats.SwapUsage.Usage != 10 || got.MemoryStats.SwapUsage.Limit != 30 {
					t.Errorf("SwapUsage = %+v, want usage 10 limit 30", got.MemoryStats.SwapUsage)
				}

				if got.MemoryStats.KernelUsage.Usage != 6 ||
					got.MemoryStats.KernelUsage.MaxUsage != 0 {
					t.Errorf("KernelUsage = %+v, want usage-only 6", got.MemoryStats.KernelUsage)
				}

				if got.MemoryStats.KernelTCPUsage.Usage != 7 {
					t.Errorf(
						"KernelTCPUsage.Usage = %d, want 7",
						got.MemoryStats.KernelTCPUsage.Usage,
					)
				}

				if got.MemoryStats.Stats["total_inactive_file"] != 5 {
					t.Errorf(
						"total_inactive_file = %d, want 5",
						got.MemoryStats.Stats["total_inactive_file"],
					)
				}

				if got.PidsStats.Current != 2 || got.PidsStats.Limit != 100 {
					t.Errorf("PidsStats = %+v, want current 2 limit 100", got.PidsStats)
				}

				if got.HugetlbStats["2MB"].Usage != 4096 {
					t.Errorf("HugetlbStats[2MB] = %+v, want usage 4096", got.HugetlbStats["2MB"])
				}

				if got.SystemNano == 0 {
					t.Error("SystemNano is zero")
				}
			},
		},
		{
			name:    "nil memory is an error",
			mutate:  func(m *cgroupsV1.Metrics) { m.Memory = nil },
			wantErr: "missing memory",
		},
		{
			name:    "nil memory usage is an error",
			mutate:  func(m *cgroupsV1.Metrics) { m.Memory.Usage = nil },
			wantErr: "missing memory usage",
		},
		{
			name:    "nil cpu is an error",
			mutate:  func(m *cgroupsV1.Metrics) { m.CPU = nil },
			wantErr: "missing cpu",
		},
		{
			name:    "nil cpu usage is an error",
			mutate:  func(m *cgroupsV1.Metrics) { m.CPU.Usage = nil },
			wantErr: "missing cpu usage",
		},
		{
			name:   "nil cpu throttling is zero",
			mutate: func(m *cgroupsV1.Metrics) { m.CPU.Throttling = nil },
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.CpuStats.ThrottlingData != (cgroups.ThrottlingData{}) {
					t.Errorf("ThrottlingData = %+v, want zero", got.CpuStats.ThrottlingData)
				}
			},
		},
		{
			name:   "nil memory swap is zero",
			mutate: func(m *cgroupsV1.Metrics) { m.Memory.Swap = nil },
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.MemoryStats.SwapUsage != (cgroups.MemoryData{}) {
					t.Errorf("SwapUsage = %+v, want zero", got.MemoryStats.SwapUsage)
				}
			},
		},
		{
			name:   "nil memory kernel is zero",
			mutate: func(m *cgroupsV1.Metrics) { m.Memory.Kernel = nil },
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.MemoryStats.KernelUsage != (cgroups.MemoryData{}) {
					t.Errorf("KernelUsage = %+v, want zero", got.MemoryStats.KernelUsage)
				}
			},
		},
		{
			name:   "nil memory kernel tcp is zero",
			mutate: func(m *cgroupsV1.Metrics) { m.Memory.KernelTCP = nil },
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.MemoryStats.KernelTCPUsage != (cgroups.MemoryData{}) {
					t.Errorf("KernelTCPUsage = %+v, want zero", got.MemoryStats.KernelTCPUsage)
				}
			},
		},
		{
			name:   "nil pids is zero",
			mutate: func(m *cgroupsV1.Metrics) { m.Pids = nil },
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.PidsStats != (cgroups.PidsStats{}) {
					t.Errorf("PidsStats = %+v, want zero", got.PidsStats)
				}
			},
		},
		{
			name: "nil hugetlb entry is skipped",
			mutate: func(m *cgroupsV1.Metrics) {
				m.Hugetlb = []*cgroupsV1.HugetlbStat{nil, m.Hugetlb[0]}
			},
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if len(got.HugetlbStats) != 1 {
					t.Errorf("HugetlbStats = %+v, want one entry", got.HugetlbStats)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			metrics := fullV1Metrics()
			if tt.mutate != nil {
				tt.mutate(metrics)
			}

			got, err := metricsV1ToCgroupStats(context.Background(), metrics)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
				}

				if got != nil {
					t.Fatalf("stats = %+v, want nil on error", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}

	t.Run("nil metrics is an error", func(t *testing.T) {
		t.Parallel()

		got, err := metricsV1ToCgroupStats(context.Background(), nil)
		if err == nil {
			t.Fatal("expected an error")
		}

		if got != nil {
			t.Fatalf("stats = %+v, want nil on error", got)
		}
	})
}

func TestMetricsV2ToCgroupStats(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*cgroupsV2.Metrics)
		wantErr string
		check   func(*testing.T, *stats.CgroupStats)
	}{
		{
			name: "full payload is converted unchanged",
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.CpuStats.CpuUsage.TotalUsage != 1_000_000 {
					t.Errorf("TotalUsage = %d, want 1000000", got.CpuStats.CpuUsage.TotalUsage)
				}

				if got.CpuStats.CpuUsage.UsageInKernelmode != 600_000 {
					t.Errorf(
						"UsageInKernelmode = %d, want 600000",
						got.CpuStats.CpuUsage.UsageInKernelmode,
					)
				}

				if got.CpuStats.ThrottlingData.ThrottledTime != 100_000 {
					t.Errorf(
						"ThrottledTime = %d, want 100000",
						got.CpuStats.ThrottlingData.ThrottledTime,
					)
				}

				if got.MemoryStats.Cache != 2 {
					t.Errorf("Cache = %d, want 2", got.MemoryStats.Cache)
				}

				if got.MemoryStats.Usage.Usage != 8 || got.MemoryStats.Usage.Limit != 9 {
					t.Errorf("Usage = %+v, want usage 8 limit 9", got.MemoryStats.Usage)
				}

				if got.MemoryStats.SwapUsage.Usage != 18 || got.MemoryStats.SwapUsage.Limit != 20 {
					t.Errorf("SwapUsage = %+v, want usage 18 limit 20", got.MemoryStats.SwapUsage)
				}

				if got.MemoryStats.SwapOnlyUsage.Usage != 10 ||
					got.MemoryStats.SwapOnlyUsage.Limit != 11 {
					t.Errorf(
						"SwapOnlyUsage = %+v, want usage 10 limit 11",
						got.MemoryStats.SwapOnlyUsage,
					)
				}

				if got.MemoryStats.KernelUsage.Usage != 3 {
					t.Errorf("KernelUsage.Usage = %d, want 3", got.MemoryStats.KernelUsage.Usage)
				}

				if got.MemoryStats.Stats["anon"] != 1 || got.MemoryStats.Stats["pgmajfault"] != 7 {
					t.Errorf("Stats = %+v, want anon 1 pgmajfault 7", got.MemoryStats.Stats)
				}

				if got.PidsStats.Current != 2 || got.PidsStats.Limit != 100 {
					t.Errorf("PidsStats = %+v, want current 2 limit 100", got.PidsStats)
				}

				if got.HugetlbStats["2MB"].Usage != 4096 {
					t.Errorf("HugetlbStats[2MB] = %+v, want usage 4096", got.HugetlbStats["2MB"])
				}

				if got.SystemNano == 0 {
					t.Error("SystemNano is zero")
				}
			},
		},
		{
			name:    "nil memory is an error",
			mutate:  func(m *cgroupsV2.Metrics) { m.Memory = nil },
			wantErr: "missing memory",
		},
		{
			name:    "nil cpu is an error",
			mutate:  func(m *cgroupsV2.Metrics) { m.CPU = nil },
			wantErr: "missing cpu",
		},
		{
			name:   "nil pids is zero",
			mutate: func(m *cgroupsV2.Metrics) { m.Pids = nil },
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if got.PidsStats != (cgroups.PidsStats{}) {
					t.Errorf("PidsStats = %+v, want zero", got.PidsStats)
				}
			},
		},
		{
			name: "nil hugetlb entry is skipped",
			mutate: func(m *cgroupsV2.Metrics) {
				m.Hugetlb = []*cgroupsV2.HugeTlbStat{nil, m.Hugetlb[0]}
			},
			check: func(t *testing.T, got *stats.CgroupStats) {
				t.Helper()

				if len(got.HugetlbStats) != 1 {
					t.Errorf("HugetlbStats = %+v, want one entry", got.HugetlbStats)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			metrics := fullV2Metrics()
			if tt.mutate != nil {
				tt.mutate(metrics)
			}

			got, err := metricsV2ToCgroupStats(context.Background(), metrics)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
				}

				if got != nil {
					t.Fatalf("stats = %+v, want nil on error", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}

	t.Run("nil metrics is an error", func(t *testing.T) {
		t.Parallel()

		got, err := metricsV2ToCgroupStats(context.Background(), nil)
		if err == nil {
			t.Fatal("expected an error")
		}

		if got != nil {
			t.Fatalf("stats = %+v, want nil on error", got)
		}
	})
}
