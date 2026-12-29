package statsserver

import (
	"time"

	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/pkg/config"
)

var (
	runtimeLabelKeys    = []string{"id", "image"}
	kubernetesLabelKeys = []string{"namespace", "pod", "container"}
	baseLabelKeys       = append(append([]string{}, runtimeLabelKeys...), kubernetesLabelKeys...)
)

type metricValue struct {
	value uint64
	// doubleValue carries the fractional value for metrics like *_seconds_total,
	// value keeps the truncated integer for kubelets without double_value support.
	doubleValue *types.DoubleValue
	labels      []string
	metricType  types.MetricType
}

type metricValues []metricValue

// secondsCounter returns a counter for a duration given in units per second
// (e.g. time.Second for nanoseconds), keeping sub-second precision.
func secondsCounter(v uint64, unitsPerSecond time.Duration, labels ...string) metricValue {
	return metricValue{
		value:       v / uint64(unitsPerSecond),
		doubleValue: &types.DoubleValue{Value: float64(v) / float64(unitsPerSecond)},
		labels:      labels,
		metricType:  types.MetricType_COUNTER,
	}
}

type containerMetric struct {
	desc      *types.MetricDescriptor
	valueFunc func() metricValues
}

type SandboxMetrics struct {
	metric *types.PodSandboxMetrics
}

func (s *SandboxMetrics) GetMetric() *types.PodSandboxMetrics {
	return s.metric
}

func NewSandboxMetrics(sb *sandbox.Sandbox) *SandboxMetrics {
	return &SandboxMetrics{
		metric: &types.PodSandboxMetrics{
			PodSandboxId:     sb.ID(),
			Metrics:          []*types.Metric{},
			ContainerMetrics: []*types.ContainerMetrics{},
		},
	}
}

var alwaysOnMetrics = []*types.MetricDescriptor{
	containerLastSeen,
}

var availableMetricDescriptors = map[string][]*types.MetricDescriptor{
	"": alwaysOnMetrics,
	config.CPUMetrics: {
		containerCpuUserSecondsTotal,
		containerCpuSystemSecondsTotal,
		containerCpuUsageSecondsTotal,
		containerCpuCfsPeriodsTotal,
		containerCpuCfsThrottledPeriodsTotal,
		containerCpuCfsThrottledSecondsTotal,
	},
	config.DiskMetrics: {
		containerFsInodesFree,
		containerFsInodesTotal,
		containerFsLimitBytes,
		containerFsUsageBytes,
	},
	config.DiskIOMetrics: {
		containerFsReadsBytesTotal,
		containerFsReadsTotal,
		containerFsWritesBytesTotal,
		containerFsWritesTotal,
		containerBlkioDeviceUsageTotal,
	},
	config.HugetlbMetrics: {
		containerHugetlbUsageBytes,
		containerHugetlbMaxUsageBytes,
	},
	config.MemoryMetrics: {
		containerMemoryCache,
		containerMemoryRss,
		containerMemoryKernelUsage,
		containerMemoryMappedFile,
		containerMemorySwap,
		containerMemoryFailcnt,
		containerMemoryUsageBytes,
		containerMemoryMaxUsageBytes,
		containerMemoryWorkingSetBytes,
		containerMemoryFailuresTotal,
		containerMemoryFileDirtyBytes,
		containerMemoryFileWritebackBytes,
		containerMemoryPgscanTotal,
		containerMemoryPgstealTotal,
		containerMemoryWorkingsetRefaultAnonTotal,
		containerMemoryWorkingsetRefaultFileTotal,
	},
	config.MemoryExtraMetrics: {
		containerMemoryActiveAnonBytes,
		containerMemoryInactiveAnonBytes,
		containerMemoryAnonTHPBytes,
		containerMemoryShmemTHPBytes,
		containerMemoryFileTHPBytes,
	},
	config.NetworkMetrics: {
		containerNetworkReceiveBytesTotal,
		containerNetworkReceivePacketsTotal,
		containerNetworkReceivePacketsDroppedTotal,
		containerNetworkReceiveErrorsTotal,
		containerNetworkTransmitBytesTotal,
		containerNetworkTransmitPacketsTotal,
		containerNetworkTransmitPacketsDroppedTotal,
		containerNetworkTransmitErrorsTotal,
	},
	config.OOMMetrics: {
		containerOomEventsTotal,
	},
	config.ProcessMetrics: {
		containerFileDescriptors,
		containerProcesses,
		containerSockets,
		containerThreads,
		containerThreadsMax,
		containerUlimitsSoft,
	},
	config.SpecMetrics: {
		containerSpecCpuPeriod,
		containerSpecCpuShares,
		containerSpecCpuQuota,
		containerSpecMemoryLimitBytes,
		containerSpecMemoryReservationLimitBytes,
		containerSpecMemorySwapLimitBytes,
		containerStartTimeSeconds,
	},
	config.PressureMetrics: {
		containerPressureCPUStalledSecondsTotal,
		containerPressureCPUWaitingSecondsTotal,
		containerPressureMemoryStalledSecondsTotal,
		containerPressureMemoryWaitingSecondsTotal,
		containerPressureIOStalledSecondsTotal,
		containerPressureIOWaitingSecondsTotal,
	},
}

// PopulateMetricDescriptors stores metricdescriptors statically at startup and populates the list.
func (ss *StatsServer) PopulateMetricDescriptors(
	includedKeys []string,
) map[string][]*types.MetricDescriptor {
	descriptorsMap := map[string][]*types.MetricDescriptor{
		"": alwaysOnMetrics,
	}

	for _, k := range includedKeys {
		descriptorsMap[k] = availableMetricDescriptors[k]
	}

	return descriptorsMap
}

// ComputeSandboxMetrics computes the metrics for both pod and container sandbox.
func computeSandboxMetrics(sb *sandbox.Sandbox, metrics []*containerMetric) []*types.Metric {
	return computeMetrics(sandboxBaseLabelValues(sb), metrics)
}

func sandboxBaseLabelValues(sb *sandbox.Sandbox) []string {
	namespace, podName := "", ""
	if md := sb.Metadata(); md != nil {
		namespace = md.GetNamespace()
		podName = md.GetName()
	}

	// TODO FIXME: image?
	return []string{sb.ID(), "", namespace, podName, "POD"}
}

// computeContainerMetrics computes the metrics for container.
func computeContainerMetrics(ctr *oci.Container, metrics []*containerMetric) []*types.Metric {
	return computeMetrics(containerBaseLabelValues(ctr), metrics)
}

func containerBaseLabelValues(ctr *oci.Container) []string {
	image := ""
	if someNameOfTheImage := ctr.SomeNameOfTheImage(); someNameOfTheImage != nil {
		image = someNameOfTheImage.StringForOutOfProcessConsumptionOnly()
	}

	containerName := ""
	if md := ctr.Metadata(); md != nil {
		containerName = md.GetName()
	}

	return []string{ctr.ID(), image, "", "", containerName}
}

func computeMetrics(baseLabels []string, metrics []*containerMetric) []*types.Metric {
	calculatedMetrics := make([]*types.Metric, 0, len(metrics))

	for _, m := range metrics {
		for _, v := range m.valueFunc() {
			labels := baseLabels

			if len(v.labels) > 0 {
				labels = make([]string, 0, len(baseLabels)+len(v.labels))
				labels = append(labels, baseLabels...)
				labels = append(labels, v.labels...)
			}

			newMetric := &types.Metric{
				Name:        m.desc.GetName(),
				Timestamp:   time.Now().UnixNano(),
				MetricType:  v.metricType,
				Value:       &types.UInt64Value{Value: v.value},
				DoubleValue: v.doubleValue,
				LabelValues: labels,
			}
			calculatedMetrics = append(calculatedMetrics, newMetric)
		}
	}

	return calculatedMetrics
}
