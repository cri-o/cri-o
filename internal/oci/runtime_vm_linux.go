//go:build linux

package oci

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	cgroupsV1 "github.com/containerd/cgroups/stats/v1"
	cgroupsV2 "github.com/containerd/cgroups/v2/stats"
	"github.com/containerd/containerd/api/runtime/task/v2"
	"github.com/containerd/typeurl"
	"github.com/opencontainers/cgroups"

	"github.com/cri-o/cri-o/internal/lib/stats"
	"github.com/cri-o/cri-o/internal/log"
)

// CgroupStats provides cgroup statistics of a container.
func (r *runtimeVM) CgroupStats(
	ctx context.Context,
	c *Container,
	_ string,
) (*stats.CgroupStats, error) {
	log.Debugf(ctx, "RuntimeVM.CgroupStats() start")
	defer log.Debugf(ctx, "RuntimeVM.CgroupStats() end")

	// Do not take opLock: a stop holds it for its whole grace period, which
	// would stall the stats collection of every container on the node. The
	// shim serves concurrent requests, so only the client needs to be read
	// under the runtime lock. The caller holds the stats server lock, so a
	// slow shim must not hold the call open for long either.
	r.Lock()
	taskService := r.task
	r.Unlock()

	if taskService == nil {
		return nil, fmt.Errorf("runtime shim of container %s is not connected", c.ID())
	}

	resp, err := r.shimStats(ctx, taskService, c.ID())
	if err != nil {
		return nil, err
	}

	if resp == nil {
		return nil, errors.New("could not retrieve container stats")
	}

	statsData, err := typeurl.UnmarshalAny(resp.GetStats())
	if err != nil {
		return nil, err
	}

	// We can't assume the version of metrics we will get based on the host system,
	// because the guest VM may be using a different version.
	// Trying to retrieve the V1 metrics first, and if it fails, try the v2

	m, ok := statsData.(*cgroupsV1.Metrics)
	if ok {
		return metricsV1ToCgroupStats(ctx, m)
	} else {
		m, ok := statsData.(*cgroupsV2.Metrics)
		if ok {
			return metricsV2ToCgroupStats(ctx, m)
		} else {
			return nil, errors.New("unknown stats type")
		}
	}
}

func (r *runtimeVM) DiskStats(
	ctx context.Context,
	c *Container,
	_ string,
) (*stats.DiskStats, error) {
	return &stats.DiskStats{}, nil
}

// metricsV1ToCgroupStats converts cgroups v1 metrics returned by a VM runtime
// into the stats consumed by CRI-O.
//
// The metrics come from a runtime process over RPC, so any optional sub-struct
// may be missing. Memory, its usage, CPU and its usage are required because the
// CRI response is derived from them; a missing required section is reported as
// an error so the caller can skip the container. Every other section is
// optional and is reported as its zero value.
func metricsV1ToCgroupStats(ctx context.Context, m *cgroupsV1.Metrics) (*stats.CgroupStats, error) {
	if m == nil {
		return nil, errors.New("vm runtime returned empty cgroups v1 stats")
	}

	if m.Memory == nil {
		return nil, errors.New("vm runtime cgroups v1 stats are missing memory")
	}

	if m.Memory.Usage == nil {
		return nil, errors.New("vm runtime cgroups v1 stats are missing memory usage")
	}

	if m.CPU == nil {
		return nil, errors.New("vm runtime cgroups v1 stats are missing cpu")
	}

	if m.CPU.Usage == nil {
		return nil, errors.New("vm runtime cgroups v1 stats are missing cpu usage")
	}

	var missing []string

	hugetlbStats := map[string]cgroups.HugetlbStats{}

	for i, hugetlb := range m.Hugetlb {
		if hugetlb == nil {
			missing = append(missing, fmt.Sprintf("hugetlb[%d]", i))

			continue
		}

		hugetlbStats[hugetlb.Pagesize] = cgroups.HugetlbStats{
			Usage:    hugetlb.Usage,
			MaxUsage: hugetlb.Max,
		}
	}

	cpuStats := cgroups.CpuStats{
		CpuUsage: cgroups.CpuUsage{
			TotalUsage:        m.CPU.Usage.Total,
			PercpuUsage:       m.CPU.Usage.PerCPU,
			UsageInKernelmode: m.CPU.Usage.Kernel,
			UsageInUsermode:   m.CPU.Usage.User,
		},
	}

	if m.CPU.Throttling == nil {
		missing = append(missing, "cpu.throttling")
	} else {
		cpuStats.ThrottlingData = cgroups.ThrottlingData{
			Periods:          m.CPU.Throttling.Periods,
			ThrottledPeriods: m.CPU.Throttling.ThrottledPeriods,
			ThrottledTime:    m.CPU.Throttling.ThrottledTime,
		}
	}

	if m.Memory.Swap == nil {
		missing = append(missing, "memory.swap")
	}

	if m.Memory.Kernel == nil {
		missing = append(missing, "memory.kernel")
	}

	if m.Memory.KernelTCP == nil {
		missing = append(missing, "memory.kernel_tcp")
	}

	pidsStats := cgroups.PidsStats{}

	if m.Pids == nil {
		missing = append(missing, "pids")
	} else {
		pidsStats = cgroups.PidsStats{
			Current: m.Pids.Current,
			Limit:   m.Pids.Limit,
		}
	}

	logMissingOptionalSections(ctx, missing)

	memStats := map[string]uint64{
		"total_inactive_file": m.Memory.TotalInactiveFile,
		"total_rss":           m.Memory.RSS,
		"mapped_file":         m.Memory.MappedFile,
		"total_mapped_file":   m.Memory.TotalMappedFile,
	}

	return &stats.CgroupStats{
		Stats: cgroups.Stats{
			CpuStats: cpuStats,
			MemoryStats: cgroups.MemoryStats{
				Cache: m.Memory.Cache,
				Usage: cgroups.MemoryData{
					Usage:    m.Memory.Usage.Usage,
					MaxUsage: m.Memory.Usage.Max,
					Failcnt:  m.Memory.Usage.Failcnt,
					Limit:    m.Memory.Usage.Limit,
				},
				SwapUsage:      v1MemoryData(m.Memory.Swap),
				KernelUsage:    v1MemoryUsage(m.Memory.Kernel),
				KernelTCPUsage: v1MemoryUsage(m.Memory.KernelTCP),
				Stats:          memStats,
			},
			PidsStats:    pidsStats,
			HugetlbStats: hugetlbStats,
		},
		SystemNano: time.Now().UnixNano(),
	}, nil
}

func metricsV2ToCgroupStats(ctx context.Context, m *cgroupsV2.Metrics) (*stats.CgroupStats, error) {
	if m == nil {
		return nil, errors.New("vm runtime returned empty cgroups v2 stats")
	}

	if m.Memory == nil {
		return nil, errors.New("vm runtime cgroups v2 stats are missing memory")
	}

	if m.CPU == nil {
		return nil, errors.New("vm runtime cgroups v2 stats are missing cpu")
	}

	var missing []string

	hugetlbStats := map[string]cgroups.HugetlbStats{}

	for i, hugetlb := range m.Hugetlb {
		if hugetlb == nil {
			missing = append(missing, fmt.Sprintf("hugetlb[%d]", i))

			continue
		}

		hugetlbStats[hugetlb.Pagesize] = cgroups.HugetlbStats{
			Usage:    hugetlb.Current,
			MaxUsage: hugetlb.Max,
		}
	}

	cpuStats := cgroups.CpuStats{
		CpuUsage: cgroups.CpuUsage{
			TotalUsage:        m.CPU.UsageUsec * 1000,
			UsageInKernelmode: m.CPU.SystemUsec * 1000,
			UsageInUsermode:   m.CPU.UserUsec * 1000,
		},
		ThrottlingData: cgroups.ThrottlingData{
			Periods:          m.CPU.NrPeriods,
			ThrottledPeriods: m.CPU.NrThrottled,
			ThrottledTime:    m.CPU.ThrottledUsec * 1000,
		},
	}

	pidsStats := cgroups.PidsStats{}

	if m.Pids == nil {
		missing = append(missing, "pids")
	} else {
		pidsStats = cgroups.PidsStats{
			Current: m.Pids.Current,
			Limit:   m.Pids.Limit,
		}
	}

	logMissingOptionalSections(ctx, missing)

	// For cgroup v2, create the Stats map with the appropriate keys
	memStats := map[string]uint64{
		"inactive_file": m.Memory.InactiveFile,
		"anon":          m.Memory.Anon,
		"file_mapped":   m.Memory.FileMapped,
		"pgfault":       m.Memory.Pgfault,
		"pgmajfault":    m.Memory.Pgmajfault,
	}

	return &stats.CgroupStats{
		Stats: cgroups.Stats{
			CpuStats: cpuStats,
			MemoryStats: cgroups.MemoryStats{
				Cache: m.Memory.File,
				Usage: cgroups.MemoryData{
					Usage: m.Memory.Usage,
					Limit: m.Memory.UsageLimit,
				},
				// Match libcontainer: SwapUsage is mem+swap, SwapOnlyUsage is swap.
				SwapUsage: cgroups.MemoryData{
					Usage: m.Memory.Usage + m.Memory.SwapUsage,
					Limit: combinedLimit(m.Memory.UsageLimit, m.Memory.SwapLimit),
				},
				SwapOnlyUsage: cgroups.MemoryData{
					Usage: m.Memory.SwapUsage,
					Limit: m.Memory.SwapLimit,
				},
				KernelUsage: cgroups.MemoryData{
					Usage: m.Memory.KernelStack,
				},
				Stats: memStats,
			},
			PidsStats:    pidsStats,
			HugetlbStats: hugetlbStats,
		},
		SystemNano: time.Now().UnixNano(),
	}, nil
}

// v1MemoryData maps a cgroups v1 memory entry to cgroups.MemoryData,
// treating a missing entry as zero.
func v1MemoryData(entry *cgroupsV1.MemoryEntry) cgroups.MemoryData {
	if entry == nil {
		return cgroups.MemoryData{}
	}

	return cgroups.MemoryData{
		Usage:    entry.Usage,
		MaxUsage: entry.Max,
		Failcnt:  entry.Failcnt,
		Limit:    entry.Limit,
	}
}

// combinedLimit adds the memory and swap limits, keeping unlimited.
func combinedLimit(memLimit, swapLimit uint64) uint64 {
	if memLimit == math.MaxUint64 || swapLimit == math.MaxUint64 {
		return math.MaxUint64
	}

	return memLimit + swapLimit
}

// v1MemoryUsage maps a cgroups v1 memory entry to the usage-only
// cgroups.MemoryData that the kernel and kernel TCP sections use.
func v1MemoryUsage(entry *cgroupsV1.MemoryEntry) cgroups.MemoryData {
	if entry == nil {
		return cgroups.MemoryData{}
	}

	return cgroups.MemoryData{Usage: entry.Usage}
}

// logMissingOptionalSections records optional sections a VM runtime left out,
// so a broken payload can still be diagnosed. They are zero-filled in the
// response.
func logMissingOptionalSections(ctx context.Context, missing []string) {
	if len(missing) == 0 {
		return
	}

	log.Debugf(
		ctx,
		"VM runtime stats are missing optional sections: %s",
		strings.Join(missing, ", "),
	)
}

// shimStats asks the shim for the stats of the container and returns once the
// shim answers or shimStatsTimeout passes. The ttrpc client writes a request
// before it looks at the context, so a shim which stops reading can block the
// RPC beyond its deadline. The RPC therefore runs in its own goroutine, and
// only one at a time, so that a stuck shim does not pile up goroutines.
func (r *runtimeVM) shimStats(
	ctx context.Context, taskService task.TaskService, id string,
) (*task.StatsResponse, error) {
	if !r.statsInFlight.CompareAndSwap(false, true) {
		return nil, fmt.Errorf(
			"previous stats request to the runtime shim of container %s has not returned yet", id,
		)
	}

	statsCtx, statsCancel := shimStatsContext(ctx)
	defer statsCancel()

	type statsResult struct {
		resp *task.StatsResponse
		err  error
	}

	done := make(chan statsResult, 1)

	go func() {
		resp, err := taskService.Stats(statsCtx, &task.StatsRequest{ID: id})

		// Before the result, so that a following call does not see the
		// returned RPC as still in flight.
		r.statsInFlight.Store(false)

		done <- statsResult{resp, err}
	}()

	select {
	case res := <-done:
		return res.resp, shimRPCError(res.err)
	case <-statsCtx.Done():
		return nil, fmt.Errorf(
			"stats request to the runtime shim of container %s: %w",
			id,
			statsCtx.Err(),
		)
	}
}
