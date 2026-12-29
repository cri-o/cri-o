package server_test

import (
	"context"
	"runtime"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/storage/pkg/unshare"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/storage"
)

// The actual test suite.
var _ = t.Describe("RunPodSandbox", func() {
	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
		setupSUT()
	})

	AfterEach(afterEach)

	t.Describe("RunPodSandbox", func() {
		It("rejects unknown pod network modes", func() {
			response, err := sut.RunPodSandbox(context.Background(), &types.RunPodSandboxRequest{
				Config: &types.PodSandboxConfig{PodNetwork: types.PodNetwork(42)},
			})

			Expect(err).To(MatchError("unsupported pod network: 42"))
			Expect(response).To(BeNil())
		})

		It("ignores pod network modes outside a pod network namespace", func() {
			for _, namespaceMode := range []types.NamespaceMode{
				types.NamespaceMode_NODE,
				types.NamespaceMode_CONTAINER,
				types.NamespaceMode_TARGET,
			} {
				for _, podNetwork := range []types.PodNetwork{
					types.PodNetwork_POD_NETWORK_ISOLATED,
					types.PodNetwork(42),
				} {
					req := &types.RunPodSandboxRequest{Config: &types.PodSandboxConfig{
						PodNetwork: podNetwork,
						PortMappings: []*types.PortMapping{
							{HostPort: 8080},
						},
						Linux: &types.LinuxPodSandboxConfig{
							SecurityContext: &types.LinuxSandboxSecurityContext{
								NamespaceOptions: &types.NamespaceOption{Network: namespaceMode},
							},
						},
					}}

					_, err := sut.RunPodSandbox(context.Background(), req)
					Expect(err).To(MatchError("setting sandbox config: metadata is nil"))
					Expect(req.GetConfig().GetPodNetwork()).
						To(Equal(types.PodNetwork_POD_NETWORK_DEFAULT))
				}
			}
		})

		It("rejects host port mappings for isolated pods", func() {
			if runtime.GOOS != "linux" {
				Skip("isolated pod networking is only supported on Linux")
			}

			response, err := sut.RunPodSandbox(context.Background(), &types.RunPodSandboxRequest{
				Config: &types.PodSandboxConfig{
					PodNetwork: types.PodNetwork_POD_NETWORK_ISOLATED,
					PortMappings: []*types.PortMapping{
						{HostPort: 0},
						{HostPort: 8080},
					},
				},
			})

			Expect(err).To(MatchError(
				"host port mappings are not supported with isolated pod networking",
			))
			Expect(response).To(BeNil())
		})

		DescribeTable("allows compatible pod port mappings",
			func(podNetwork types.PodNetwork, hostPort int32) {
				if podNetwork == types.PodNetwork_POD_NETWORK_ISOLATED && runtime.GOOS != "linux" {
					Skip("isolated pod networking is only supported on Linux")
				}

				_, err := sut.RunPodSandbox(context.Background(), &types.RunPodSandboxRequest{
					Config: &types.PodSandboxConfig{
						PodNetwork:   podNetwork,
						PortMappings: []*types.PortMapping{{HostPort: hostPort}},
					},
				})

				Expect(err).To(MatchError("setting sandbox config: metadata is nil"))
			},
			Entry("isolated without a host port", types.PodNetwork_POD_NETWORK_ISOLATED, int32(0)),
			Entry("default with a host port", types.PodNetwork_POD_NETWORK_DEFAULT, int32(8080)),
		)

		// TODO(sgrunert): refactor the internal function to reduce the
		// cyclomatic complexity and test it separately
		It("should fail when container creation errors", func() {
			if unshare.IsRootless() {
				Skip("should run as root")
			}

			// Given
			gomock.InOrder(
				runtimeServerMock.EXPECT().CreatePodSandbox(gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(storage.ContainerInfo{
						RunDir: "/tmp",
						Config: &v1.Image{Config: v1.ImageConfig{}},
					}, nil),
				runtimeServerMock.EXPECT().GetContainerMetadata(gomock.Any()).
					Return(storage.RuntimeContainerMetadata{}, nil),
				runtimeServerMock.EXPECT().SetContainerMetadata(gomock.Any(),
					gomock.Any()).Return(nil),
				runtimeServerMock.EXPECT().DeleteContainer(gomock.Any(), gomock.Any()).
					Return(nil),
			)

			// When
			response, err := sut.RunPodSandbox(context.Background(),
				&types.RunPodSandboxRequest{Config: &types.PodSandboxConfig{
					Metadata: &types.PodSandboxMetadata{
						Name:      "name",
						Namespace: "default",
						Uid:       "uid",
					},
					LogDirectory: "/tmp",
					Linux: &types.LinuxPodSandboxConfig{
						SecurityContext: &types.LinuxSandboxSecurityContext{
							NamespaceOptions: &types.NamespaceOption{
								Ipc: types.NamespaceMode_NODE,
							},
						},
					},
				}})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})

		It("should fail when cgroup namespace options are set", func() {
			for _, mode := range []types.NamespaceMode{
				types.NamespaceMode_POD,
				types.NamespaceMode_CONTAINER,
				types.NamespaceMode_NODE,
				types.NamespaceMode_TARGET,
			} {
				// Given
				// When
				response, err := sut.RunPodSandbox(context.Background(),
					&types.RunPodSandboxRequest{Config: &types.PodSandboxConfig{
						Metadata: &types.PodSandboxMetadata{
							Name:      "name",
							Namespace: "default",
							Uid:       "uid",
						},
						Linux: &types.LinuxPodSandboxConfig{
							SecurityContext: &types.LinuxSandboxSecurityContext{
								NamespaceOptions: &types.NamespaceOption{
									CgroupnsOptions: &types.CgroupNamespace{Mode: mode},
								},
							},
						},
					}})

				// Then
				Expect(err).To(MatchError(ContainSubstring("must not be set for sandbox")))
				Expect(response).To(BeNil())
			}
		})

		It("should fail when metadata is nil", func() {
			// Given
			// When
			response, err := sut.RunPodSandbox(context.Background(),
				&types.RunPodSandboxRequest{Config: &types.PodSandboxConfig{}})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})

		It("should fail when metadata kubeName is nil", func() {
			// Given
			// When
			response, err := sut.RunPodSandbox(context.Background(),
				&types.RunPodSandboxRequest{Config: &types.PodSandboxConfig{
					Metadata: &types.PodSandboxMetadata{},
				}})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})

		It("should fail when metadata namespace is not provided", func() {
			// Given
			// When
			response, err := sut.RunPodSandbox(context.Background(),
				&types.RunPodSandboxRequest{Config: &types.PodSandboxConfig{
					Metadata: &types.PodSandboxMetadata{
						Name: "name",
					},
				}})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})

		It("should fail with relative log path", func() {
			// Given
			gomock.InOrder(
				runtimeServerMock.EXPECT().CreatePodSandbox(gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(storage.ContainerInfo{}, nil),
				runtimeServerMock.EXPECT().DeleteContainer(gomock.Any(), gomock.Any()).
					Return(nil),
			)

			// When
			response, err := sut.RunPodSandbox(context.Background(),
				&types.RunPodSandboxRequest{Config: &types.PodSandboxConfig{
					Metadata: &types.PodSandboxMetadata{
						Name:      "name",
						Namespace: "default",
						Uid:       "uid",
					},
					Linux: &types.LinuxPodSandboxConfig{
						SecurityContext: &types.LinuxSandboxSecurityContext{
							NamespaceOptions: &types.NamespaceOption{},
							SelinuxOptions:   &types.SELinuxOption{},
							RunAsUser:        &types.Int64Value{},
							RunAsGroup:       &types.Int64Value{},
						},
					},
					LogDirectory: "./tmp",
				}})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})
	})
})
