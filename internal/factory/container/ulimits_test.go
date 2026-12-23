//go:build linux

package container_test

import (
	"slices"
	"testing"

	rspec "github.com/opencontainers/runtime-spec/specs-go"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/ulimits"
	"github.com/cri-o/cri-o/internal/factory/container"
)

func newUlimitConfig(criUlimits []*types.Ulimit) *types.ContainerConfig {
	return &types.ContainerConfig{
		Metadata: &types.ContainerMetadata{Name: "name"},
		Linux: &types.LinuxContainerConfig{
			SecurityContext: &types.LinuxContainerSecurityContext{Ulimits: criUlimits},
		},
	}
}

func TestSpecSetupUlimitsValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		ulimits []*types.Ulimit
		wantErr string
	}{
		{
			name: "no ulimits",
		},
		{
			name: "soft below hard",
			ulimits: []*types.Ulimit{
				{Name: "nofile", Soft: &types.Int64Value{Value: 1024}, Hard: &types.Int64Value{Value: 2048}},
			},
		},
		{
			name: "soft equals hard",
			ulimits: []*types.Ulimit{
				{Name: "nproc", Soft: &types.Int64Value{Value: 100}, Hard: &types.Int64Value{Value: 100}},
			},
		},
		{
			name: "unlimited",
			ulimits: []*types.Ulimit{
				{Name: "core", Soft: &types.Int64Value{Value: -1}, Hard: &types.Int64Value{Value: -1}},
			},
		},
		{
			name: "negative values other than -1 are applied as zero",
			ulimits: []*types.Ulimit{
				{Name: "stack", Soft: &types.Int64Value{Value: -2}, Hard: &types.Int64Value{Value: -1}},
			},
		},
		{
			name: "empty name",
			ulimits: []*types.Ulimit{
				{Name: "", Soft: &types.Int64Value{Value: 1}, Hard: &types.Int64Value{Value: 1}},
			},
			wantErr: "ulimit name cannot be empty",
		},
		{
			name: "duplicate name",
			ulimits: []*types.Ulimit{
				{Name: "nofile", Soft: &types.Int64Value{Value: 1}, Hard: &types.Int64Value{Value: 1}},
				{Name: "nofile", Soft: &types.Int64Value{Value: 2}, Hard: &types.Int64Value{Value: 2}},
			},
			wantErr: `duplicate ulimit name "nofile"`,
		},
		{
			name: "duplicate name in different casing",
			ulimits: []*types.Ulimit{
				{Name: "nofile", Soft: &types.Int64Value{Value: 1}, Hard: &types.Int64Value{Value: 1}},
				{Name: "NOFILE", Soft: &types.Int64Value{Value: 2}, Hard: &types.Int64Value{Value: 2}},
			},
			wantErr: `duplicate ulimit name "NOFILE"`,
		},
		{
			name: "missing hard",
			ulimits: []*types.Ulimit{
				{Name: "nofile", Soft: &types.Int64Value{Value: 1}},
			},
			wantErr: `ulimit "nofile": soft and hard must be set together`,
		},
		{
			name: "missing soft",
			ulimits: []*types.Ulimit{
				{Name: "nofile", Hard: &types.Int64Value{Value: 1}},
			},
			wantErr: `ulimit "nofile": soft and hard must be set together`,
		},
		{
			name: "soft unlimited but hard limited",
			ulimits: []*types.Ulimit{
				{Name: "core", Soft: &types.Int64Value{Value: -1}, Hard: &types.Int64Value{Value: 5}},
			},
			wantErr: `ulimit "core": soft -1 requires hard -1`,
		},
		{
			name: "soft exceeds hard",
			ulimits: []*types.Ulimit{
				{Name: "nproc", Soft: &types.Int64Value{Value: 10}, Hard: &types.Int64Value{Value: 5}},
			},
			wantErr: `ulimit "nproc": soft 10 exceeds hard 5`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctr, err := container.New()
			if err != nil {
				t.Fatal(err)
			}

			if err := ctr.SetConfig(
				newUlimitConfig(tc.ulimits),
				&types.PodSandboxConfig{},
			); err != nil {
				t.Fatal(err)
			}

			err = ctr.SpecSetupUlimits(nil)

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("got error %v, want nil", err)
				}

				return
			}

			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("got error %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestSpecSetupUlimits(t *testing.T) {
	t.Parallel()

	defaults := []ulimits.Ulimit{
		{Name: "RLIMIT_NOFILE", Hard: 1024, Soft: 1024},
	}

	for _, tc := range []struct {
		name     string
		defaults []ulimits.Ulimit
		ulimits  []*types.Ulimit
		want     []rspec.POSIXRlimit
	}{
		{
			name: "no defaults and no ulimits clear the spec",
			want: nil,
		},
		{
			name:     "no ulimits keeps the defaults",
			defaults: defaults,
			want: []rspec.POSIXRlimit{
				{Type: "RLIMIT_NOFILE", Hard: 1024, Soft: 1024},
			},
		},
		{
			name:     "overrides the default of the same name",
			defaults: defaults,
			ulimits: []*types.Ulimit{
				{Name: "nofile", Soft: &types.Int64Value{Value: 1024}, Hard: &types.Int64Value{Value: 65536}},
			},
			want: []rspec.POSIXRlimit{
				{Type: "RLIMIT_NOFILE", Hard: 65536, Soft: 1024},
			},
		},
		{
			name:     "unlimited maps to RLIM_INFINITY",
			defaults: defaults,
			ulimits: []*types.Ulimit{
				{Name: "core", Soft: &types.Int64Value{Value: -1}, Hard: &types.Int64Value{Value: -1}},
			},
			want: []rspec.POSIXRlimit{
				{Type: "RLIMIT_NOFILE", Hard: 1024, Soft: 1024},
				{Type: "RLIMIT_CORE", Hard: ^uint64(0), Soft: ^uint64(0)},
			},
		},
		{
			name:     "negative values other than -1 are capped to zero",
			defaults: defaults,
			ulimits: []*types.Ulimit{
				{Name: "stack", Soft: &types.Int64Value{Value: -2}, Hard: &types.Int64Value{Value: 10}},
			},
			want: []rspec.POSIXRlimit{
				{Type: "RLIMIT_NOFILE", Hard: 1024, Soft: 1024},
				{Type: "RLIMIT_STACK", Hard: 10, Soft: 0},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctr, err := container.New()
			if err != nil {
				t.Fatal(err)
			}

			if err := ctr.SetConfig(
				newUlimitConfig(tc.ulimits),
				&types.PodSandboxConfig{},
			); err != nil {
				t.Fatal(err)
			}

			// Anything the spec already carries must not survive the setup.
			ctr.Spec().AddProcessRlimits("RLIMIT_NICE", 5, 5)

			if err := ctr.SpecSetupUlimits(tc.defaults); err != nil {
				t.Fatal(err)
			}

			got := ctr.Spec().Config.Process.Rlimits
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got rlimits %+v, want %+v", got, tc.want)
			}
		})
	}
}
