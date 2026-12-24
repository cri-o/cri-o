package server_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/node"
)

// The actual test suite.
var _ = t.Describe("Status", func() {
	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
		setupSUT()
	})

	AfterEach(afterEach)

	t.Describe("Status", func() {
		It("should succeed", func() {
			// When
			response, err := sut.Status(context.Background(),
				&types.StatusRequest{})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(len(response.GetStatus().GetConditions())).To(BeEquivalentTo(2))

			for _, condition := range response.GetStatus().GetConditions() {
				Expect(condition.GetStatus()).To(BeTrue())
			}
		})

		It("should succeed when CNI plugin status errors", func() {
			// When
			response, err := sut.Status(context.Background(),
				&types.StatusRequest{})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(len(response.GetStatus().GetConditions())).To(BeEquivalentTo(2))

			for _, condition := range response.GetStatus().GetConditions() {
				Expect(condition.GetStatus()).To(BeTrue())
			}
		})

		It("should return info as part of a verbose response", func() {
			// When
			response, err := sut.Status(context.Background(),
				&types.StatusRequest{Verbose: true})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(response.GetInfo()).NotTo(BeNil())
		})

		It("should advertise default network none support", func() {
			// When
			response, err := sut.Status(context.Background(),
				&types.StatusRequest{})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(response.GetFeatures()).NotTo(BeNil())
			Expect(response.GetFeatures().GetDefaultNetworkNone()).To(BeTrue())
		})
	})
})

var _ = t.Describe("Status cgroup mount mode", func() {
	BeforeEach(beforeEach)
	AfterEach(afterEach)

	It("should be advertised when the host supports writable cgroups", func() {
		serverConfig.SetCheckpointRestore(false)
		setupSUT()

		hasNsdelegate, err := node.CgroupHasNsdelegate()
		Expect(err).ToNot(HaveOccurred())

		response, err := sut.Status(context.Background(), &types.StatusRequest{})

		Expect(err).ToNot(HaveOccurred())
		Expect(response.GetFeatures().GetCgroupMountMode()).To(Equal(hasNsdelegate))
	})

	It("should not be advertised while checkpoint/restore is enabled", func() {
		serverConfig.SetCheckpointRestore(true)
		setupSUT()

		response, err := sut.Status(context.Background(), &types.StatusRequest{})

		Expect(err).ToNot(HaveOccurred())
		Expect(response.GetFeatures().GetCgroupMountMode()).To(BeFalse())
	})
})
