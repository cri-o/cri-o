package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/sys/mountinfo"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

const (
	containersDirectory = "containers"
	containerMetadata   = "meta.json"
	creatingContainer   = ".create-"
	deletingContainer   = ".delete-"
)

var ErrContainerUnknown = errors.New("native container not found")

// ErrContainerPublicationIncomplete means cleanup must retry an exact ID.
var ErrContainerPublicationIncomplete = errors.New(
	"native container publication could not be rolled back",
)

// ImageEvidenceChangedError carries the refreshed publication for verification
// by the caller before it retries creating a lease.
type ImageEvidenceChangedError struct {
	Image *Image
}

func (e *ImageEvidenceChangedError) Error() string {
	return fmt.Sprintf(
		"signature evidence for image %s changed after lookup",
		e.Image.Descriptor.Digest,
	)
}

// Container is the store's durable record. The selected manifest remains
// reachable through this record even after its tag moves to another image.
type Container struct {
	ID           string           `json:"id"`
	Names        []string         `json:"names"`
	Image        oci.Descriptor   `json:"image"`
	ImageID      digest.Digest    `json:"imageID"`
	ImageOrigin  string           `json:"imageOrigin,omitempty"`
	ImageSandbox string           `json:"imageSandbox,omitempty"`
	Metadata     json.RawMessage  `json:"metadata"`
	Volumes      []imageVolume    `json:"volumes,omitempty"`
	Artifacts    []artifactLease  `json:"artifacts,omitempty"`
	Mappings     *IDMappings      `json:"mappings,omitempty"`
	VMImages     []oci.Descriptor `json:"vmImages,omitempty"`
}

// OpenRuntime opens the stores and the volatile container directory for the daemon.
func OpenRuntime(root, runRoot, imageRoot string) (*Store, error) {
	return OpenRuntimeWithAdditional(root, runRoot, imageRoot, nil)
}

// OpenRuntimeWithAdditional opens the main stores and shared read-only image stores.
func OpenRuntimeWithAdditional(
	root, runRoot, imageRoot string,
	additional []string,
) (_ *Store, retErr error) {
	if !filepath.IsAbs(runRoot) || filepath.Clean(runRoot) == "/" {
		return nil, fmt.Errorf("invalid native runroot %q", runRoot)
	}

	s, err := Open(root, imageRoot, true)
	if err != nil {
		return nil, err
	}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, s.Close())
		}
	}()

	if err := os.MkdirAll(runRoot, 0o700); err != nil {
		return nil, err
	}

	if err := separateRoots(s.state.root.Name(), runRoot); err != nil {
		return nil, err
	}

	if s.image != nil {
		if err := separateRoots(s.image.root.Name(), runRoot); err != nil {
			return nil, err
		}
	}

	s.runLock, err = lockRoot(runRoot, true)
	if err != nil {
		return nil, fmt.Errorf("open native runroot: %w", err)
	}

	s.run = s.runLock.root

	if err := s.openAdditionalStores(additional); err != nil {
		return nil, err
	}

	if err := s.run.MkdirAll(containersDirectory, 0o700); err != nil {
		return nil, err
	}

	if err := s.state.root.MkdirAll(containersDirectory, 0o700); err != nil {
		return nil, err
	}

	if err := s.clearMappedStaging(); err != nil {
		return nil, err
	}

	if err := s.clearStaging(); err != nil {
		return nil, err
	}

	if err := s.repairImageIndex(); err != nil {
		return nil, err
	}

	if err := s.collectGarbage(); err != nil {
		return nil, err
	}

	return s, nil
}

// CreateContainerFromImage leases the exact image that the caller inspected.
// The image must still be published when the container is committed.
func (s *Store) CreateContainerFromImage(
	ctx context.Context,
	id string,
	image *Image,
	names []string,
	metadata json.RawMessage,
) (*Image, error) {
	return s.CreateContainerFromImageWithMappings(ctx, id, image, names, metadata, nil)
}

// CreateContainerFromImageWithMappings captures the image and the pod's ID maps
// so the overlay can be reconstructed after a daemon restart.
func (s *Store) CreateContainerFromImageWithMappings(
	ctx context.Context,
	id string,
	image *Image,
	names []string,
	metadata json.RawMessage,
	mappings *IDMappings,
) (*Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	published, err := s.publishedImage(image)
	if err != nil {
		return nil, err
	}

	return s.createContainer(id, published, names, metadata, mappings)
}

func (s *Store) publishedImage(image *Image) (*Image, error) {
	if image == nil || image.Manifest == nil {
		return nil, ErrImageUnknown
	}

	root, err := s.imageRoot(image.origin)
	if err != nil {
		return nil, err
	}

	primary, err := readIndex(s.root, indexPath)
	if err != nil {
		return nil, err
	}

	index := primary

	if image.MetadataOnly() {
		sandbox, err := s.container(image.sandboxID)
		if err != nil {
			return nil, err
		}

		index = &oci.Index{Manifests: sandbox.VMImages}
	} else if image.FromAdditionalStore() {
		if publicationMasked(primary, image.ID(), &image.Descriptor) {
			return nil, fmt.Errorf(
				"image %s is masked: %w",
				image.Descriptor.Digest,
				ErrImageUnknown,
			)
		}

		index, err = readIndex(root, indexPath)
		if err != nil {
			return nil, err
		}
	}

	for i := range index.Manifests {
		desc := &index.Manifests[i]
		if desc.Digest != image.Descriptor.Digest ||
			desc.Size != image.Descriptor.Size ||
			desc.MediaType != image.Descriptor.MediaType ||
			!samePublicationAnnotations(desc.Annotations, image.Descriptor.Annotations) {
			continue
		}

		published, err := s.loadImageIn(root, desc)
		if err != nil {
			return nil, err
		}

		if published.ID() != image.ID() {
			return nil, fmt.Errorf("configuration of image %s changed after lookup", desc.Digest)
		}

		published.sandboxID = image.sandboxID
		if !maps.Equal(desc.Annotations, image.Descriptor.Annotations) {
			return nil, &ImageEvidenceChangedError{Image: published}
		}

		return published, nil
	}

	return nil, fmt.Errorf(
		"image %s is no longer published: %w",
		image.Descriptor.Digest,
		ErrImageUnknown,
	)
}

func samePublicationAnnotations(a, b map[string]string) bool {
	for key, value := range a {
		if key != signatureSetDigest && key != signatureSetSize {
			if other, found := b[key]; !found || value != other {
				return false
			}
		}
	}

	for key := range b {
		if key != signatureSetDigest && key != signatureSetSize {
			if _, found := a[key]; !found {
				return false
			}
		}
	}

	return true
}

func (s *Store) createContainer(
	id string,
	image *Image,
	names []string,
	metadata json.RawMessage,
	mappings *IDMappings,
) (_ *Image, retErr error) {
	if s.run == nil {
		return nil, errors.New("native store has no runroot")
	}

	if err := validContainerID(id); err != nil {
		return nil, err
	}

	exists, err := s.state.root.Lstat(filepath.Join(containersDirectory, id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	if exists != nil {
		return nil, fmt.Errorf("native container %s already exists: %w", id, fs.ErrExist)
	}

	stagingPath, err := os.MkdirTemp(
		filepath.Join(s.state.root.Name(), containersDirectory),
		creatingContainer,
	)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(stagingPath)) }()

	staging, err := os.OpenRoot(stagingPath)
	if err != nil {
		return nil, err
	}
	defer staging.Close()

	for _, path := range []string{diffDirectory, workDirectory, mergedDirectory, lowerDirectory} {
		if err := staging.Mkdir(path, 0o755); err != nil {
			return nil, err
		}
	}

	if mappings != nil {
		if err := chownWritableDirs(staging, mappings); err != nil {
			return nil, err
		}
	}

	record := Container{
		ID:           id,
		Names:        names,
		Image:        image.Descriptor,
		ImageID:      image.ID(),
		ImageOrigin:  image.origin,
		ImageSandbox: image.sandboxID,
		Metadata:     metadata,
		Mappings:     mappings,
	}
	if err := writeJSON(staging, containerMetadata, &record); err != nil {
		return nil, err
	}

	dir, err := s.state.root.Open(containersDirectory)
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	runtimePath := filepath.Join(containersDirectory, id)
	if err := s.run.MkdirAll(runtimePath, 0o700); err != nil {
		return nil, err
	}

	stagingKey := filepath.Join(containersDirectory, filepath.Base(stagingPath))
	if err := s.state.root.Rename(stagingKey, runtimePath); err != nil {
		return nil, errors.Join(err, s.run.RemoveAll(runtimePath))
	}

	if err := dir.Sync(); err != nil {
		if rollbackErr := s.state.root.Rename(runtimePath, stagingKey); rollbackErr != nil {
			return nil, errors.Join(
				err,
				rollbackErr,
				fmt.Errorf("%s: %w", id, ErrContainerPublicationIncomplete),
			)
		}

		return nil, errors.Join(err, dir.Sync(), s.run.RemoveAll(runtimePath))
	}

	return image, nil
}

func (s *Store) clearContainerStaging() error {
	entries, err := fs.ReadDir(s.state.root.FS(), containersDirectory)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, creatingContainer) &&
			!strings.HasPrefix(name, deletingContainer) {
			continue
		}

		path := filepath.Join(containersDirectory, name)
		if err := s.removeContainerStaging(path); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) removeContainerStaging(path string) error {
	base, err := filepath.EvalSymlinks(s.state.root.Name())
	if err != nil {
		return err
	}

	dir := filepath.Join(base, path)

	mounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(dir))
	if err != nil {
		return err
	}

	// A crash can leave the probe overlay at its unpublished merged path.
	// RemoveAll must never traverse an attached filesystem.
	if len(mounts) != 0 {
		mount := mounts[0]
		if len(mounts) != 1 || mount.Mountpoint != filepath.Join(dir, mergedDirectory) ||
			!isCreatingContainerOverlay(filepath.Base(path), mount.FSType) {
			return fmt.Errorf(
				"unexpected mount at native container staging path %s",
				mount.Mountpoint,
			)
		}

		if err := unix.Unmount(mount.Mountpoint, 0); err != nil {
			return fmt.Errorf("unmount native container staging path %s: %w", mount.Mountpoint, err)
		}
	}

	return s.state.root.RemoveAll(path)
}

func isCreatingContainerOverlay(name, filesystem string) bool {
	return strings.HasPrefix(name, creatingContainer) && filesystem == "overlay"
}

// Containers returns the committed container records for startup restore.
func (s *Store) Containers() ([]*Container, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.containers()
}

func (s *Store) containers() ([]*Container, error) {
	entries, err := fs.ReadDir(s.state.root.FS(), containersDirectory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var records []*Container

	for _, entry := range entries {
		if !entry.IsDir() || validContainerID(entry.Name()) != nil {
			continue
		}

		record, err := s.container(entry.Name())
		if err != nil {
			return nil, err
		}

		records = append(records, record)
	}

	return records, nil
}

func (c *Container) visitLocalContent(visit func(*oci.Descriptor) error) error {
	if c.ImageOrigin == "" {
		if err := visit(&c.Image); err != nil {
			return err
		}
	}

	for i := range c.Volumes {
		volume := &c.Volumes[i]
		if volume.ImageOrigin == "" {
			if err := visit(&volume.Image); err != nil {
				return err
			}
		}
	}

	for i := range c.Artifacts {
		lease := &c.Artifacts[i]
		if lease.Origin == "" {
			if err := visit(&lease.Descriptor); err != nil {
				return err
			}
		}
	}

	for i := range c.VMImages {
		if err := visit(&c.VMImages[i]); err != nil {
			return err
		}
	}

	return nil
}

// Container returns the durable record for an exact ID.
func (s *Store) Container(id string) (*Container, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.container(id)
}

func (s *Store) container(id string) (*Container, error) {
	if err := validContainerID(id); err != nil {
		return nil, err
	}

	record := new(Container)
	if err := readJSON(
		s.state.root,
		filepath.Join(containersDirectory, id, containerMetadata),
		record,
	); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", id, ErrContainerUnknown)
		}

		return nil, err
	}

	if record.ID != id {
		return nil, fmt.Errorf("native container record %q has ID %q", id, record.ID)
	}

	return record, nil
}

// SetContainerMetadata changes runtime metadata without dropping the image lease.
func (s *Store) SetContainerMetadata(id string, data json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, err := s.container(id)
	if err != nil {
		return err
	}

	record.Metadata = data

	return s.writeContainerRecord(record)
}

// WorkDir returns the persistent directory for a validated container ID.
func (s *Store) WorkDir(id string) (string, error) {
	if _, err := s.Container(id); err != nil {
		return "", err
	}

	return filepath.Join(s.state.root.Name(), containersDirectory, id), nil
}

// RunDir recreates volatile state directories when restoring after a reboot.
func (s *Store) RunDir(id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.run == nil {
		return "", errors.New("native store has no runroot")
	}

	if _, err := s.container(id); err != nil {
		return "", err
	}

	path := filepath.Join(containersDirectory, id)
	if err := s.run.MkdirAll(path, 0o700); err != nil {
		return "", err
	}

	return filepath.Join(s.run.Name(), path), nil
}

func validContainerID(id string) error {
	if len(id) != digest.SHA256.Size()*2 ||
		validateDigest(digest.NewDigestFromEncoded(digest.SHA256, id)) != nil {
		return fmt.Errorf("invalid native container ID %q", id)
	}

	return nil
}
