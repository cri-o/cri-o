package storage

import (
	"context"

	archive "github.com/moby/go-archive"
	digest "github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/types"
	cstorage "go.podman.io/storage"

	"github.com/cri-o/cri-o/internal/ociartifact"
)

// StoredContainer is the storage metadata needed to restore a pod or container
// after the daemon restarts.
type StoredContainer struct {
	ID      string
	Names   []string
	ImageID string
}

// FilesystemUsage reports usage on a storage backend's filesystem.
type FilesystemUsage struct {
	Path   string
	Bytes  uint64
	Inodes uint64
}

// NativeContainerSpec binds the storage ID and exact manifest returned by
// image status to the repository identity used for signature policy.
type NativeContainerSpec struct {
	PodName      string
	PodID        string
	ImageRef     string
	PolicyRef    string
	ImageID      StorageImageID
	Manifest     digest.Digest
	Name         string
	ID           string
	MetadataName string
	Attempt      uint32
	IDMappings   *cstorage.IDMappingOptions
	Privileged   bool
	MetadataOnly bool
}

// NativeServices holds the image and rootfs services that share a locked store.
type NativeServices struct {
	Images ImageServer
	Rootfs NativeRootfs
}

func (s *NativeServices) Close() error {
	if s == nil {
		return nil
	}

	return s.Rootfs.Close()
}

// NativeRootfs extends the runtime service with the state needed by restore,
// storage statistics, and daemon shutdown.
type NativeRootfs interface {
	RuntimeServer
	Records() ([]StoredContainer, error)
	CheckContainerStopped(id string) error
	CheckWorkloadStopped(id string, monitorPID int, monitorStartTime string) error
	UnmountSandboxShm(id string) error
	WritableLayerUsage(id string) (bytes, inodes uint64, err error)
	ImageFilesystemUsage() (imageFS, containerFS FilesystemUsage, err error)
	SupportsIDMappedRootfs() bool
	RootfsChanges(string) ([]archive.Change, error)
	CheckpointImageReference(string) (string, error)
	CreateCheckpointStaging() (string, error)
	ArtifactStore() *ociartifact.Store
	MountNativeArtifact(
		ctx context.Context,
		sys *types.SystemContext,
		containerID, ref, policyRef string,
	) (*ociartifact.Artifact, []ociartifact.MountPath, error)
	MountCheckpointImage(
		ctx context.Context,
		sys *types.SystemContext,
		ref, policyRef string,
		id StorageImageID,
	) (path string, release func() error, err error)
	CreateNativeContainer(
		context.Context,
		*types.SystemContext,
		*NativeContainerSpec,
	) (ContainerInfo, error)
	MountNativeImageVolume(
		ctx context.Context,
		sys *types.SystemContext,
		containerID, imageRef, policyRef string,
		imageID StorageImageID,
		manifest digest.Digest,
		mountLabel string,
	) (string, error)
	Close() error
}
