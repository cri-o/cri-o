package statsserver

import (
	"fmt"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/prometheus/procfs"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
)

func (ss *StatsServer) GenerateNetworkMetrics(sb *sandbox.Sandbox) []*types.Metric {
	netDev, err := ss.readNetDev(sb)
	if err != nil {
		log.Errorf(ss.ctx, "Unable to retrieve network stats %s: %v", sb.ID(), err)

		return nil
	}

	if len(netDev) == 0 {
		log.Warnf(ss.ctx, "Network links are not available.")

		return nil
	}

	var metrics []*types.Metric

	for name := range netDev {
		iface := netDev[name]
		networkMetrics := generateSandboxNetworkMetrics(sb, &iface)
		metrics = append(metrics, networkMetrics...)
	}

	return metrics
}

func (ss *StatsServer) readNetDev(sb *sandbox.Sandbox) (procfs.NetDev, error) {
	if sb.HostNetwork() {
		proc, err := procfs.Self()
		if err != nil {
			return nil, err
		}

		return proc.NetDev()
	}

	// Read the statistics from within the pod network namespace like
	// populateNetworkUsage does, rather than through the PID of one of the
	// containers: getting a PID waits for the container's op lock, which a
	// stop holds for its whole grace period, while the caller holds the
	// stats server lock.
	nsPath := sb.NetNsPath()
	if nsPath == "" {
		return nil, fmt.Errorf("no network namespace for sandbox %s", sb.ID())
	}

	var netDev procfs.NetDev

	err := ns.WithNetNSPath(nsPath, func(ns.NetNS) error {
		// /proc/net follows the namespace of the main thread, so use the
		// one of the current thread, which has joined the namespace.
		fs, err := procfs.NewFS("/proc/thread-self")
		if err != nil {
			return err
		}

		netDev, err = fs.NetDev()

		return err
	})

	return netDev, err
}

func generateSandboxNetworkMetrics(sb *sandbox.Sandbox, iface *procfs.NetDevLine) []*types.Metric {
	networkMetrics := []*containerMetric{
		{
			desc: containerNetworkReceiveBytesTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.RxBytes,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		}, {
			desc: containerNetworkReceivePacketsTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.RxPackets,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		}, {
			desc: containerNetworkReceivePacketsDroppedTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.RxDropped,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		}, {
			desc: containerNetworkReceiveErrorsTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.RxErrors,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		}, {
			desc: containerNetworkTransmitBytesTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.TxBytes,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		}, {
			desc: containerNetworkTransmitPacketsTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.TxPackets,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		}, {
			desc: containerNetworkTransmitPacketsDroppedTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.TxDropped,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		}, {
			desc: containerNetworkTransmitErrorsTotal,
			valueFunc: func() metricValues {
				return metricValues{{
					value:      iface.TxErrors,
					labels:     []string{iface.Name},
					metricType: types.MetricType_COUNTER,
				}}
			},
		},
	}

	return computeSandboxMetrics(sb, networkMetrics)
}
