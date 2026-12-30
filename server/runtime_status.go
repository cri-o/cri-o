package server

import (
	"context"
	"encoding/json"
	"fmt"
	goruntime "runtime"

	types "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// networkNotReadyReason is the reason reported when network is not ready.
const networkNotReadyReason = "NetworkPluginNotReady"

const podNetworkIsolationSupported = goruntime.GOOS == "linux"

// Status returns the status of the runtime.
func (s *Server) Status(
	ctx context.Context,
	req *types.StatusRequest,
) (*types.StatusResponse, error) {
	runtimeCondition := &types.RuntimeCondition{
		Type:   types.RuntimeReady,
		Status: true,
	}
	networkCondition := &types.RuntimeCondition{
		Type:   types.NetworkReady,
		Status: true,
	}

	if err := s.config.CNIPluginReadyOrError(); err != nil {
		networkCondition.Status = false
		networkCondition.Reason = networkNotReadyReason
		networkCondition.Message = fmt.Sprintf("Network plugin returns error: %v", err)
	}

	resp := &types.StatusResponse{
		Status: &types.RuntimeStatus{
			Conditions: []*types.RuntimeCondition{
				runtimeCondition,
				networkCondition,
			},
		},
		Features: &types.RuntimeFeatures{
			SupplementalGroupsPolicy:  true,
			UserNamespacesHostNetwork: true,
			MountOptions:              goruntime.GOOS == "linux",
			CgroupMountMode:           s.cgroupMountModeSupported,
			PodNetworkIsolated:        podNetworkIsolationSupported,
			SeccompProfileOci: s.config.OCISeccompProfilesSupported() &&
				s.securityProfiles.Available(),
		},
	}

	// Take a single snapshot, so that the handler list and the default
	// runtime of this response always match, even when a reload publishes
	// a new configuration concurrently.
	runtimeSnapshot := s.config.RuntimeSnapshot()

	for name, runtime := range runtimeSnapshot.Runtimes {
		makeRuntimeHandler := func(name string, rro, userns, cgroupns bool) *types.RuntimeHandler {
			return &types.RuntimeHandler{
				Name: name,
				Features: &types.RuntimeHandlerFeatures{
					RecursiveReadOnlyMounts: rro,
					UserNamespaces:          userns,
					CgroupNamespaces:        cgroupns,
				},
			}
		}

		rro := runtime.RuntimeSupportsRROMounts()
		userns := runtime.RuntimeSupportsIDMap()
		cgroupns := runtime.RuntimeSupportsCgroupNamespace()
		h := makeRuntimeHandler(name, rro, userns, cgroupns)
		resp.RuntimeHandlers = append(resp.RuntimeHandlers, h)

		// if it is the default runtime, also add it with an empty name
		if name == runtimeSnapshot.DefaultRuntime {
			h := makeRuntimeHandler("", rro, userns, cgroupns)
			resp.RuntimeHandlers = append(resp.RuntimeHandlers, h)
		}
	}

	if req.GetVerbose() {
		info, err := s.createRuntimeInfo()
		if err != nil {
			return nil, fmt.Errorf("creating runtime info: %w", err)
		}

		resp.Info = info
	}

	return resp, nil
}

func (s *Server) createRuntimeInfo() (map[string]string, error) {
	config := map[string]any{
		"sandboxImage": s.config.PauseImage,
		"crio":         s.config.RuntimeConfig,
	}

	bytes, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("marshal data: %w", err)
	}

	return map[string]string{"config": string(bytes)}, nil
}
