package server_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/memorystore"
	"github.com/cri-o/cri-o/internal/oci"
)

// The actual test suite.
var _ = t.Describe("UpdatePodSandbox", func() {
	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
		setupSUT()
	})

	AfterEach(afterEach)

	t.Describe("UpdatePodSandbox", func() {
		It("should succeed ", func() {
			// Given
			addContainerAndSandbox()

			// When
			_, err := sut.UpdatePodSandboxResources(context.Background(),
				&types.UpdatePodSandboxResourcesRequest{PodSandboxId: testSandbox.ID()})

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should error with unavailable sandbox", func() {
			// Given
			// When
			_, err := sut.UpdatePodSandboxResources(context.Background(),
				&types.UpdatePodSandboxResourcesRequest{PodSandboxId: "invalid"})

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should refresh the pod resources stored on the sandbox", func() {
			// Given
			addContainerAndSandbox()
			Expect(testSandbox.PodLinuxOverhead()).To(BeNil())
			Expect(testSandbox.PodLinuxResources()).To(BeNil())

			overhead := &types.LinuxContainerResources{CpuPeriod: 20000}
			resources := &types.LinuxContainerResources{MemoryLimitInBytes: 4096}

			// When
			_, err := sut.UpdatePodSandboxResources(context.Background(),
				&types.UpdatePodSandboxResourcesRequest{
					PodSandboxId: testSandbox.ID(),
					Overhead:     overhead,
					Resources:    resources,
				})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(testSandbox.PodLinuxOverhead()).To(Equal(overhead))
			Expect(testSandbox.PodLinuxResources()).To(Equal(resources))
		})

		It("should keep the stored pod resources when the request carries none", func() {
			// Given
			overhead := &types.LinuxContainerResources{CpuPeriod: 20000}
			resources := &types.LinuxContainerResources{MemoryLimitInBytes: 4096}

			sbox := sandbox.NewBuilder()
			sbox.SetID("resizedSandboxID")
			sbox.SetName("resizedSandboxName")
			sbox.SetLogDir("test")
			sbox.SetShmPath("test")
			sbox.SetNamespace("")
			sbox.SetKubeName("")
			sbox.SetMountLabel("")
			sbox.SetProcessLabel("")
			sbox.SetCgroupParent("")
			sbox.SetRuntimeHandler("")
			sbox.SetResolvPath("")
			sbox.SetHostname("")
			sbox.SetPortMappings([]*hostport.PortMapping{})
			sbox.SetHostNetwork(false)
			sbox.SetUsernsMode("")
			sbox.SetPodLinuxOverhead(overhead)
			sbox.SetPodLinuxResources(resources)
			sbox.SetCreatedAt(time.Now())
			Expect(sbox.SetCRISandbox(
				sbox.ID(),
				make(map[string]string),
				make(map[string]string),
				&types.PodSandboxMetadata{},
			)).To(Succeed())
			sbox.SetPrivileged(false)
			sbox.SetContainers(memorystore.New[*oci.Container]())
			resizedSandbox, err := sbox.GetSandbox()
			Expect(err).ToNot(HaveOccurred())

			Expect(sut.AddSandbox(context.Background(), resizedSandbox)).To(Succeed())
			Expect(sut.PodIDIndex().Add(resizedSandbox.ID())).To(Succeed())
			resizedSandbox.SetCreated()

			// When
			_, err = sut.UpdatePodSandboxResources(context.Background(),
				&types.UpdatePodSandboxResourcesRequest{PodSandboxId: resizedSandbox.ID()})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(resizedSandbox.PodLinuxOverhead()).To(Equal(overhead))
			Expect(resizedSandbox.PodLinuxResources()).To(Equal(resources))
		})
	})
})
