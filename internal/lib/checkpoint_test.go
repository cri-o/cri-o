package lib_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	metadata "github.com/checkpoint-restore/checkpointctl/lib"
	criu "github.com/checkpoint-restore/go-criu/v8/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	cstorage "go.podman.io/storage"
	"go.podman.io/storage/pkg/archive"
	"go.uber.org/mock/gomock"

	"github.com/cri-o/cri-o/internal/lib"
	"github.com/cri-o/cri-o/internal/oci"
	runnerMock "github.com/cri-o/cri-o/test/mocks/cmdrunner"
	"github.com/cri-o/cri-o/utils/cmdrunner"
)

// The actual test suite.
var _ = t.Describe("ContainerCheckpoint", func() {
	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
		createDummyConfig()
		mockRuntimeInLibConfig()

		if err := criu.CheckForCriu(criu.PodCriuVersion); err != nil {
			Skip("Check CRIU: " + err.Error())
		}
	})

	AfterEach(func() {
		os.RemoveAll("dump.log")
	})

	t.Describe("ContainerCheckpoint", func() {
		It("should fail with container not running", func() {
			// Given
			addContainerAndSandbox()

			config := &metadata.ContainerConfig{
				ID: containerID,
			}

			// When
			res, err := sut.ContainerCheckpoint(
				context.Background(),
				config,
				&lib.ContainerCheckpointOptions{},
			)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(res).To(Equal(""))
			Expect(err.Error()).To(Equal(`container containerID is not running`))
		})
	})
	t.Describe("ContainerCheckpoint", func() {
		It("should succeed", func() {
			// Given
			addContainerAndSandbox()

			config := &metadata.ContainerConfig{
				ID: containerID,
			}

			myContainer.SetState(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})
			myContainer.SetSpec(&specs.Spec{Version: "1.0.0"})

			gomock.InOrder(
				storeMock.EXPECT().Container(gomock.Any()).Return(&cstorage.Container{}, nil),
				storeMock.EXPECT().Container("-image-volume-0").
					Return(nil, cstorage.ErrContainerUnknown),
				storeMock.EXPECT().Unmount(gomock.Any(), gomock.Any()).Return(true, nil),
			)

			// When
			res, err := sut.ContainerCheckpoint(
				context.Background(),
				config,
				&lib.ContainerCheckpointOptions{},
			)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(res).To(Equal(config.ID))
		})
	})
	t.Describe("ContainerCheckpoint", func() {
		It("should fail because runtime failure (/bin/false)", func() {
			// Given
			mockRuntimeToFalseInLibConfig()

			addContainerAndSandbox()

			config := &metadata.ContainerConfig{
				ID: containerID,
			}

			myContainer.SetState(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})
			myContainer.SetSpec(&specs.Spec{Version: "1.0.0"})

			// When
			_, err := sut.ContainerCheckpoint(
				context.Background(),
				config,
				&lib.ContainerCheckpointOptions{},
			)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(
				err.Error(),
			).To(ContainSubstring(`failed to pause container "containerID" before checkpointing`))
		})
	})
	t.Describe("ContainerCheckpoint", func() {
		It("should fail with export", func() {
			// Given
			// Overwrite container config to add external bind mounts
			tmpFile, err := os.CreateTemp("", "restore-test-file")
			Expect(err).ToNot(HaveOccurred())
			tmpDir, err := os.MkdirTemp("", "restore-test-directory")
			Expect(err).ToNot(HaveOccurred())

			defer os.RemoveAll(tmpFile.Name())
			defer os.RemoveAll(tmpDir)

			containerConfig := fmt.Sprintf( //nolint:gocritic // initial JSON fragment declaration
				`{"linux":{},"process":{},"mounts":[{"source":"%s","destination":"/dir","type":"bind"},`,
				tmpDir,
			)
			containerConfig = fmt.Sprintf( //nolint:gocritic // appendAssign style is clearer for incremental JSON building
				`%s{"source":"%s","destination":"/file","type":"bind"},`,
				containerConfig,
				tmpFile.Name(),
			)
			containerConfig = fmt.Sprintf( //nolint:perfsprint // string concatenation via Sprintf is clearer for JSON building
				`%s{"source":"/tmp","destination":"/tmp","type":"no-bind"},`,
				containerConfig,
			)
			containerConfig = fmt.Sprintf( //nolint:perfsprint // string concatenation via Sprintf is clearer for JSON building
				`%s{"source":"/proc","destination":"/proc","type":"bind"}]}`,
				containerConfig,
			)

			Expect(os.WriteFile("config.json", []byte(containerConfig), 0o644)).To(Succeed())

			addContainerAndSandbox()

			config := &metadata.ContainerConfig{
				ID: containerID,
			}
			opts := &lib.ContainerCheckpointOptions{
				TargetFile: "cp.tar",
			}

			defer os.RemoveAll("cp.tar")

			myContainer.SetState(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})
			myContainer.SetSpec(&specs.Spec{Version: "1.0.0"})

			gomock.InOrder(
				storeMock.EXPECT().Container(gomock.Any()).Return(&cstorage.Container{}, nil),
				storeMock.EXPECT().
					Changes(gomock.Any(), gomock.Any()).
					Return([]archive.Change{{Kind: archive.ChangeDelete, Path: "deleted.file"}}, nil),
				storeMock.EXPECT().Mount(gomock.Any(), gomock.Any()).Return("/tmp/", nil),
				storeMock.EXPECT().Container(gomock.Any()).Return(&cstorage.Container{}, nil),
				storeMock.EXPECT().Container("-image-volume-0").
					Return(nil, cstorage.ErrContainerUnknown),
				storeMock.EXPECT().Unmount(gomock.Any(), gomock.Any()).Return(true, nil),
			)

			// When
			res, err := sut.ContainerCheckpoint(context.Background(), config, opts)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(res).To(ContainSubstring(config.ID))
		})
	})
	t.Describe("ContainerCheckpoint", func() {
		It("should fail during unmount", func() {
			// Given
			addContainerAndSandbox()

			config := &metadata.ContainerConfig{
				ID: containerID,
			}

			myContainer.SetState(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})
			myContainer.SetSpec(&specs.Spec{Version: "1.0.0"})

			gomock.InOrder(
				storeMock.EXPECT().Container(gomock.Any()).Return(&cstorage.Container{}, nil),
				storeMock.EXPECT().Container("-image-volume-0").
					Return(nil, cstorage.ErrContainerUnknown),
				storeMock.EXPECT().Unmount(gomock.Any(), gomock.Any()).Return(true, t.TestError),
			)

			// When
			_, err := sut.ContainerCheckpoint(
				context.Background(),
				config,
				&lib.ContainerCheckpointOptions{},
			)

			// Then
			Expect(err.Error()).To(Equal(`failed to unmount container containerID: error`))
		})
	})
})

var _ = t.Describe("ContainerCheckpoint", func() {
	// Prepare the sut
	BeforeEach(beforeEach)

	It(
		"waits for a runtime status refresh before checking whether the container is running",
		func() {
			createDummyConfig()
			mockRuntimeInLibConfig()
			addContainerAndSandbox()
			myContainer.SetState(
				&oci.ContainerState{State: specs.State{Status: oci.ContainerStatePaused}},
			)

			runner := runnerMock.NewMockCommandRunner(mockCtrl)
			cmdrunner.SetMocked(runner)

			entered := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			var calls sync.WaitGroup

			defer cmdrunner.ResetPrependedCmd()
			defer calls.Wait()
			defer unblock()

			gomock.InOrder(
				runner.EXPECT().
					Command(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ string, _ ...string) *exec.Cmd {
						close(entered)
						<-release

						return exec.Command("printf", "%s", `{"status":"running"}`)
					}),
				// Fail at the pause command so the test needs no CRIU binary.
				runner.EXPECT().Command(gomock.Any(), gomock.Any()).Return(exec.Command("false")),
			)

			ctx := context.Background()
			refreshed := make(chan error, 1)

			calls.Go(func() {
				refreshed <- sut.Runtime().UpdateContainerStatus(ctx, myContainer)
			})
			Eventually(entered).WithTimeout(time.Second).Should(BeClosed())

			checkpointed := make(chan error, 1)

			calls.Go(func() {
				_, err := sut.ContainerCheckpoint(
					ctx,
					&metadata.ContainerConfig{ID: containerID},
					&lib.ContainerCheckpointOptions{},
				)
				checkpointed <- err
			})
			Consistently(checkpointed, 100*time.Millisecond).ShouldNot(Receive())

			unblock()
			Eventually(refreshed).WithTimeout(time.Second).Should(Receive(Succeed()))
			Eventually(
				checkpointed,
			).WithTimeout(time.Second).
				Should(Receive(MatchError(ContainSubstring("failed to pause container"))))
		},
	)

	t.Describe("ContainerCheckpoint", func() {
		It("should fail with invalid container ID", func() {
			// Given
			config := &metadata.ContainerConfig{
				ID: "invalid",
			}

			// When
			res, err := sut.ContainerCheckpoint(
				context.Background(),
				config,
				&lib.ContainerCheckpointOptions{},
			)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(res).To(Equal(""))
			Expect(
				err.Error(),
			).To(Equal(`failed to find container invalid: container with ID starting with invalid not found: ID does not exist`))
		})
	})
	t.Describe("ContainerCheckpoint", func() {
		It("should fail with invalid config", func() {
			// Given
			addContainerAndSandbox()

			config := &metadata.ContainerConfig{
				ID: containerID,
			}

			// When
			res, err := sut.ContainerCheckpoint(
				context.Background(),
				config,
				&lib.ContainerCheckpointOptions{},
			)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(res).To(Equal(""))
			Expect(
				err.Error(),
			).To(ContainSubstring(`not able to read config for container "containerID"`))
		})
	})
})
