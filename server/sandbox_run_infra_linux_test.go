package server_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/resourcestore"
	"github.com/cri-o/cri-o/internal/runtimehandlerhooks"
	"github.com/cri-o/cri-o/pkg/config"
)

// failingPreStartHooks fails the PreStart hook. No other hook gets called on
// the tested paths.
type failingPreStartHooks struct {
	runtimehandlerhooks.RuntimeHandlerHooks
}

func (failingPreStartHooks) PreStart(context.Context, *oci.Container, *sandbox.Sandbox) error {
	return errors.New("pre-start failed")
}

var _ = t.Describe("CreateAndStartInfraContainer", func() {
	ctx := context.TODO()

	BeforeEach(func() {
		beforeEach()
		setupSUT()

		Expect(sut.AddSandbox(ctx, testSandbox)).To(Succeed())
		Expect(testSandbox.SetInfraContainer(testContainer)).To(Succeed())
		sut.Runtime().SetRuntimeImpl(testContainer.ID(), ociRuntimeMock)

		ociRuntimeMock.EXPECT().UpdateContainerStatus(gomock.Any(), testContainer).
			Return(nil).AnyTimes()
		ociRuntimeMock.EXPECT().CreateContainer(gomock.Any(), testContainer, gomock.Any(), false).
			Return(nil)
	})

	AfterEach(afterEach)

	It("should delete the runtime container if the start fails", func() {
		// Given
		resourceCleaner := resourcestore.NewResourceCleaner()

		gomock.InOrder(
			ociRuntimeMock.EXPECT().StartContainer(gomock.Any(), testContainer).
				Return(errors.New("start failed")),
			ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
				Return(nil),
		)

		// When
		err := sut.CreateAndStartInfraContainer(ctx, testSandbox, testContainer, resourceCleaner)

		// Then
		Expect(err).To(MatchError("start failed"))
		Expect(resourceCleaner.Cleanup()).To(Succeed())
	})

	It("should delete the runtime container if the PreStart hook fails", func() {
		// Given
		resourceCleaner := resourcestore.NewResourceCleaner()

		serverConfig.Runtimes[runtimehandlerhooks.HighPerformance] = &config.RuntimeHandler{}
		testSandbox.SetRuntimeHandler(runtimehandlerhooks.HighPerformance)
		sut.HooksRetriever().SetHighPerformanceHooks(failingPreStartHooks{})

		ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
			Return(nil)

		// When
		err := sut.CreateAndStartInfraContainer(ctx, testSandbox, testContainer, resourceCleaner)

		// Then
		Expect(err).To(MatchError(ContainSubstring("pre-start failed")))
		Expect(resourceCleaner.Cleanup()).To(Succeed())
	})

	It("should stop the runtime container before deleting it", func() {
		// Given
		resourceCleaner := resourcestore.NewResourceCleaner()

		gomock.InOrder(
			ociRuntimeMock.EXPECT().StartContainer(gomock.Any(), testContainer).
				Return(nil),
			ociRuntimeMock.EXPECT().StopContainer(gomock.Any(), testContainer, gomock.Any()).
				Return(nil),
			ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
				Return(nil),
		)
		runtimeServerMock.EXPECT().StopContainer(gomock.Any(), testContainer.ID()).
			Return(nil)

		// When
		err := sut.CreateAndStartInfraContainer(ctx, testSandbox, testContainer, resourceCleaner)

		// Then
		Expect(err).NotTo(HaveOccurred())
		Expect(resourceCleaner.Cleanup()).To(Succeed())
	})

	It("should retry a failed stop and deletion of the runtime container", func() {
		// Given
		resourceCleaner := resourcestore.NewResourceCleaner()

		gomock.InOrder(
			ociRuntimeMock.EXPECT().StartContainer(gomock.Any(), testContainer).
				Return(nil),
			ociRuntimeMock.EXPECT().StopContainer(gomock.Any(), testContainer, gomock.Any()).
				Return(errors.New("stop failed")),
			ociRuntimeMock.EXPECT().StopContainer(gomock.Any(), testContainer, gomock.Any()).
				Return(nil),
			ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
				Return(errors.New("delete failed")),
			ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
				Return(nil),
		)
		runtimeServerMock.EXPECT().StopContainer(gomock.Any(), testContainer.ID()).
			Return(nil)

		err := sut.CreateAndStartInfraContainer(ctx, testSandbox, testContainer, resourceCleaner)
		Expect(err).NotTo(HaveOccurred())

		// When
		err = resourceCleaner.Cleanup()

		// Then
		Expect(err).NotTo(HaveOccurred())
	})

	It("should kill the runtime container right away after the request got canceled", func() {
		// Given
		resourceCleaner := resourcestore.NewResourceCleaner()
		reqCtx, cancel := context.WithTimeout(ctx, time.Hour)

		gomock.InOrder(
			ociRuntimeMock.EXPECT().StartContainer(gomock.Any(), testContainer).
				Return(nil),
			ociRuntimeMock.EXPECT().StopContainer(gomock.Any(), testContainer, int64(0)).
				Return(nil),
			ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
				Return(nil),
		)
		runtimeServerMock.EXPECT().StopContainer(gomock.Any(), testContainer.ID()).
			Return(nil)

		err := sut.CreateAndStartInfraContainer(reqCtx, testSandbox, testContainer, resourceCleaner)
		Expect(err).NotTo(HaveOccurred())

		// When
		cancel()

		// Then
		Expect(resourceCleaner.Cleanup()).To(Succeed())
	})
})
