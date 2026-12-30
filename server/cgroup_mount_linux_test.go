package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/sys/mountinfo"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/node"
	"github.com/cri-o/cri-o/internal/factory/container"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/storage"
)

func TestValidateWritableCgroupMount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     types.CgroupMountMode
		rootless bool
		wantErr  string
	}{
		{
			name:    "read-write in host network and a user namespace is rejected",
			mode:    types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			wantErr: "host-network containers in a user namespace",
		},
		{
			name:     "read-write in host network under rootless CRI-O is rejected",
			mode:     types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			rootless: true,
			wantErr:  "host-network containers in a user namespace",
		},
		{
			name: "read-only in host network and a user namespace is accepted",
			mode: types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
		},
		{
			name: "unspecified in host network and a user namespace is accepted",
			mode: types.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.rootless {
				t.Setenv(rootlessEnvName, "1")
			}

			config := &types.ContainerConfig{Linux: &types.LinuxContainerConfig{
				SecurityContext: &types.LinuxContainerSecurityContext{
					CgroupMountMode:  tc.mode,
					NamespaceOptions: &types.NamespaceOption{Network: types.NamespaceMode_NODE},
				},
			}}
			usernsEnabled := !tc.rootless

			err := (&Server{}).validateWritableCgroupMount(config, usernsEnabled)

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("got error %v, want nil", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestCheckWritableCgroupsSupportedCheckpointRestore(t *testing.T) {
	if !node.CgroupIsV2() {
		t.Skip("requires cgroup v2")
	}

	s := &Server{}
	s.config.SetCheckpointRestore(true)

	err := s.checkWritableCgroupsSupported()

	wantErr := "checkpoint/restore support is enabled"
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("got error %v, want an error containing %q", err, wantErr)
	}
}

func TestValidateCgroupMountNotCovered(t *testing.T) {
	for _, tc := range []struct {
		name             string
		mode             types.CgroupMountMode
		containerPath    string
		imageVolumePath  string
		wantCoveringPath string
	}{
		{
			name:          "unspecified lets a mount replace the cgroup mount",
			mode:          types.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED,
			containerPath: "/sys/fs/cgroup",
		},
		{
			name:             "read-only rejects a mount at /sys/fs/cgroup",
			mode:             types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			containerPath:    "/sys/fs/cgroup",
			wantCoveringPath: "/sys/fs/cgroup",
		},
		{
			name:             "read-write rejects a mount at /sys/fs",
			mode:             types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			containerPath:    "/sys/fs",
			wantCoveringPath: "/sys/fs",
		},
		{
			name:             "read-write rejects an uncleaned mount at /sys",
			mode:             types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			containerPath:    "/sys/",
			wantCoveringPath: "/sys",
		},
		{
			name:             "read-only rejects a mount at the root",
			mode:             types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			containerPath:    "/",
			wantCoveringPath: "/",
		},
		{
			name:             "read-only rejects an image volume at /sys/fs/cgroup",
			mode:             types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			imageVolumePath:  "/sys/fs/cgroup",
			wantCoveringPath: "/sys/fs/cgroup",
		},
		{
			name:             "read-write rejects an image volume at /sys",
			mode:             types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			imageVolumePath:  "/sys",
			wantCoveringPath: "/sys",
		},
		{
			name:          "read-write allows a mount below /sys/fs/cgroup",
			mode:          types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			containerPath: "/sys/fs/cgroup/foo",
		},
		{
			name:          "read-write allows a mount at a sibling of /sys",
			mode:          types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			containerPath: "/sysroot",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := &types.ContainerConfig{Linux: &types.LinuxContainerConfig{
				SecurityContext: &types.LinuxContainerSecurityContext{CgroupMountMode: tc.mode},
			}}
			if tc.containerPath != "" {
				config.Mounts = []*types.Mount{{HostPath: "/host", ContainerPath: tc.containerPath}}
			}

			var imageVolumeMounts []rspec.Mount
			if tc.imageVolumePath != "" {
				imageVolumeMounts = []rspec.Mount{
					{Source: "/volume", Destination: tc.imageVolumePath, Type: "bind"},
				}
			}

			err := validateCgroupMountNotCovered(config, imageVolumeMounts)

			if tc.wantCoveringPath == "" {
				if err != nil {
					t.Fatalf("got error %v, want nil", err)
				}

				return
			}

			want := fmt.Sprintf("the mount at %q covers /sys/fs/cgroup", tc.wantCoveringPath)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got error %v, want an error containing %q", err, want)
			}
		})
	}
}

func TestSetupContainerMountsRejectsMountsConfOverCgroup(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	runDir := filepath.Join(dir, "run")

	for _, d := range []string{source, runDir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	mountsConf := filepath.Join(dir, "mounts.conf")
	if err := os.WriteFile(mountsConf, []byte(source+":/sys/fs/cgroup\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctr, err := container.New()
	if err != nil {
		t.Fatal(err)
	}

	if err := ctr.SetConfig(
		&types.ContainerConfig{
			Metadata: &types.ContainerMetadata{Name: "testctr"},
			Linux: &types.LinuxContainerConfig{
				SecurityContext: &types.LinuxContainerSecurityContext{
					CgroupMountMode: types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
				},
			},
		},
		&types.PodSandboxConfig{Metadata: &types.PodSandboxMetadata{Name: "testpod"}},
	); err != nil {
		t.Fatal(err)
	}

	s := &Server{}
	s.config.DefaultMountsFile = mountsConf

	err = s.setupContainerMounts(
		ctr, &sandbox.Sandbox{}, &storage.ContainerInfo{RunDir: runDir}, nil, dir, "", nil, nil,
	)

	want := `the mount at "/sys/fs/cgroup" covers /sys/fs/cgroup`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got error %v, want an error containing %q", err, want)
	}
}

func TestApplyCgroupMountMode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  types.CgroupMountMode
		mount rspec.Mount
		want  []string
	}{
		{
			name:  "unspecified keeps the default",
			mode:  types.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED,
			mount: cgroupMount("rw"),
			want:  []string{"nosuid", "noexec", "nodev", "relatime", "rw"},
		},
		{
			name:  "read-write overrides the read-only default",
			mode:  types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE,
			mount: cgroupMount("ro"),
			want:  []string{"nosuid", "noexec", "nodev", "relatime", "rw"},
		},
		{
			name:  "read-only overrides the annotation",
			mode:  types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			mount: cgroupMount("rw"),
			want:  []string{"nosuid", "noexec", "nodev", "relatime", "ro"},
		},
		{
			name: "read-only overrides the systemd mount",
			mode: types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			mount: rspec.Mount{
				Destination: cgroupSysFsPath,
				Type:        "cgroup",
				Source:      "cgroup",
				Options:     []string{"private", "rw"},
			},
			want: []string{"private", "ro"},
		},
		{
			name: "supplied bind is unchanged",
			mode: types.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY,
			mount: rspec.Mount{
				Destination: cgroupSysFsPath,
				Type:        "bind",
				Source:      cgroupSysFsPath,
				Options:     []string{"rbind", "rw"},
			},
			want: []string{"rbind", "rw"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := generate.New("linux")
			if err != nil {
				t.Fatal(err)
			}

			g.RemoveMount(cgroupSysFsPath)
			g.AddMount(tc.mount)

			applyCgroupMountMode(&g, &types.ContainerConfig{Linux: &types.LinuxContainerConfig{
				SecurityContext: &types.LinuxContainerSecurityContext{CgroupMountMode: tc.mode},
			}})

			i := slices.IndexFunc(g.Config.Mounts, func(m rspec.Mount) bool {
				return m.Destination == cgroupSysFsPath
			})
			if got := g.Config.Mounts[i].Options; !slices.Equal(got, tc.want) {
				t.Fatalf("got options %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPreserveHostCgroupMountOptions(t *testing.T) {
	t.Parallel()

	hostMount := &mountinfo.Info{
		FSType:     "cgroup2",
		VFSOptions: "rw,nsdelegate,memory_recursiveprot",
	}
	cgroupMount := rspec.Mount{
		Destination: cgroupSysFsPath,
		Type:        "cgroup",
		Source:      "cgroup",
		Options:     []string{"nosuid", "rw"},
	}
	bindMount := rspec.Mount{
		Destination: cgroupSysFsPath,
		Type:        "bind",
		Source:      cgroupSysFsPath,
		Options:     []string{"rbind", "rw"},
	}
	cgroupNamespace := &rspec.Linux{
		Namespaces: []rspec.LinuxNamespace{{Type: rspec.CgroupNamespace}},
	}
	pidNamespace := &rspec.Linux{
		Namespaces: []rspec.LinuxNamespace{{Type: rspec.PIDNamespace}},
	}

	for _, tc := range []struct {
		name    string
		spec    rspec.Spec
		mountOf func(string) (*mountinfo.Info, error)
		want    []string
		wantErr bool
	}{
		{
			name:    "host cgroup namespace gets the host options",
			spec:    rspec.Spec{Linux: pidNamespace, Mounts: []rspec.Mount{cgroupMount}},
			mountOf: hostMountReader(hostMount, nil),
			want:    []string{"nosuid", "rw", "nsdelegate", "memory_recursiveprot"},
		},
		{
			name:    "no namespaces gets the host options",
			spec:    rspec.Spec{Mounts: []rspec.Mount{cgroupMount}},
			mountOf: hostMountReader(hostMount, nil),
			want:    []string{"nosuid", "rw", "nsdelegate", "memory_recursiveprot"},
		},
		{
			name:    "host options already on the mount are not repeated",
			spec:    rspec.Spec{Mounts: []rspec.Mount{cgroupMount}},
			mountOf: hostMountReader(&mountinfo.Info{FSType: "cgroup2", VFSOptions: "rw,nosuid,nsdelegate"}, nil),
			want:    []string{"nosuid", "rw", "nsdelegate"},
		},
		{
			name:    "host access mode is not copied",
			spec:    rspec.Spec{Mounts: []rspec.Mount{cgroupMount}},
			mountOf: hostMountReader(&mountinfo.Info{FSType: "cgroup2", VFSOptions: "ro"}, nil),
			want:    []string{"nosuid", "rw"},
		},
		{
			name:    "cgroup v1 host keeps the mount options",
			spec:    rspec.Spec{Mounts: []rspec.Mount{cgroupMount}},
			mountOf: hostMountReader(&mountinfo.Info{FSType: "tmpfs", VFSOptions: "rw,mode=755"}, nil),
			want:    []string{"nosuid", "rw"},
		},
		{
			name:    "host options cannot be read",
			spec:    rspec.Spec{Mounts: []rspec.Mount{cgroupMount}},
			mountOf: hostMountReader(nil, errors.New("mountinfo")),
			wantErr: true,
		},
		{
			name:    "cgroup namespace keeps the mount and does not read the host",
			spec:    rspec.Spec{Linux: cgroupNamespace, Mounts: []rspec.Mount{cgroupMount}},
			mountOf: hostMountReader(nil, errors.New("must not be called")),
			want:    []string{"nosuid", "rw"},
		},
		{
			name:    "bind mount keeps its options and does not read the host",
			spec:    rspec.Spec{Mounts: []rspec.Mount{bindMount}},
			mountOf: hostMountReader(nil, errors.New("must not be called")),
			want:    []string{"rbind", "rw"},
		},
		{
			name:    "no cgroup mount does not read the host",
			spec:    rspec.Spec{Mounts: []rspec.Mount{{Destination: "/sys", Type: "sysfs", Source: "sysfs"}}},
			mountOf: hostMountReader(nil, errors.New("must not be called")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := preserveHostCgroupMountOptions(&tc.spec, tc.mountOf)
			if (err != nil) != tc.wantErr {
				t.Fatalf("got error %v, want error %t", err, tc.wantErr)
			}

			if tc.wantErr {
				return
			}

			if got := mountOptionsAt(&tc.spec, cgroupSysFsPath); !slices.Equal(got, tc.want) {
				t.Fatalf("got options %v, want %v", got, tc.want)
			}
		})
	}
}

func hostMountReader(info *mountinfo.Info, err error) func(string) (*mountinfo.Info, error) {
	return func(string) (*mountinfo.Info, error) {
		return info, err
	}
}

func mountOptionsAt(spec *rspec.Spec, destination string) []string {
	for _, m := range spec.Mounts {
		if m.Destination == destination {
			return m.Options
		}
	}

	return nil
}
