package lib_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/annotations"
	"github.com/cri-o/cri-o/internal/lib"
	"github.com/cri-o/cri-o/internal/oci"
	libconfig "github.com/cri-o/cri-o/pkg/config"
	runnerMock "github.com/cri-o/cri-o/test/mocks/cmdrunner"
	"github.com/cri-o/cri-o/utils/cmdrunner"
)

// The actual test suite.
var _ = t.Describe("ContainerServer", func() {
	ctx := context.TODO()
	// Prepare the sut
	BeforeEach(beforeEach)

	t.Describe("New", func() {
		It("should succeed with default config", func() {
			// Given
			// Create temp lockfile
			tmpfile, err := os.CreateTemp("", "lockfile")
			Expect(err).ToNot(HaveOccurred())

			defer os.Remove(tmpfile.Name())

			Expect(tmpfile.Close()).To(Succeed())
			// Setup config
			config, err := libconfig.DefaultConfig()
			Expect(err).ToNot(HaveOccurred())

			config.HooksDir = []string{}
			// so we have permission to make a directory within it
			config.ContainerAttachSocketDir = t.MustTempDir("crio")
			// Simulate a clean shutdown. Otherwise, when running tests as root on
			// a system where cri-o is already installed, we hit non-mocked functions
			// in lib.New internal/lib/container_server.go in if condition
			// `if config.InternalRepair && ShutdownWasUnclean(config)`.
			config.CleanShutdownFile = t.MustTempFile("clean.shutdown")

			// Specify mocks
			gomock.InOrder(
				libMock.EXPECT().GetStore().Return(storeMock, nil),
				libMock.EXPECT().GetData().Return(config),
			)

			// When
			server, err := lib.New(context.Background(), libMock)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(server).NotTo(BeNil())
		})

		It("should fail when GetStore fails", func() {
			// Given
			gomock.InOrder(
				libMock.EXPECT().GetStore().Return(nil, t.TestError),
			)

			// When
			server, err := lib.New(context.Background(), libMock)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(server).To(BeNil())
		})

		It("should fail when config is nil", func() {
			// Given
			// When
			server, err := lib.New(context.Background(), nil)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(server).To(BeNil())
		})
	})

	t.Describe("Getter", func() {
		It("should succeed to get the Runtime", func() {
			// Given
			// When
			res := sut.Runtime()

			// Then
			Expect(res).NotTo(BeNil())
		})

		It("should succeed to get the Store", func() {
			// Given
			// When
			res := sut.Store()

			// Then
			Expect(res).NotTo(BeNil())
			Expect(res).To(Equal(storeMock))
		})

		It("should succeed to get the StorageImageServer", func() {
			// Given
			// When
			res, err := sut.StorageImageServer(nil)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(res).NotTo(BeNil())
		})

		It("should succeed to get the CtrIDIndex", func() {
			// Given
			// When
			res := sut.CtrIDIndex()

			// Then
			Expect(res).NotTo(BeNil())
		})

		It("should succeed to get the PodIDIndex", func() {
			// Given
			// When
			res := sut.PodIDIndex()

			// Then
			Expect(res).NotTo(BeNil())
		})

		It("should succeed to get the Config", func() {
			// Given
			// When
			res := sut.Config()

			// Then
			Expect(res).NotTo(BeNil())
		})

		It("should succeed to get the StorageRuntimeServer", func() {
			// Given
			// When
			res, err := sut.StorageRuntimeServer(nil)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(res).NotTo(BeNil())
		})
	})

	t.Describe("LoadSandbox", func() {
		It("defaults to pod networking for legacy sandboxes", func() {
			// Given
			createDummyState()
			mockDirs(testManifest)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).ToNot(HaveOccurred())
			Expect(sb.PodNetwork()).To(Equal(types.PodNetwork_POD_NETWORK_DEFAULT))
		})

		DescribeTable("restores networking from the PodNetwork annotation",
			func(expected types.PodNetwork) {
				createDummyState()

				manifest := bytes.Replace(
					testManifest,
					[]byte(`"annotations": {`),
					[]byte(
						`"annotations": {"io.kubernetes.cri-o.PodNetwork": "`+expected.String()+`",`,
					),
					1,
				)
				Expect(manifest).NotTo(Equal(testManifest))
				mockDirs(manifest)

				sb, err := sut.LoadSandbox(context.Background(), "id")
				Expect(err).NotTo(HaveOccurred())
				Expect(sb.PodNetwork()).To(Equal(expected))
			},
			Entry("default", types.PodNetwork_POD_NETWORK_DEFAULT),
			Entry("isolated", types.PodNetwork_POD_NETWORK_ISOLATED),
		)

		It("rejects an unknown PodNetwork annotation", func() {
			manifest := bytes.Replace(testManifest, []byte(`"annotations": {`),
				[]byte(`"annotations": {"io.kubernetes.cri-o.PodNetwork": "unknown",`), 1)
			storeMock.EXPECT().FromContainerDirectory("id", "config.json").Return(manifest, nil)

			sb, err := sut.LoadSandbox(context.Background(), "id")
			Expect(sb).To(BeNil())
			Expect(err).To(MatchError(`unknown pod network "unknown"`))
		})

		It("should succeed load infraContainer", func() {
			// Given
			createDummyState()
			mockDirs(testManifest)

			// When
			_, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.GetInfraContainer(context.Background(), sandboxID)).NotTo(BeNil())
		})

		It("should restore the runtime handler of a dropped infra container", func() {
			// Given
			createDummyState()
			mockDirs(bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.CNIResult": "{}"`),
				[]byte(`"io.kubernetes.cri-o.CNIResult": "{}",
					"io.kubernetes.cri-o.RuntimeHandler": "handler",
					"io.kubernetes.cri-o.InfraRuntimeHandler": "handler",
					"spoofed.crio.io": "true"`), 1,
			))

			// When
			_, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(err).ToNot(HaveOccurred())

			infra := sut.GetInfraContainer(context.Background(), sandboxID)
			Expect(infra.Spoofed()).To(BeTrue())
			Expect(infra.RuntimeHandler()).To(Equal("handler"))
		})

		It(
			"should restore a dropped infra container of an older CRI-O with the default handler",
			func() {
				// Given
				createDummyState()
				mockDirs(bytes.Replace(testManifest,
					[]byte(`"io.kubernetes.cri-o.CNIResult": "{}"`),
					[]byte(`"io.kubernetes.cri-o.CNIResult": "{}",
					"io.kubernetes.cri-o.RuntimeHandler": "handler",
					"spoofed.crio.io": "true"`), 1,
				))

				// When
				_, err := sut.LoadSandbox(context.Background(), "id")

				// Then
				Expect(err).ToNot(HaveOccurred())

				infra := sut.GetInfraContainer(context.Background(), sandboxID)
				Expect(infra.Spoofed()).To(BeTrue())
				Expect(infra.RuntimeHandler()).To(BeEmpty())
			},
		)

		It("should succeed with invalid network namespace", func() {
			// Given
			createDummyState()

			manifest := bytes.Replace(testManifest,
				[]byte(`{"type": "network", "path": "default"}`),
				[]byte(`{"type": "", "path": ""},{"type": "network", "path": ""}`), 1,
			)
			mockDirs(manifest)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with missing network namespace", func() {
			// Given
			createDummyState()

			manifest := bytes.Replace(testManifest,
				[]byte(`{"type": "network", "path": "default"}`),
				[]byte(`{}`), 1,
			)
			mockDirs(manifest)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail with empty pod ID", func() {
			// Given
			mockDirs(testManifest)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with wrong container ID", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.ContainerID": "sandboxID",`),
				[]byte(`"io.kubernetes.cri-o.ContainerID": "",`), 1,
			)
			mockDirs(manifest)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with wrong container volumes", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Volumes": "[{}]",`),
				[]byte(`"io.kubernetes.cri-o.Volumes": "wrong",`), 1,
			)
			mockDirs(manifest)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with failing container directory", func() {
			// Given
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(testManifest, nil),
				storeMock.EXPECT().ContainerRunDirectory(gomock.Any()).
					Return("", nil),
				storeMock.EXPECT().ContainerDirectory(gomock.Any()).
					Return("", t.TestError),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with failing container run directory", func() {
			// Given
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(testManifest, nil),
				storeMock.EXPECT().ContainerRunDirectory(gomock.Any()).
					Return("", t.TestError),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid namespace options", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.NamespaceOptions": "{}",`),
				[]byte(`"io.kubernetes.cri-o.NamespaceOptions": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid port mappings", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.PortMappings": "[]",`),
				[]byte(`"io.kubernetes.cri-o.PortMappings": "{}",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid kube annotations", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Annotations": "{}",`),
				[]byte(`"io.kubernetes.cri-o.Annotations": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid metadata", func() {
			// Given
			manifest := bytes.Replace(
				testManifest,
				[]byte(
					`"io.kubernetes.cri-o.Metadata": "{\"name\":\"testpod\",\"namespace\":\"default\",\"uid\":\"test-uid-123\",\"attempt\":0}",`,
				),
				[]byte(`"io.kubernetes.cri-o.Metadata": "",`),
				1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid labels", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Labels": "{}",`),
				[]byte(`"io.kubernetes.cri-o.Labels": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid network selinux labels", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"selinuxLabel": "system_u:system_r:container_runtime_t:s0"`),
				[]byte(`"selinuxLabel": "wrong"`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).NotTo(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with container directory", func() {
			// Given
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(nil, t.TestError),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with empty namespace", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Namespace": "default",`),
				[]byte(`"io.kubernetes.cri-o.Namespace": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with wrong PodLinuxOverhead", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.PodLinuxOverhead": "{}",`),
				[]byte(`"io.kubernetes.cri-o.PodLinuxOverhead": "wrong",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with wrong PodLinuxResources", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.PodLinuxResources": "{}",`),
				[]byte(`"io.kubernetes.cri-o.PodLinuxResources": "wrong",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with empty name annotation", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Name": "name",`),
				[]byte(`"io.kubernetes.cri-o.Name": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with empty metadata name", func() {
			// Given
			manifest := bytes.Replace(
				testManifest,
				[]byte(
					`"io.kubernetes.cri-o.Metadata": "{\"name\":\"testpod\",\"namespace\":\"default\",\"uid\":\"test-uid-123\",\"attempt\":0}",`,
				),
				[]byte(
					`"io.kubernetes.cri-o.Metadata": "{\"namespace\":\"default\",\"uid\":\"abc123\"}",`,
				),
				1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("should fail with empty metadata uid", func() {
			// Given
			manifest := bytes.Replace(
				testManifest,
				[]byte(
					`"io.kubernetes.cri-o.Metadata": "{\"name\":\"testpod\",\"namespace\":\"default\",\"uid\":\"test-uid-123\",\"attempt\":0}",`,
				),
				[]byte(
					`"io.kubernetes.cri-o.Metadata": "{\"name\":\"test\",\"namespace\":\"default\"}",`,
				),
				1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			sb, err := sut.LoadSandbox(context.Background(), "id")

			// Then
			Expect(sb).To(BeNil())
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("LoadContainer", func() {
		It("should succeed", func() {
			// Given
			createDummyState()
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			mockDirs(testManifest)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail with failing FromContainerDirectory", func() {
			// Given
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(nil, t.TestError),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with failing ContainerRunDirectory", func() {
			// Given
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(testManifest, nil),
				storeMock.EXPECT().ContainerRunDirectory(gomock.Any()).
					Return("", t.TestError),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with failing ContainerDirectory", func() {
			// Given
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(testManifest, nil),
				storeMock.EXPECT().ContainerRunDirectory(gomock.Any()).
					Return("", nil),
				storeMock.EXPECT().ContainerDirectory(gomock.Any()).
					Return("", t.TestError),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid manifest", func() {
			// Given
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return([]byte{}, nil),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid labels", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Labels": "{}",`),
				[]byte(`"io.kubernetes.cri-o.Labels": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid metadata", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Metadata": "{}",`),
				[]byte(`"io.kubernetes.cri-o.Metadata": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid kube annotations", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Annotations": "{}",`),
				[]byte(`"io.kubernetes.cri-o.Annotations": "",`), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with non CRI-O managed container", func() {
			// Given
			manifest := bytes.Replace(testManifest,
				[]byte(`"io.kubernetes.cri-o.Annotations": "{}",`),
				fmt.Appendf(nil, "%q: %q,", annotations.ContainerManager,
					annotations.ContainerManagerLibpod), 1,
			)
			gomock.InOrder(
				storeMock.EXPECT().
					FromContainerDirectory(gomock.Any(), gomock.Any()).
					Return(manifest, nil),
			)

			// When
			err := sut.LoadContainer(context.Background(), "id")

			// Then
			Expect(err).To(Equal(lib.ErrIsNonCrioContainer))
		})
	})

	t.Describe("ContainerStateToDisk", func() {
		It("waits for refresh while cached reads continue", func() {
			dir := GinkgoT().TempDir()
			c, err := oci.NewContainer("container-id", "container-name", dir, "",
				nil, nil, nil, "", nil, nil, "", &types.ContainerMetadata{},
				"sandbox-id", false, false, false, "", dir, time.Now(), "")
			Expect(err).ToNot(HaveOccurred())
			c.SetState(&oci.ContainerState{State: specs.State{Status: oci.ContainerStateCreated}})

			mockRuntimeInLibConfig()

			entered := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			runner := runnerMock.NewMockCommandRunner(mockCtrl)
			cmdrunner.SetMocked(runner)

			defer cmdrunner.ResetPrependedCmd()

			var calls sync.WaitGroup
			defer calls.Wait()
			defer unblock()

			runner.EXPECT().
				Command(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ string, _ ...string) *exec.Cmd {
					close(entered)
					<-release

					return exec.Command(
						"/usr/bin/printf",
						"%s",
						`{"status":"running","pid":123,"created":"2025-03-04T12:00:00Z"}`,
					)
				})

			refreshed := make(chan error, 1)

			calls.Go(func() {
				refreshed <- sut.Runtime().UpdateContainerStatus(ctx, c)
			})

			Eventually(entered).WithTimeout(time.Second).Should(BeClosed())

			observed := make(chan *oci.ContainerState, 1)

			calls.Go(func() {
				c.SetSeccompKilled("Used forbidden syscalls: chmod")

				observed <- c.State()
			})

			var snapshot *oci.ContainerState
			Eventually(observed).WithTimeout(time.Second).Should(Receive(&snapshot))
			Expect(snapshot.Status).To(BeEquivalentTo(oci.ContainerStateCreated))

			persisted := make(chan error, 1)

			calls.Go(func() {
				persisted <- sut.ContainerStateToDisk(ctx, c)
			})

			Consistently(persisted, 100*time.Millisecond).ShouldNot(Receive())

			unblock()
			Eventually(refreshed).WithTimeout(time.Second).Should(Receive(Succeed()))
			Eventually(persisted).WithTimeout(time.Second).Should(Receive(Succeed()))

			data, err := os.ReadFile(c.StatePath())
			Expect(err).ToNot(HaveOccurred())

			var persistedState oci.ContainerState
			Expect(json.Unmarshal(data, &persistedState)).To(Succeed())
			Expect(persistedState.Status).To(BeEquivalentTo(oci.ContainerStateRunning))
			Expect(persistedState.Pid).To(Equal(123))
			Expect(persistedState.Created).To(Equal(time.Date(2025, 3, 4, 12, 0, 0, 0, time.UTC)))
			Expect(persistedState.SeccompKilled).To(BeTrue())
			Expect(persistedState.Error).To(Equal("Used forbidden syscalls: chmod"))
		})

		It("should fail when state path invalid", func() {
			// Given
			container, err := oci.NewContainer(containerID, "", "", "",
				make(map[string]string), make(map[string]string),
				make(map[string]string), "", nil, nil, "",
				&types.ContainerMetadata{}, sandboxID, false,
				false, false, "", "/invalid", time.Now(), "")
			Expect(err).ToNot(HaveOccurred())

			// When
			err = sut.ContainerStateToDisk(context.Background(), container)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ReserveContainerName", func() {
		It("should succeed", func() {
			// Given
			// When
			name, err := sut.ReserveContainerName("id", "name")

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(name).To(Equal("name"))
		})

		It("should fail when reserved twice", func() {
			// Given
			_, err := sut.ReserveContainerName("someID", "name")
			Expect(err).ToNot(HaveOccurred())

			// When
			_, err = sut.ReserveContainerName("anotherID", "name")

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ReservePodName", func() {
		It("should succeed", func() {
			// Given
			// When
			name, err := sut.ReservePodName("id", "name")

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(name).To(Equal("name"))
		})

		It("should fail when reserved twice", func() {
			// Given
			_, err := sut.ReservePodName("someID", "name")
			Expect(err).ToNot(HaveOccurred())

			// When
			_, err = sut.ReservePodName("anotherID", "name")

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("Shutdown", func() {
		It("should succeed", func() {
			// Given
			gomock.InOrder(
				storeMock.EXPECT().Shutdown(gomock.Any()).
					Return([]string{}, nil),
			)

			// When
			err := sut.Shutdown()

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail when storage shutdown fails", func() {
			// Given
			gomock.InOrder(
				storeMock.EXPECT().Shutdown(gomock.Any()).
					Return(nil, t.TestError),
			)

			// When
			err := sut.Shutdown()

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("AddContainer/AddSandbox", func() {
		It("should succeed", func() {
			// Given
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			sut.AddContainer(ctx, myContainer)

			// When
			hasSandbox := sut.HasSandbox(mySandbox.ID())
			hasContainer := sut.HasContainer(myContainer.ID())

			// Then
			Expect(hasSandbox).To(BeTrue())
			Expect(sut.GetSandboxContainer(mySandbox.ID())).To(BeNil())
			Expect(hasContainer).To(BeTrue())
		})

		It("should fail when sandbox not available", func() {
			// Given
			sut.AddContainer(ctx, myContainer)

			// When
			hasSandbox := sut.HasSandbox(mySandbox.ID())
			hasContainer := sut.HasContainer(myContainer.ID())

			// Then
			Expect(hasSandbox).To(BeFalse())
			Expect(hasContainer).To(BeFalse())
		})
	})

	t.Describe("RemoveContainer/RemoveSandbox", func() {
		It("should succeed", func() {
			// Given
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			sut.AddContainer(ctx, myContainer)
			sut.RemoveContainer(ctx, myContainer)
			Expect(sut.RemoveSandbox(ctx, mySandbox.ID())).To(Succeed())

			// When
			hasSandbox := sut.HasSandbox(mySandbox.ID())
			hasContainer := sut.HasContainer(myContainer.ID())

			// Then
			Expect(hasSandbox).To(BeFalse())
			Expect(sut.GetSandboxContainer(mySandbox.ID())).To(BeNil())
			Expect(hasContainer).To(BeFalse())
		})

		It("should fail to remove container when sandbox not available", func() {
			// Given
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			sut.AddContainer(ctx, myContainer)
			Expect(sut.RemoveSandbox(ctx, mySandbox.ID())).To(Succeed())
			sut.RemoveContainer(ctx, myContainer)

			// When
			hasSandbox := sut.HasSandbox(mySandbox.ID())
			hasContainer := sut.HasContainer(myContainer.ID())

			// Then
			Expect(hasSandbox).To(BeFalse())
			Expect(hasContainer).To(BeTrue())
		})

		It("should fail to remove sandbox when not available", func() {
			// Given
			Expect(sut.RemoveSandbox(ctx, mySandbox.ID())).To(Succeed())

			// When
			hasSandbox := sut.HasSandbox(mySandbox.ID())

			// Then
			Expect(hasSandbox).To(BeFalse())
		})
	})

	t.Describe("ListContainer/ListSandbox", func() {
		It("should succeed", func() {
			// Given
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			sut.AddContainer(ctx, myContainer)

			// When
			sandboxes := sut.ListSandboxes()
			containers, err := sut.ListContainers()

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sandboxes).To(HaveLen(1))
			Expect(containers).To(HaveLen(1))
		})

		It("should succeed filtered", func() {
			// Given
			Expect(sut.AddSandbox(ctx, mySandbox)).To(Succeed())
			sut.AddContainer(ctx, myContainer)

			// When
			sandboxes := sut.ListSandboxes()
			returnTrue := func(container *oci.Container) bool {
				return true
			}
			//nolint:gocritic // dupOption is expected here as both filters are intentionally the same in this test
			containers, err := sut.ListContainers(returnTrue, returnTrue)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sandboxes).To(HaveLen(1))
			Expect(containers).To(HaveLen(1))
		})
	})

	t.Describe("AddInfraContainer", func() {
		It("should succeed", func() {
			// Given
			sut.AddInfraContainer(ctx, myContainer)

			// When
			container := sut.GetInfraContainer(ctx, myContainer.ID())

			// Then
			Expect(container).NotTo(BeNil())
		})
	})

	t.Describe("RemoveInfraContainer", func() {
		It("should succeed", func() {
			// Given
			sut.AddInfraContainer(ctx, myContainer)
			sut.RemoveInfraContainer(ctx, myContainer)

			// When
			container := sut.GetInfraContainer(ctx, myContainer.ID())

			// Then
			Expect(container).To(BeNil())
		})
	})
})
