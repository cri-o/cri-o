package datastore_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/common/libimage"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/signature"
	"go.podman.io/image/v5/types"

	"github.com/cri-o/cri-o/internal/ociartifact/datastore"
	"github.com/cri-o/cri-o/internal/ociartifact/datastore/datastoretest"
)

var _ = t.Describe("DataStore PullManifestOnly", func() {
	const repo = "test/image"

	var (
		registry     *datastoretest.Registry
		rootDir      string
		acceptPolicy string
		rejectPolicy string
	)

	// newStore returns a store using systemPolicy as the policy of its system
	// context.
	newStore := func(systemPolicy string) *datastore.Store {
		tmpDir := t.MustTempDir("sysctx")
		registriesConf := filepath.Join(tmpDir, "registries.conf")
		Expect(os.WriteFile(registriesConf, nil, 0o644)).To(Succeed())

		sys := &types.SystemContext{
			SignaturePolicyPath:         systemPolicy,
			DockerInsecureSkipTLSVerify: types.OptionalBoolTrue,
			AuthFilePath:                filepath.Join(tmpDir, "auth.json"),
			RegistriesDirPath:           tmpDir,
			SystemRegistriesConfPath:    registriesConf,
			SystemRegistriesConfDirPath: tmpDir,
			DockerPerHostCertDirPath:    tmpDir,
			OSChoice:                    "linux",
			ArchitectureChoice:          "amd64",
		}

		store, err := datastore.New(rootDir, sys)
		Expect(err).NotTo(HaveOccurred())

		return store
	}

	// refFor returns a reference to repo in the fake registry with the given
	// tag or digest suffix.
	refFor := func(suffix string) types.ImageReference {
		ref, err := docker.ParseReference(
			"//" + strings.TrimPrefix(registry.Server.URL, "https://") + "/" + repo + suffix,
		)
		Expect(err).NotTo(HaveOccurred())

		return ref
	}

	// expectNothingStored checks that no entry got stored.
	expectNothingStored := func(store *datastore.Store) {
		GinkgoHelper()

		artifacts, err := store.List(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(artifacts).To(BeEmpty())
	}

	expectConfig := func(config *v1.Image) {
		GinkgoHelper()

		var want v1.Image
		Expect(json.Unmarshal(registry.Config, &want)).To(Succeed())
		Expect(config).NotTo(BeNil())
		Expect(*config).To(Equal(want))
	}

	BeforeEach(func() {
		registry = datastoretest.NewRegistry(repo)
		DeferCleanup(registry.Server.Close)

		rootDir = t.MustTempDir("datastore")
		policyDir := t.MustTempDir("policy")
		acceptPolicy = datastoretest.WritePolicy(
			filepath.Join(policyDir, "accept.json"), "insecureAcceptAnything",
		)
		rejectPolicy = datastoretest.WritePolicy(filepath.Join(policyDir, "reject.json"), "reject")
	})

	It("should store the manifest and return the config of an allowed image", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		dgst, config, err := store.PullManifestOnly(context.Background(), refFor(":latest"), nil)

		// Then
		Expect(err).NotTo(HaveOccurred())
		Expect(*dgst).To(Equal(digest.FromBytes(registry.Manifest)))
		expectConfig(config)
		Expect(registry.ConfigFetches.Load()).To(BeNumerically("==", 1))

		artifacts, err := store.List(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(artifacts).To(HaveLen(1))

		stored, err := store.PullConfig(
			context.Background(), refFor(":latest").DockerReference().String(),
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored).To(Equal(config))
	})

	It("should reject an image denied by the policy of the system context", func() {
		// Given
		store := newStore(rejectPolicy)

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":latest"), nil)

		// Then
		var policyErr signature.PolicyRequirementError
		Expect(errors.As(err, &policyErr)).To(BeTrue())
		Expect(registry.ConfigFetches.Load()).To(BeZero())
		expectNothingStored(store)
	})

	It("should use the signature policy and credentials of the copy options", func() {
		// Given
		store := newStore(acceptPolicy)
		authFile := filepath.Join(t.MustTempDir("auth"), "auth.json")
		Expect(os.WriteFile(authFile, []byte(`{"auths":{}}`), 0o600)).To(Succeed())

		// When
		_, _, err := store.PullManifestOnly(
			context.Background(),
			refFor(":latest"),
			&libimage.CopyOptions{
				SignaturePolicyPath: rejectPolicy,
				AuthFilePath:        authFile,
				Username:            "user",
				Password:            "password",
			},
		)

		// Then
		var policyErr signature.PolicyRequirementError
		Expect(errors.As(err, &policyErr)).To(BeTrue())
		expectNothingStored(store)
	})

	It("should fail without a signature policy", func() {
		// Given
		store := newStore(filepath.Join(t.MustTempDir("policy"), "missing.json"))

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":latest"), nil)

		// Then
		Expect(err).To(MatchError(ContainSubstring("get signature policy")))
		expectNothingStored(store)
	})

	It("should pull the platform instance of an image index", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		dgst, config, err := store.PullManifestOnly(context.Background(), refFor(":multi"), nil)

		// Then
		Expect(err).NotTo(HaveOccurred())
		Expect(*dgst).To(Equal(digest.FromBytes(registry.Manifest)))
		expectConfig(config)
	})

	It("should fail if the manifest does not match the requested digest", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		_, _, err := store.PullManifestOnly(
			context.Background(), refFor("@"+datastoretest.MismatchedDigest.String()), nil,
		)

		// Then
		Expect(err).To(MatchError(ContainSubstring(
			"Manifest does not match provided manifest digest " + datastoretest.MismatchedDigest.String(),
		)))
		Expect(registry.ConfigFetches.Load()).To(BeZero())
		expectNothingStored(store)
	})

	It("should not store anything if the config does not match its digest", func() {
		// Given
		store := newStore(acceptPolicy)

		registry.TamperConfig.Store(true)

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":latest"), nil)

		// Then
		Expect(err).To(MatchError(ContainSubstring("config validation failed")))
		expectNothingStored(store)
	})

	It("should fail for an index which does not parse", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":invalid-index"), nil)

		// Then
		Expect(err).To(MatchError(ContainSubstring("parse manifest list")))
		expectNothingStored(store)
	})

	It("should fail for an index without an instance for the platform", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":other-platform"), nil)

		// Then
		Expect(err).To(MatchError(ContainSubstring("choose manifest instance")))
		expectNothingStored(store)
	})

	It("should fail for a manifest which does not parse", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":invalid-manifest"), nil)

		// Then
		Expect(err).To(MatchError(ContainSubstring("parse manifest")))
		Expect(registry.ConfigFetches.Load()).To(BeZero())
		expectNothingStored(store)
	})

	It("should not store anything if the config does not parse", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":invalid-config"), nil)

		// Then
		Expect(err).To(MatchError(ContainSubstring("get OCI config")))
		expectNothingStored(store)
	})

	It("should fail if the registry does not serve the image", func() {
		// Given
		store := newStore(acceptPolicy)

		// When
		_, _, err := store.PullManifestOnly(context.Background(), refFor(":missing"), nil)

		// Then
		Expect(err).To(MatchError(ContainSubstring("open remote source")))
		expectNothingStored(store)
	})
})
