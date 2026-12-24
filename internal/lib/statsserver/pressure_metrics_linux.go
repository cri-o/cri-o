package statsserver

import (
	"time"

	"github.com/opencontainers/cgroups"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/oci"
)

// generateContainerPressureMetrics generates metrics for pressure stalling events
// It returns PSI Total time in seconds for each pressure type.
// cAdvisor reports seconds, so we convert from microseconds here.
// https://github.com/google/cadvisor/pull/3649/files#diff-583dd1a38478c42e7ee4f90a9c3dfb5fd8a07b82f57d4ed24fa6a98a5951a4e7R1754
func generateContainerPressureMetrics(
	ctr *oci.Container,
	cpu *cgroups.CpuStats,
	memory *cgroups.MemoryStats,
	blkio *cgroups.BlkioStats,
) []*types.Metric {
	var metrics []*containerMetric

	if cpu != nil && cpu.PSI != nil {
		metrics = append(metrics,
			&containerMetric{
				desc: containerPressureCPUStalledSecondsTotal,
				valueFunc: func() metricValues {
					return metricValues{
						secondsCounter(cpu.PSI.Full.Total, time.Second/time.Microsecond),
					}
				},
			},
			&containerMetric{
				desc: containerPressureCPUWaitingSecondsTotal,
				valueFunc: func() metricValues {
					return metricValues{
						secondsCounter(cpu.PSI.Some.Total, time.Second/time.Microsecond),
					}
				},
			},
		)
	}

	if memory != nil && memory.PSI != nil {
		metrics = append(metrics,
			&containerMetric{
				desc: containerPressureMemoryStalledSecondsTotal,
				valueFunc: func() metricValues {
					return metricValues{
						secondsCounter(memory.PSI.Full.Total, time.Second/time.Microsecond),
					}
				},
			},
			&containerMetric{
				desc: containerPressureMemoryWaitingSecondsTotal,
				valueFunc: func() metricValues {
					return metricValues{
						secondsCounter(memory.PSI.Some.Total, time.Second/time.Microsecond),
					}
				},
			},
		)
	}

	if blkio != nil && blkio.PSI != nil {
		metrics = append(metrics,
			&containerMetric{
				desc: containerPressureIOStalledSecondsTotal,
				valueFunc: func() metricValues {
					return metricValues{
						secondsCounter(blkio.PSI.Full.Total, time.Second/time.Microsecond),
					}
				},
			},
			&containerMetric{
				desc: containerPressureIOWaitingSecondsTotal,
				valueFunc: func() metricValues {
					return metricValues{
						secondsCounter(blkio.PSI.Some.Total, time.Second/time.Microsecond),
					}
				},
			},
		)
	}

	return computeContainerMetrics(ctr, metrics)
}
