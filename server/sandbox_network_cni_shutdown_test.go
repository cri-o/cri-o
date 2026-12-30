//go:build linux

package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/cri-o/ocicni/pkg/ocicni"
	"go.uber.org/mock/gomock"

	ocicnitypesmock "github.com/cri-o/cri-o/test/mocks/ocicni"
)

func TestNetworkCleanupShutdownWithInheritedCNIPipes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "plugin")
	held := filepath.Join(dir, "held")
	// RawExec cancels the plugin process, but its child still holds both
	// output pipes until the test releases it.
	const script = `#!/bin/sh
[ "$CNI_COMMAND" = DEL ] || exit 1
(
	: > "$HELD"
	while [ -e "$HELD" ]; do /bin/sleep 0.02; done
) &
wait
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	plugin := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
	s := newNetworkStopTestServer(t, plugin)
	task := testNetworkCleanup(t, s, "inherited-pipes")

	removed := make(chan struct{})
	task.removeNamespaces = func() error {
		close(removed)

		return nil
	}

	if err := s.saveNetworkCleanup(task); err != nil {
		t.Fatal(err)
	}

	finished := make(chan struct{})

	plugin.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ ocicni.PodNetwork) error {
			defer close(finished)

			_, err := (&invoke.RawExec{}).ExecPlugin(ctx, path, nil, []string{
				"CNI_COMMAND=DEL", "HELD=" + held,
			})
			if err == nil || !errors.Is(ctx.Err(), context.Canceled) {
				t.Error("expected DEL cancellation")
			}

			// Even a plugin that reports success late must not commit work.
			return nil
		})

	s.enqueueNetworkCleanup(task)

	deadline := time.Now().Add(5 * time.Second)

	for {
		if _, err := os.Stat(held); err == nil {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("DEL child did not start")
		}

		time.Sleep(10 * time.Millisecond)
	}

	stopped := make(chan struct{})

	go func() {
		s.stopNetworkCleanup()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("shutdown blocked on CNI output pipes")
	}

	select {
	case <-finished:
		t.Error("DEL returned before the child released the pipes")
	default:
	}

	s.config.CNIManagerShutdown()

	if err := os.Remove(held); err != nil {
		t.Fatal(err)
	}

	s.networkCleanup.workers.Wait()

	select {
	case <-removed:
		t.Fatal("late DEL removed namespaces after shutdown")
	default:
	}

	retry := s.loadNetworkCleanups(t.Context())[task.Pod.ID]
	if retry == nil || retry.DELComplete || task.sb.NetworkStopped() {
		t.Fatal("late DEL changed the pending cleanup record")
	}
}
