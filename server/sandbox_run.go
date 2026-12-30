package server

import (
	"context"
	"errors"
	"fmt"
	"os"

	v1 "k8s.io/api/core/v1"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/hostport"
	libsandbox "github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
	libconfig "github.com/cri-o/cri-o/pkg/config"
)

const (
	// PodInfraOOMAdj is the value that we set for oom score adj for
	// the pod infra container.
	// TODO: Remove this const once this value is provided over CRI
	// See https://github.com/kubernetes/kubernetes/issues/47938
	PodInfraOOMAdj int = -998
	// PodInfraCPUshares is default cpu shares for sandbox container.
	PodInfraCPUshares = 2
)

// privilegedSandbox returns true if the sandbox configuration
// requires additional host privileges for the sandbox.
func (s *Server) privilegedSandbox(req *types.RunPodSandboxRequest) bool {
	securityContext := req.GetConfig().GetLinux().GetSecurityContext()
	if securityContext == nil {
		return false
	}

	if securityContext.GetPrivileged() {
		return true
	}

	namespaceOptions := securityContext.GetNamespaceOptions()
	if namespaceOptions == nil {
		return false
	}

	if namespaceOptions.GetNetwork() == types.NamespaceMode_NODE ||
		namespaceOptions.GetPid() == types.NamespaceMode_NODE ||
		namespaceOptions.GetIpc() == types.NamespaceMode_NODE {
		return true
	}

	return false
}

// runtimeHandler returns the runtime handler key provided by CRI if the key
// does exist and the associated data are valid. If the key is empty, the
// empty key is returned and the default runtime applies. For every other
// case, this function will return an empty string with the error associated.
//
// The runtime snapshot the handler was validated against, or whose default
// runtime an empty handler resolves to, is returned as well, so that the
// caller can resolve all further runtime properties from that same
// configuration instead of looking up a potentially concurrently reloaded one.
func (s *Server) runtimeHandler(
	req *types.RunPodSandboxRequest,
) (string, *libconfig.RuntimeSnapshot, error) {
	// Capture the snapshot before looking at the handler: an empty handler
	// resolves to the default runtime, which has to come from the same
	// snapshot for every later step of the sandbox creation.
	snapshot := s.config.RuntimeSnapshot()

	handler := req.GetRuntimeHandler()
	if handler == "" {
		return handler, snapshot, nil
	}

	if _, err := snapshot.ValidateRuntimeHandler(handler); err != nil {
		return "", nil, err
	}

	return handler, snapshot, nil
}

// RunPodSandbox creates and runs a pod-level sandbox.
func (s *Server) RunPodSandbox(
	ctx context.Context,
	req *types.RunPodSandboxRequest,
) (*types.RunPodSandboxResponse, error) {
	if err := s.validateSecurityProfiles(
		req.GetConfig().GetLinux().GetSecurityContext().GetSeccomp(),
		req.GetConfig().GetLinux().GetSecurityContext().GetApparmor(),
	); err != nil {
		return nil, err
	}

	// CgroupnsOptions can be set only for containers (KEP-5714).
	namespaceOpts := req.GetConfig().GetLinux().GetSecurityContext().GetNamespaceOptions()
	if cgroupnsOpts := namespaceOpts.GetCgroupnsOptions(); cgroupnsOpts != nil {
		return nil, fmt.Errorf(
			"cgroup namespace options must not be set for sandbox, got %v",
			cgroupnsOpts,
		)
	}

	// pod_network only applies to pod network namespaces.
	if namespaceOpts.GetNetwork() != types.NamespaceMode_POD {
		req.Config.PodNetwork = types.PodNetwork_POD_NETWORK_DEFAULT
	} else {
		switch podNetwork := req.GetConfig().GetPodNetwork(); podNetwork {
		case types.PodNetwork_POD_NETWORK_DEFAULT:
		case types.PodNetwork_POD_NETWORK_ISOLATED:
			if !podNetworkIsolationSupported {
				return nil, errors.New("isolated pod networking is not supported on this platform")
			}

			for _, mapping := range req.GetConfig().GetPortMappings() {
				if mapping.GetHostPort() > 0 {
					return nil, errors.New(
						"host port mappings are not supported with isolated pod networking",
					)
				}
			}
		default:
			return nil, fmt.Errorf("unsupported pod network: %s", podNetwork)
		}
	}

	// platform dependent call
	return s.runPodSandbox(ctx, req)
}

func convertPortMappings(in []*types.PortMapping) []*hostport.PortMapping {
	out := make([]*hostport.PortMapping, 0, len(in))

	for _, v := range in {
		if v.GetHostPort() <= 0 {
			continue
		}

		out = append(out, &hostport.PortMapping{
			HostPort:      v.GetHostPort(),
			ContainerPort: v.GetContainerPort(),
			Protocol:      v1.Protocol(v.GetProtocol().String()),
			HostIP:        v.GetHostIp(),
		})
	}

	return out
}

func getHostname(id, hostname string, hostNetwork bool) (string, error) {
	if hostNetwork {
		if hostname == "" {
			h, err := os.Hostname()
			if err != nil {
				return "", err
			}

			hostname = h
		}
	} else {
		if hostname == "" {
			hostname = id[:12]
		}
	}

	return hostname, nil
}

func (s *Server) setPodSandboxMountLabel(
	ctx context.Context,
	sbox libsandbox.Builder,
	mountLabel string,
) error {
	_, span := log.StartSpan(ctx)
	defer span.End()

	runtimeSvc, err := s.StorageRuntimeServer(sbox)
	if err != nil {
		return err
	}

	storageMetadata, err := runtimeSvc.GetContainerMetadata(sbox.ID())
	if err != nil {
		return err
	}

	storageMetadata.SetMountLabel(mountLabel)

	return runtimeSvc.SetContainerMetadata(sbox.ID(), &storageMetadata)
}
