//go:build !linux

package server

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/moby/sys/mountinfo"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func validateCgroupMountMode(config *types.ContainerConfig) error {
	if mode := config.GetLinux().GetSecurityContext().GetCgroupMountMode(); mode != types.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED {
		return fmt.Errorf("unsupported cgroup mount mode %q on %s", mode, runtime.GOOS)
	}

	return nil
}

func (s *Server) validateWritableCgroupMount(_ *types.ContainerConfig, _ bool) error {
	return nil
}

func (s *Server) checkWritableCgroupsSupported() error {
	return errors.New("writable cgroups require Linux")
}

func validateCgroupMountNotCovered(_ *types.ContainerConfig, _ []rspec.Mount) error {
	return nil
}

func applyCgroupMountMode(_ *generate.Generator, _ *types.ContainerConfig) {}

func preserveHostCgroupMountOptions(
	_ *rspec.Spec,
	_ func(path string) (*mountinfo.Info, error),
) error {
	return nil
}
