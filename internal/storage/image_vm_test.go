package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/signature"
	"go.podman.io/image/v5/types"
	"go.uber.org/mock/gomock"
	crierrors "k8s.io/cri-api/pkg/errors"

	"github.com/cri-o/cri-o/internal/ociartifact/datastore/datastoretest"
	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/internal/storage/references"
	containerstoragemock "github.com/cri-o/cri-o/test/mocks/containerstorage"
	criostoragemock "github.com/cri-o/cri-o/test/mocks/criostorage"
)

var _ = t.Describe("RuntimePulledImageService", func() {
	const repo = "test/image"

	var (
		mockCtrl             *gomock.Controller
		storeMock            *containerstoragemock.MockStore
		storageTransportMock *criostoragemock.MockStorageTransport
		registry             *datastoretest.Registry
		rootDir              string
		acceptPolicy         string
		rejectPolicy         string
		imageName            references.RegistryImageReference
	)

	// nameFor returns a reference to repo in the fake registry with the given
	// tag or digest suffix.
	nameFor := func(suffix string) references.RegistryImageReference {
		name, err := references.ParseRegistryImageReferenceFromOutOfProcessData(
			strings.TrimPrefix(registry.Server.URL, "https://") + "/" + repo + suffix,
		)
		Expect(err).NotTo(HaveOccurred())

		return name
	}

	// newService returns a runtime pulled image service backed by rootDir,
	// using systemPolicy as the policy of the service's system context.
	newService := func(sandboxID, systemPolicy string) storage.ImageServer {
		cfg := newTestConfig(t.MustTempFile("registries"))
		tmpDir := t.MustTempDir("sysctx")
		cfg.SystemContext.SignaturePolicyPath = systemPolicy
		cfg.SystemContext.DockerInsecureSkipTLSVerify = types.OptionalBoolTrue
		cfg.SystemContext.AuthFilePath = filepath.Join(tmpDir, "auth.json")
		cfg.SystemContext.RegistriesDirPath = tmpDir
		cfg.SystemContext.SystemRegistriesConfDirPath = tmpDir
		cfg.SystemContext.DockerPerHostCertDirPath = tmpDir
		cfg.SystemContext.OSChoice = "linux"
		cfg.SystemContext.ArchitectureChoice = "amd64"

		mgr, err := storage.GetImageServiceManager(
			context.Background(), storeMock, storageTransportMock, cfg,
		)
		Expect(err).NotTo(HaveOccurred())

		storeMock.EXPECT().ContainerRunDirectory(sandboxID).Return(rootDir, nil)

		is, err := mgr.GetImageService(
			&fakeSandboxInfo{id: sandboxID, runtimeHandler: "kata-remote"},
		)
		Expect(err).NotTo(HaveOccurred())

		return is
	}

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		storeMock = containerstoragemock.NewMockStore(mockCtrl)
		storageTransportMock = criostoragemock.NewMockStorageTransport(mockCtrl)

		registry = datastoretest.NewRegistry(repo)
		DeferCleanup(registry.Server.Close)

		rootDir = t.MustTempDir("runtime-pull")
		policyDir := t.MustTempDir("policy")
		acceptPolicy = datastoretest.WritePolicy(
			filepath.Join(policyDir, "accept.json"),
			"insecureAcceptAnything",
		)
		rejectPolicy = datastoretest.WritePolicy(filepath.Join(policyDir, "reject.json"), "reject")

		imageName = nameFor(":latest")
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	expectRejected := func(
		sut storage.ImageServer,
		name references.RegistryImageReference,
		err error,
	) {
		Expect(err).To(HaveOccurred())

		var policyErr signature.PolicyRequirementError
		Expect(errors.As(err, &policyErr)).To(BeTrue())
		Expect(storage.WrapSignatureCRIErrorIfNeeded(err)).To(
			MatchError(crierrors.ErrSignatureValidationFailed),
		)

		// Nothing must be fetched, cached or persisted for a rejected image.
		Expect(registry.ConfigFetches.Load()).To(BeZero())

		_, err = sut.ImageStatusByName(nil, name)
		Expect(err).To(HaveOccurred())

		images, err := sut.ListImages(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(images).To(BeEmpty())

		restored, err := newService("restored", acceptPolicy).ListImages(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored).To(BeEmpty())
	}

	t.Describe("PullImage", func() {
		It("should pull an image allowed by the system policy", func() {
			// Given
			sut := newService("sb", acceptPolicy)

			// When
			ref, err := sut.PullImage(context.Background(), imageName, &storage.ImageCopyOptions{})

			// Then
			Expect(err).NotTo(HaveOccurred())
			Expect(ref.StringForOutOfProcessConsumptionOnly()).To(
				HaveSuffix("@" + digest.FromBytes(registry.Manifest).String()),
			)
			Expect(registry.ConfigFetches.Load()).To(BeNumerically("==", 1))

			status, err := sut.ImageStatusByName(nil, imageName)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Digest).To(Equal(digest.FromBytes(registry.Manifest)))

			var config v1.Image
			Expect(json.Unmarshal(registry.Config, &config)).To(Succeed())
			Expect(status.OCIConfig).NotTo(BeNil())
			Expect(*status.OCIConfig).To(Equal(config))
		})

		It("should restore a pulled image with its config after a restart", func() {
			// Given
			sut := newService("sb", acceptPolicy)
			ref, err := sut.PullImage(context.Background(), imageName, &storage.ImageCopyOptions{})
			Expect(err).NotTo(HaveOccurred())

			// When
			restored := newService("restored", acceptPolicy)

			// Then
			images, err := restored.ListImages(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(images).To(HaveLen(1))
			Expect(images[0].SomeNameOfThisImage).NotTo(BeNil())
			Expect(images[0].SomeNameOfThisImage.StringForOutOfProcessConsumptionOnly()).To(
				Equal(imageName.StringForOutOfProcessConsumptionOnly()),
			)
			Expect(images[0].Digest).To(Equal(digest.FromBytes(registry.Manifest)))
			Expect(ref.StringForOutOfProcessConsumptionOnly()).To(
				HaveSuffix("@" + images[0].Digest.String()),
			)

			var config v1.Image
			Expect(json.Unmarshal(registry.Config, &config)).To(Succeed())
			Expect(images[0].OCIConfig).NotTo(BeNil())
			Expect(*images[0].OCIConfig).To(Equal(config))
		})

		It("should reject an image denied by the system policy", func() {
			// Given
			sut := newService("sb", rejectPolicy)

			// When
			_, err := sut.PullImage(context.Background(), imageName, &storage.ImageCopyOptions{})

			// Then
			expectRejected(sut, imageName, err)
		})

		It("should reject an image denied by the namespace policy", func() {
			// Given
			sut := newService("sb", acceptPolicy)

			// When
			_, err := sut.PullImage(context.Background(), imageName, &storage.ImageCopyOptions{
				SourceCtx: &types.SystemContext{SignaturePolicyPath: rejectPolicy},
			})

			// Then
			expectRejected(sut, imageName, err)
		})

		It("should use the namespace policy instead of the system policy", func() {
			// Given
			sut := newService("sb", rejectPolicy)

			// When
			_, err := sut.PullImage(context.Background(), imageName, &storage.ImageCopyOptions{
				SourceCtx: &types.SystemContext{SignaturePolicyPath: acceptPolicy},
			})

			// Then
			Expect(err).NotTo(HaveOccurred())
		})

		It("should pull the platform instance of an image index", func() {
			// Given
			sut := newService("sb", acceptPolicy)
			name := nameFor(":multi")
			instanceDigest := digest.FromBytes(registry.Manifest)

			// When
			ref, err := sut.PullImage(context.Background(), name, &storage.ImageCopyOptions{})

			// Then
			Expect(err).NotTo(HaveOccurred())
			Expect(ref.StringForOutOfProcessConsumptionOnly()).To(
				HaveSuffix("@" + instanceDigest.String()),
			)

			status, err := sut.ImageStatusByName(nil, name)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Digest).To(Equal(instanceDigest))
			Expect(status.Digest).NotTo(Equal(digest.FromBytes(registry.Index)))
		})

		It("should reject an image index denied by the policy", func() {
			// Given
			sut := newService("sb", rejectPolicy)
			name := nameFor(":multi")

			// When
			_, err := sut.PullImage(context.Background(), name, &storage.ImageCopyOptions{})

			// Then
			expectRejected(sut, name, err)
		})

		It("should pull an image by digest", func() {
			// Given
			sut := newService("sb", acceptPolicy)
			manifestDigest := digest.FromBytes(registry.Manifest)

			// When
			ref, err := sut.PullImage(
				context.Background(),
				nameFor("@"+manifestDigest.String()),
				&storage.ImageCopyOptions{},
			)

			// Then
			Expect(err).NotTo(HaveOccurred())
			Expect(ref.StringForOutOfProcessConsumptionOnly()).To(
				HaveSuffix("@" + manifestDigest.String()),
			)
		})

		It("should fail if the manifest does not match the requested digest", func() {
			// Given
			sut := newService("sb", acceptPolicy)

			// When
			_, err := sut.PullImage(
				context.Background(),
				nameFor("@"+datastoretest.MismatchedDigest.String()),
				&storage.ImageCopyOptions{},
			)

			// Then
			Expect(err).To(MatchError(ContainSubstring(
				"Manifest does not match provided manifest digest " + datastoretest.MismatchedDigest.String(),
			)))
			Expect(registry.ConfigFetches.Load()).To(BeZero())

			images, err := sut.ListImages(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(images).To(BeEmpty())
		})

		It("should not store anything if the config does not match its digest", func() {
			// Given
			sut := newService("sb", acceptPolicy)

			registry.TamperConfig.Store(true)

			// When
			_, err := sut.PullImage(context.Background(), imageName, &storage.ImageCopyOptions{})

			// Then
			Expect(err).To(MatchError(ContainSubstring("config validation failed")))
			Expect(registry.ConfigFetches.Load()).To(BeNumerically("==", 1))

			images, err := sut.ListImages(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(images).To(BeEmpty())

			restored, err := newService("restored", acceptPolicy).ListImages(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(restored).To(BeEmpty())

			Expect(filepath.Join(
				rootDir, "artifacts", "blobs", "sha256", registry.ConfigDigest.Encoded(),
			)).NotTo(BeAnExistingFile())
		})
	})
})
