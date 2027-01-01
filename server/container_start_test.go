package server_test

import (
	"context"
	"errors"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/oci"
)

// The actual test suite.
var _ = t.Describe("ContainerStart", func() {
	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
		mockRuntimeInLibConfig()
		setupSUT()
	})

	AfterEach(afterEach)

	t.Describe("ContainerStart", func() {
		It("should fail with container not in created state", func() {
			// Given
			addContainerAndSandbox()

			// When
			_, err := sut.StartContainer(context.Background(),
				&types.StartContainerRequest{
					ContainerId: testContainer.ID(),
				})

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid container ID", func() {
			// Given
			// When
			_, err := sut.StartContainer(context.Background(),
				&types.StartContainerRequest{})

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid container state", func() {
			// Given
			addContainerAndSandbox()

			// When
			_, err := sut.StartContainer(context.Background(),
				&types.StartContainerRequest{
					ContainerId: testContainer.ID(),
				},
			)

			// Then
			Expect(err).To(HaveOccurred())
		})

		DescribeTable("should complete failed-start cleanup after request ends",
			func(
				makeCtx func() (context.Context, context.CancelFunc),
				onStart func(context.Context, context.CancelFunc),
				deleteErr error,
			) {
				// Given
				testContainer.SetState(&oci.ContainerState{
					State: specs.State{Status: oci.ContainerStateCreated},
				})
				_ = os.Remove(testContainer.StatePath())
				addContainerAndSandbox()

				ociRuntimeMock.EXPECT().
					ProbeMonitor(gomock.Any(), testContainer).
					Return(nil).
					AnyTimes()
				sut.Runtime().SetRuntimeImpl(testContainer.ID(), ociRuntimeMock)

				expectActiveCleanupCtx := func(cleanupCtx context.Context) {
					GinkgoHelper()
					Expect(cleanupCtx.Err()).ToNot(HaveOccurred())

					_, hasDeadline := cleanupCtx.Deadline()
					Expect(hasDeadline).To(BeTrue())
				}

				reqCtx, cancel := makeCtx()
				DeferCleanup(cancel)

				calls := []any{
					ociRuntimeMock.EXPECT().
						StartContainer(gomock.Any(), testContainer).
						DoAndReturn(func(ctx context.Context, _ *oci.Container) error {
							onStart(ctx, cancel)

							return errors.New("start failed")
						}),
					ociRuntimeMock.EXPECT().
						StopContainer(gomock.Any(), testContainer, int64(0)).
						DoAndReturn(func(ctx context.Context, _ *oci.Container, _ int64) error {
							expectActiveCleanupCtx(ctx)

							return nil
						}),
					runtimeServerMock.EXPECT().
						StopContainer(gomock.Any(), testContainer.ID()).
						DoAndReturn(func(ctx context.Context, _ string) error {
							expectActiveCleanupCtx(ctx)

							return nil
						}),
					ociRuntimeMock.EXPECT().
						UpdateContainerStatus(gomock.Any(), testContainer).
						Times(2).
						DoAndReturn(func(ctx context.Context, _ *oci.Container) error {
							expectActiveCleanupCtx(ctx)

							return nil
						}),
					ociRuntimeMock.EXPECT().
						DeleteContainer(gomock.Any(), testContainer).
						DoAndReturn(func(ctx context.Context, _ *oci.Container) error {
							expectActiveCleanupCtx(ctx)
							// Clear postStopCleanup's file so the final assertions
							// prove whether StartContainer's deferred state write ran.
							_ = os.Remove(testContainer.StatePath())

							return deleteErr
						}),
				}
				if deleteErr == nil {
					calls = append(calls, runtimeServerMock.EXPECT().
						DeleteContainer(gomock.Any(), testContainer.ID()).
						DoAndReturn(func(ctx context.Context, _ string) error {
							expectActiveCleanupCtx(ctx)

							return nil
						}),
					)
				} else {
					calls = append(calls, ociRuntimeMock.EXPECT().
						UpdateContainerStatus(gomock.Any(), testContainer).
						DoAndReturn(func(ctx context.Context, _ *oci.Container) error {
							expectActiveCleanupCtx(ctx)

							return nil
						}),
					)
				}

				gomock.InOrder(calls...)

				// When
				_, err := sut.StartContainer(reqCtx,
					&types.StartContainerRequest{
						ContainerId: testContainer.ID(),
					},
				)

				// Then
				Expect(err).To(HaveOccurred())

				if deleteErr == nil {
					Expect(sut.GetContainer(context.Background(), testContainer.ID())).To(BeNil())

					_, statErr := os.Stat(testContainer.StatePath())
					Expect(os.IsNotExist(statErr)).To(BeTrue())
				} else {
					Expect(testContainer.State().Error).To(ContainSubstring("start failed"))

					stateBytes, readErr := os.ReadFile(testContainer.StatePath())
					Expect(readErr).ToNot(HaveOccurred())
					Expect(string(stateBytes)).To(ContainSubstring("start failed"))
				}
			},
			Entry("when canceled",
				func() (context.Context, context.CancelFunc) {
					return context.WithTimeout(context.Background(), 30*time.Second)
				},
				func(_ context.Context, cancel context.CancelFunc) {
					cancel()
				},
				nil,
			),
			Entry("when deadline expires",
				func() (context.Context, context.CancelFunc) {
					return context.WithTimeout(context.Background(), 20*time.Millisecond)
				},
				func(ctx context.Context, _ context.CancelFunc) {
					Eventually(ctx.Done(), 5*time.Second).Should(BeClosed())
					Expect(ctx.Err()).To(MatchError(context.DeadlineExceeded))
				},
				nil,
			),
			Entry("when canceled and removal fails",
				func() (context.Context, context.CancelFunc) {
					return context.WithTimeout(context.Background(), 30*time.Second)
				},
				func(_ context.Context, cancel context.CancelFunc) {
					cancel()
				},
				errors.New("delete failed"),
			),
		)
	})
})
