package server_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/storage"
)

// The actual test suite.
var _ = t.Describe("ContainerStatus", func() {
	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
	})

	AfterEach(afterEach)

	t.Describe("ContainerStatus", func() {
		DescribeTable("should succeed", func(
			givenState *oci.ContainerState,
			expectedState types.ContainerState,
			checkpointingEnabled bool,
		) {
			// Given
			if checkpointingEnabled {
				serverConfig.SetCheckpointRestore(true)
			}

			setupSUT()
			addContainerAndSandbox()
			testContainer.AddVolume(oci.ContainerVolume{})
			testContainer.SetStateAndSpoofPid(givenState)
			testContainer.SetSpec(&specs.Spec{Version: "1.0.0"})

			gomock.InOrder(
				runtimeServerMock.EXPECT().GetContainerMetadata(gomock.Any()).
					Return(storage.RuntimeContainerMetadata{}, nil),
			)
			// When
			response, err := sut.ContainerStatus(context.Background(),
				&types.ContainerStatusRequest{
					Verbose:     true,
					ContainerId: testContainer.ID(),
				})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(len(response.GetStatus().GetMounts())).To(BeEquivalentTo(1))
			Expect(response.GetStatus().GetState()).To(Equal(expectedState))
			Expect(response.GetInfo()["info"]).To(ContainSubstring(`"ociVersion":"1.0.0"`))

			if checkpointingEnabled {
				Expect(response.GetInfo()["info"]).To(ContainSubstring(`checkpointedAt`))
			}
		},
			Entry("Created", &oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateCreated},
			}, types.ContainerState_CONTAINER_CREATED, false),
			Entry("Running", &oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			}, types.ContainerState_CONTAINER_RUNNING, false),
			Entry("Running with checkpointing enabled", &oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			}, types.ContainerState_CONTAINER_RUNNING, true),
			Entry("Stopped: ExitCode 0", &oci.ContainerState{
				ExitCode: new(int32(0)),
				State:    specs.State{Status: oci.ContainerStateStopped},
			}, types.ContainerState_CONTAINER_EXITED, false),
			Entry("Stopped: ExitCode -1", &oci.ContainerState{
				ExitCode: new(int32(-1)),
				State:    specs.State{Status: oci.ContainerStateStopped},
			}, types.ContainerState_CONTAINER_EXITED, false),
			Entry("Stopped: OOMKilled", &oci.ContainerState{
				OOMKilled: true,
				State:     specs.State{Status: oci.ContainerStateStopped},
			}, types.ContainerState_CONTAINER_EXITED, false),
			Entry("Stopped: SeccompKilled", &oci.ContainerState{
				SeccompKilled: true,
				State:         specs.State{Status: oci.ContainerStateStopped},
			}, types.ContainerState_CONTAINER_EXITED, false),
		)

		It("should fall back to the creation time when stopped without being started", func() {
			// Given
			setupSUT()
			addContainerAndSandbox()

			createdAt := time.Now().Add(-time.Hour)
			testContainer.SetStateAndSpoofPid(&oci.ContainerState{
				Created:  createdAt,
				ExitCode: new(int32(137)),
				State:    specs.State{Status: oci.ContainerStateStopped},
			})

			// When
			response, err := sut.ContainerStatus(context.Background(),
				&types.ContainerStatusRequest{ContainerId: testContainer.ID()})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(response.GetStatus().GetCreatedAt()).To(Equal(createdAt.UnixNano()))
			// A container whose start never arrived has no start time. It
			// must fall back to the creation time instead of reporting the
			// zero time wrapped into the year 1754 (issue #10688).
			Expect(response.GetStatus().GetStartedAt()).
				To(Equal(response.GetStatus().GetCreatedAt()))
			// An unset finish time is reported as unknown (0) instead of
			// being wrapped as well.
			Expect(response.GetStatus().GetFinishedAt()).To(Equal(int64(0)))
		})

		It("should preserve the reported times of a started container", func() {
			// Given
			setupSUT()
			addContainerAndSandbox()

			createdAt := time.Now().Add(-2 * time.Hour)
			startedAt := time.Now().Add(-time.Hour)
			finishedAt := time.Now()
			testContainer.SetStateAndSpoofPid(&oci.ContainerState{
				Created:  createdAt,
				ExitCode: new(int32(0)),
				Started:  startedAt,
				Finished: finishedAt,
				State:    specs.State{Status: oci.ContainerStateStopped},
			})

			// When
			response, err := sut.ContainerStatus(context.Background(),
				&types.ContainerStatusRequest{ContainerId: testContainer.ID()})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(response.GetStatus().GetStartedAt()).To(Equal(startedAt.UnixNano()))
			Expect(response.GetStatus().GetFinishedAt()).To(Equal(finishedAt.UnixNano()))
		})

		It("should preserve the finish time when falling back to the creation time", func() {
			// Mirrors the reported failure of issue #10688: a container whose
			// start never arrived is stopped later and gets a valid finish
			// time while its start time stays unset.
			// Given
			setupSUT()
			addContainerAndSandbox()

			createdAt := time.Now().Add(-2 * time.Minute)
			finishedAt := time.Now()
			testContainer.SetStateAndSpoofPid(&oci.ContainerState{
				Created:  createdAt,
				ExitCode: new(int32(137)),
				Finished: finishedAt,
				State:    specs.State{Status: oci.ContainerStateStopped},
			})

			// When
			response, err := sut.ContainerStatus(context.Background(),
				&types.ContainerStatusRequest{ContainerId: testContainer.ID()})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			status := response.GetStatus()
			Expect(status.GetState()).To(Equal(types.ContainerState_CONTAINER_EXITED))
			Expect(status.GetExitCode()).To(Equal(int32(137)))
			Expect(status.GetReason()).To(Equal("Error"))
			Expect(status.GetStartedAt()).To(Equal(createdAt.UnixNano()))
			Expect(status.GetFinishedAt()).To(Equal(finishedAt.UnixNano()))
		})

		It("should report the requested image when the image has no name", func() {
			// Given
			setupSUT()
			addContainerAndSandbox()
			testContainer.SetStateAndSpoofPid(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})

			// When
			response, err := sut.ContainerStatus(context.Background(),
				&types.ContainerStatusRequest{ContainerId: testContainer.ID()})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response.GetStatus().GetImage().GetImage()).To(Equal("pauseImage"))
		})

		It("should fail with invalid container ID", func() {
			// Given
			// When
			response, err := sut.ContainerStatus(context.Background(),
				&types.ContainerStatusRequest{})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})

		It("should fail with invalid container metadata", func() {
			// Given
			setupSUT()
			addContainerAndSandbox()
			testContainer.AddVolume(oci.ContainerVolume{})
			testContainer.SetStateAndSpoofPid(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})
			testContainer.SetSpec(&specs.Spec{Version: "1.0.0"})

			gomock.InOrder(
				runtimeServerMock.EXPECT().GetContainerMetadata(gomock.Any()).
					Return(storage.RuntimeContainerMetadata{}, errors.New("not implemented")),
			)
			// When
			response, err := sut.ContainerStatus(context.Background(),
				&types.ContainerStatusRequest{
					Verbose:     true,
					ContainerId: testContainer.ID(),
				})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})
	})
})
