package cgmgr_test

import (
	"context"
	"testing"

	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/mock/gomock"

	"github.com/cri-o/cri-o/test/mocks/config/cgmgr"
)

func TestMoveConmonToCgroupForwardsContext(t *testing.T) {
	m := cgmgr.NewMockCgroupManager(gomock.NewController(t))

	ctx := t.Context()

	m.EXPECT().MoveConmonToCgroup(ctx, "id", "parent", "monitor", 123, nil).
		DoAndReturn(func(got context.Context, _, _, _ string, _ int, _ *rspec.LinuxResources) (string, error) {
			if got != ctx {
				t.Fatal("context was not forwarded")
			}

			return "cgroup", nil
		})

	path, err := m.MoveConmonToCgroup(ctx, "id", "parent", "monitor", 123, nil)
	if err != nil || path != "cgroup" {
		t.Fatalf("MoveConmonToCgroup = %q, %v", path, err)
	}
}
