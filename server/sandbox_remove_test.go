package server_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	cstorage "go.podman.io/storage"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
)

// The actual test suite.
var _ = t.Describe("PodSandboxRemove", func() {
	ctx := context.TODO()
	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
		setupSUT()
	})

	AfterEach(afterEach)

	t.Describe("PodSandboxRemove", func() {
		It("should fail when sandbox is not created", func() {
			// Given
			Expect(sut.AddSandbox(ctx, testSandbox)).To(Succeed())
			Expect(sut.PodIDIndex().Add(testSandbox.ID())).To(Succeed())

			// When
			_, err := sut.RemovePodSandbox(context.Background(),
				&types.RemovePodSandboxRequest{PodSandboxId: testSandbox.ID()})

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed on retry after a failure past the infra container removal", func() {
			// Given
			Expect(sut.AddSandbox(ctx, testSandbox)).To(Succeed())
			Expect(testSandbox.SetInfraContainer(testContainer)).To(Succeed())
			Expect(sut.CtrIDIndex().Add(testContainer.ID())).To(Succeed())
			Expect(sut.PodIDIndex().Add(testSandbox.ID())).To(Succeed())
			testSandbox.SetShmPath(sandbox.DevShmPath)
			testSandbox.SetCreated()
			testSandbox.SetStopped(ctx, false)

			// An invalid bandwidth annotation fails the network teardown, which
			// runs after the infra container got removed.
			testSandbox.Annotations()["kubernetes.io/egress-bandwidth"] = "invalid"

			gomock.InOrder(
				ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
					Return(nil),
				runtimeServerMock.EXPECT().DeleteContainer(gomock.Any(), testContainer.ID()).
					Return(nil),
				ociRuntimeMock.EXPECT().DeleteContainer(gomock.Any(), testContainer).
					Return(nil),
				runtimeServerMock.EXPECT().DeleteContainer(gomock.Any(), testContainer.ID()).
					Return(cstorage.ErrContainerUnknown),
			)
			sut.Runtime().SetRuntimeImpl(testContainer.ID(), ociRuntimeMock)

			_, err := sut.RemovePodSandbox(ctx,
				&types.RemovePodSandboxRequest{PodSandboxId: testSandbox.ID()})
			Expect(err).To(MatchError(ContainSubstring("stop pod network")))

			_, err = sut.CtrIDIndex().Get(testContainer.ID())
			Expect(err).To(HaveOccurred())
			Expect(sut.GetSandbox(testSandbox.ID())).NotTo(BeNil())

			// The network teardown succeeds on the next attempt.
			Expect(testSandbox.SetNetworkStopped(ctx, false)).To(Succeed())
			// A successful runtime deletion drops the runtime implementation of
			// the container. Inject the mock again, otherwise the retry would
			// create a real runtime implementation from the config.
			sut.Runtime().SetRuntimeImpl(testContainer.ID(), ociRuntimeMock)

			// When
			_, err = sut.RemovePodSandbox(ctx,
				&types.RemovePodSandboxRequest{PodSandboxId: testSandbox.ID()})

			// Then
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.GetSandbox(testSandbox.ID())).To(BeNil())
			_, err = sut.PodIDIndex().Get(testSandbox.ID())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with empty sandbox ID", func() {
			// When
			_, err := sut.StopPodSandbox(context.Background(),
				&types.StopPodSandboxRequest{})

			// Then
			Expect(err).To(HaveOccurred())
		})
	})
})
