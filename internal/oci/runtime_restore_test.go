package oci

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/internal/storage/references"
	libconfig "github.com/cri-o/cri-o/pkg/config"
	runnerMock "github.com/cri-o/cri-o/test/mocks/cmdrunner"
	"github.com/cri-o/cri-o/utils/cmdrunner"
)

// TestRestoreKeepsStopLoopFinishTime verifies that a finish time recorded by
// the OCI stop loop survives a restart for the OCI and pod runtimes.
//
// The stop loop records a fallback finish time without marking the cached
// state as stopped. If CRI-O restarts before the stopped status is persisted,
// the container is still "running" on disk but already has a finish time.
// After the restart the runtime may report it as stopped while conmon's exit
// file is gone. Dropping the saved finish time here makes CRI report an
// invalid (pre-Unix-epoch) FinishedAt.
func TestRestoreKeepsStopLoopFinishTime(t *testing.T) {
	finished := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	for name, newRuntime := range map[string]func(*Runtime, *libconfig.RuntimeHandler) RuntimeImpl{
		"oci": func(r *Runtime, h *libconfig.RuntimeHandler) RuntimeImpl {
			return newRuntimeOCI(r, h)
		},
		"pod": func(r *Runtime, h *libconfig.RuntimeHandler) RuntimeImpl {
			return &runtimePod{oci: newRuntimeOCI(r, h)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			containerDir := t.TempDir()

			imageName, err := references.ParseRegistryImageReferenceFromOutOfProcessData(
				"docker.io/library/image-name:latest",
			)
			if err != nil {
				t.Fatal(err)
			}

			imageID, err := storage.ParseStorageImageIDFromOutOfProcessData(
				"2a03a6059f21e150ae84b0973863609494aad70f0a80eaeb64bddd8d92465812",
			)
			if err != nil {
				t.Fatal(err)
			}

			c, err := NewContainer("test-stop-loop-finished", "name", "bundlePath", "logPath",
				map[string]string{}, map[string]string{}, map[string]string{},
				"image", &imageName, &imageID, "", &types.ContainerMetadata{}, "sandbox",
				false, false, false, "", containerDir, time.Now(), "")
			if err != nil {
				t.Fatal(err)
			}
			// nodeLevelPIDNamespace dereferences the container spec.
			c.SetSpec(&specs.Spec{Linux: &specs.Linux{
				Namespaces: []specs.LinuxNamespace{{Type: specs.PIDNamespace}},
			}})

			// A container which was running when CRI-O went away, with the
			// finish time already recorded by the stop loop, and no exit code
			// (conmon's exit file never made it to the state).
			if err := os.WriteFile(
				filepath.Join(containerDir, "state.json"),
				[]byte(`{"status":"running","finished":"2026-01-02T03:04:05Z"}`),
				0o644,
			); err != nil {
				t.Fatal(err)
			}

			// Restore reads the state from disk before refreshing it.
			if err := c.FromDisk(); err != nil {
				t.Fatal(err)
			}

			// The runtime reports the container stopped, while the conmon exit
			// file is gone.
			ctrl := gomock.NewController(t)
			runner := runnerMock.NewMockCommandRunner(ctrl)
			runner.EXPECT().Command(gomock.Any(), gomock.Any()).DoAndReturn(
				// Every call needs its own command: one *exec.Cmd cannot
				// be started twice.
				func(string, ...string) *exec.Cmd {
					return exec.Command("/bin/echo", `{"status":"stopped"}`)
				},
			).AnyTimes()
			cmdrunner.SetMocked(runner)
			t.Cleanup(cmdrunner.ResetPrependedCmd)

			cfg, err := libconfig.DefaultConfig()
			if err != nil {
				t.Fatal(err)
			}

			cfg.ContainerAttachSocketDir = t.TempDir()

			r, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}

			impl := newRuntime(r, &libconfig.RuntimeHandler{})
			if err := impl.UpdateContainerStatus(context.Background(), c); err != nil {
				t.Fatalf("UpdateContainerStatus: %v", err)
			}

			if got := c.State().Status; got != ContainerStateStopped {
				t.Errorf("status = %q, want %q", got, ContainerStateStopped)
			}

			if !c.State().Finished.Equal(finished) {
				t.Errorf("finished = %v, want the finish time saved before restart (%v)",
					c.State().Finished, finished)
			}
		})
	}
}
