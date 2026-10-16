package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/moby/sys/mountinfo"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/node"
)

func cgroupMount(accessOption string) rspec.Mount {
	return rspec.Mount{
		Destination: cgroupSysFsPath,
		Type:        "cgroup",
		Source:      "cgroup",
		Options:     []string{"nosuid", "noexec", "nodev", "relatime", accessOption},
	}
}

func findCgroupMount(mounts []rspec.Mount) *rspec.Mount {
	i := slices.IndexFunc(mounts, func(m rspec.Mount) bool {
		return m.Destination == cgroupSysFsPath && m.Type == "cgroup"
	})
	if i < 0 {
		return nil
	}

	return &mounts[i]
}

func validateCgroupMountMode(config *types.ContainerConfig) error {
	securityContext := config.GetLinux().GetSecurityContext()

	switch mode := securityContext.GetCgroupMountMode(); mode {
	case types.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED:
		return nil
	case types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY:
		if securityContext.GetPrivileged() {
			return errors.New("read-only cgroups are not supported for privileged containers")
		}

		return nil
	case types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE:
		return nil
	default:
		return fmt.Errorf("unsupported cgroup mount mode %q", mode)
	}
}

func (s *Server) validateWritableCgroupMount(
	config *types.ContainerConfig,
	usernsEnabled bool,
) error {
	securityContext := config.GetLinux().GetSecurityContext()
	if securityContext.GetCgroupMountMode() != types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE {
		return nil
	}

	hostNet := securityContext.GetNamespaceOptions().GetNetwork() == types.NamespaceMode_NODE
	rootless := os.Getenv(rootlessEnvName) != ""

	hostSysBindMountedReadOnly := hostNet && (usernsEnabled || rootless)
	if hostSysBindMountedReadOnly {
		return errors.New(
			"writable cgroups are not supported for host-network containers in a user namespace",
		)
	}

	return s.checkWritableCgroupsSupported()
}

func (s *Server) checkWritableCgroupsSupported() error {
	if !node.CgroupIsV2() {
		return errors.New("writable cgroups require cgroup v2")
	}

	// CRIU can clear nsdelegate from the host's cgroup mount.
	// See https://github.com/checkpoint-restore/criu/issues/3029.
	if s.config.CheckpointRestore() {
		return errors.New(
			"writable cgroups cannot be used while checkpoint/restore support is enabled, set container_level_enabled to \"none\"",
		)
	}

	hasNsdelegate, err := node.CgroupHasNsdelegate()
	if err != nil {
		return fmt.Errorf("check cgroup nsdelegate mount option: %w", err)
	}

	if !hasNsdelegate {
		return errors.New(
			"writable cgroups require /sys/fs/cgroup to be mounted with nsdelegate",
		)
	}

	return nil
}

func validateCgroupMountNotCovered(
	config *types.ContainerConfig,
	mounts []rspec.Mount,
) error {
	mode := config.GetLinux().GetSecurityContext().GetCgroupMountMode()
	if mode == types.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED {
		return nil
	}

	destinations := make([]string, 0, len(config.GetMounts())+len(mounts))
	for _, m := range config.GetMounts() {
		destinations = append(destinations, m.GetContainerPath())
	}

	for _, m := range mounts {
		destinations = append(destinations, m.Destination)
	}

	for _, dst := range destinations {
		dst = filepath.Clean(dst)
		if slices.Contains([]string{"/", "/sys", "/sys/fs", cgroupSysFsPath}, dst) {
			return fmt.Errorf(
				"cgroup mount mode %s cannot be honored: the mount at %q covers %s",
				mode, dst, cgroupSysFsPath,
			)
		}
	}

	return nil
}

func applyCgroupMountMode(specgen *generate.Generator, config *types.ContainerConfig) {
	var accessOption string

	switch config.GetLinux().GetSecurityContext().GetCgroupMountMode() {
	case types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY:
		accessOption = "ro"
	case types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE:
		accessOption = "rw"
	default:
		return
	}

	m := findCgroupMount(specgen.Config.Mounts)
	if m == nil {
		return
	}

	m.Options = slices.DeleteFunc(m.Options, func(option string) bool {
		return option == "ro" || option == "rw"
	})
	m.Options = append(m.Options, accessOption)
}

// The kernel applies the options of a cgroup2 mount made from the host cgroup
// namespace to the shared superblock. A mount without the host's options
// removes them from the host.
func preserveHostCgroupMountOptions(
	spec *rspec.Spec,
	mountOf func(path string) (*mountinfo.Info, error),
) error {
	if hasNamespace(spec, rspec.CgroupNamespace) {
		return nil
	}

	mount := findCgroupMount(spec.Mounts)
	if mount == nil {
		return nil
	}

	hostMount, err := mountOf(cgroupSysFsPath)
	if err != nil {
		return fmt.Errorf("read host cgroup mount options: %w", err)
	}

	if hostMount.FSType != "cgroup2" {
		return nil
	}

	for option := range strings.SplitSeq(hostMount.VFSOptions, ",") {
		// The access mode belongs to the container's mount.
		if option == "" || option == "rw" || option == "ro" ||
			slices.Contains(mount.Options, option) {
			continue
		}

		mount.Options = append(mount.Options, option)
	}

	return nil
}
