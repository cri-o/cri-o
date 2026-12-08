package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/moby/sys/user"
	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/types"
	cstorage "go.podman.io/storage"
	"go.podman.io/storage/pkg/idtools"

	"github.com/cri-o/cri-o/internal/storage/native"
)

type nativeRootfs struct {
	images   *nativeImages
	store    *native.Store
	idmapped bool
}

func (s *nativeRootfs) SupportsIDMappedRootfs() bool { return s.idmapped }

func (s *nativeRootfs) Close() error {
	s.images.registryClients.close()

	return s.store.Close()
}

func (s *nativeRootfs) Records() ([]StoredContainer, error) {
	stored, err := s.store.Containers()
	if err != nil {
		return nil, err
	}

	records := make([]StoredContainer, 0, len(stored))

	for _, record := range stored {
		records = append(records, StoredContainer{
			ID:      record.ID,
			Names:   record.Names,
			ImageID: record.ImageID.Encoded(),
		})
	}

	return records, nil
}

func (s *nativeRootfs) WritableLayerUsage(id string) (bytes, inodes uint64, err error) {
	return s.store.WritableLayerUsage(id)
}

func (s *nativeRootfs) ImageFilesystemUsage() (imageFS, containerFS FilesystemUsage, err error) {
	image, containers, err := s.store.FilesystemUsage()

	return FilesystemUsage(image), FilesystemUsage(containers), err
}

func (s *nativeRootfs) CreatePodSandbox(
	sys *types.SystemContext,
	podName, podID string,
	pause RegistryImageReference,
	imageAuthFile, containerName, metadataName, uid, namespace string,
	attempt uint32,
	idMappings *cstorage.IDMappingOptions,
	_ []string,
	privileged bool,
) (ContainerInfo, error) {
	mappings, err := s.nativeMappings(idMappings)
	if err != nil {
		return ContainerInfo{}, err
	}

	ref := pause.StringForOutOfProcessConsumptionOnly()

	ctx := s.images.ctx

	image, err := s.store.ImageStatus(ctx, ref)
	if errors.Is(err, native.ErrImageUnknown) {
		pullContext := types.SystemContext{}
		if sys != nil {
			pullContext = *sys
		}

		if imageAuthFile != "" {
			// Pause image credentials are scoped to the requested registry.
			// Mirror endpoints look up their own credentials independently.
			creds, err := nativeAuthFileCredentials(
				ctx,
				nativeAuthLocation{path: imageAuthFile},
				pause,
			)
			if err != nil {
				return ContainerInfo{}, err
			}

			pullContext.DockerBearerRegistryToken = creds.AccessToken
			if creds.Username != "" || creds.Password != "" || creds.RefreshToken != "" {
				pullContext.DockerAuthConfig = &types.DockerAuthConfig{
					Username:      creds.Username,
					Password:      creds.Password,
					IdentityToken: creds.RefreshToken,
				}
			}
		}

		pulled, pullErr := s.images.PullImage(
			ctx,
			pause,
			&ImageCopyOptions{SourceCtx: &pullContext},
		)
		if pullErr != nil {
			return ContainerInfo{}, pullErr
		}

		image, err = s.store.ImageStatus(ctx, pulled.StringForOutOfProcessConsumptionOnly())
	}

	if err != nil {
		return ContainerInfo{}, nativeImageError(err)
	}

	if err := s.images.verifyImage(ctx, sys, ref, image); err != nil {
		return ContainerInfo{}, err
	}

	return s.create(ctx, sys, ref, image, podID, &RuntimeContainerMetadata{
		PodName:       podName,
		PodID:         podID,
		ImageName:     ref,
		ContainerName: containerName,
		MetadataName:  metadataName,
		UID:           uid,
		Namespace:     namespace,
		Attempt:       attempt,
		Pod:           true,
		Privileged:    privileged,
	}, mappings)
}

func (s *nativeRootfs) CreateContainer(
	sys *types.SystemContext,
	podName, podID, userRequestedImage string,
	id StorageImageID,
	containerName, containerID, metadataName string,
	attempt uint32,
	idMappings *cstorage.IDMappingOptions,
	_ []string,
	privileged bool,
) (ContainerInfo, error) {
	return s.CreateNativeContainer(s.images.ctx, sys, &NativeContainerSpec{
		PodName: podName, PodID: podID, ImageRef: userRequestedImage, ImageID: id,
		Name: containerName, ID: containerID, MetadataName: metadataName,
		Attempt: attempt, IDMappings: idMappings, Privileged: privileged,
	})
}

func (s *nativeRootfs) CreateNativeContainer(
	ctx context.Context,
	sys *types.SystemContext,
	spec *NativeContainerSpec,
) (ContainerInfo, error) {
	mappings, err := s.nativeMappings(spec.IDMappings)
	if err != nil {
		return ContainerInfo{}, err
	}

	var sandboxID string

	if spec.MetadataOnly {
		sandboxID = spec.PodID
	}

	image, policyRef, err := s.images.imageForUse(
		ctx,
		sys,
		spec.ImageRef,
		spec.PolicyRef,
		spec.ImageID,
		spec.Manifest,
		sandboxID,
	)
	if err != nil {
		return ContainerInfo{}, err
	}

	return s.create(ctx, sys, policyRef, image, spec.ID, &RuntimeContainerMetadata{
		PodName:       spec.PodName,
		PodID:         spec.PodID,
		ImageName:     spec.ImageRef,
		ContainerName: spec.Name,
		MetadataName:  spec.MetadataName,
		Attempt:       spec.Attempt,
		Privileged:    spec.Privileged,
	}, mappings)
}

func (s *nativeRootfs) nativeMappings(opts *cstorage.IDMappingOptions) (*native.IDMappings, error) {
	if opts == nil {
		return nil, nil
	}

	if opts.AutoUserNs {
		return nil, errors.New("native storage does not allocate user namespaces")
	}

	if len(opts.UIDMap) == 0 && len(opts.GIDMap) == 0 {
		return nil, nil
	}

	if !s.idmapped {
		return nil, errors.New(
			"native storage requires ID-mapped overlay support for user namespaces",
		)
	}

	if len(opts.UIDMap) == 0 || len(opts.GIDMap) == 0 || opts.HostUIDMapping ||
		opts.HostGIDMapping {
		return nil, errors.New("native storage requires explicit UID and GID mappings")
	}

	return &native.IDMappings{UID: nativeIDMap(opts.UIDMap), GID: nativeIDMap(opts.GIDMap)}, nil
}

func nativeIDMap(mappings []idtools.IDMap) []user.IDMap {
	ids := make([]user.IDMap, 0, len(mappings))
	for _, mapping := range mappings {
		ids = append(
			ids,
			user.IDMap{
				ID:       int64(mapping.ContainerID),
				ParentID: int64(mapping.HostID),
				Count:    int64(mapping.Size),
			},
		)
	}

	return ids
}

func (s *nativeRootfs) create(
	ctx context.Context,
	sys *types.SystemContext,
	policyRef string,
	image *native.Image,
	id string,
	metadata *RuntimeContainerMetadata,
	mappings *native.IDMappings,
) (_ ContainerInfo, retErr error) {
	if metadata.PodName == "" || metadata.PodID == "" {
		return ContainerInfo{}, ErrInvalidPodName
	}

	if metadata.ContainerName == "" {
		return ContainerInfo{}, ErrInvalidContainerName
	}

	if metadata.MetadataName == "" {
		metadata.MetadataName = metadata.ContainerName
	}

	metadata.ImageID = image.ID().Encoded()
	metadata.CreatedAt = time.Now().Unix()

	data, err := json.Marshal(metadata)
	if err != nil {
		return ContainerInfo{}, err
	}

	names := []string{metadata.ContainerName}
	if metadata.Pod {
		names = append(names, metadata.PodName)
	}

	opened, err := s.store.CreateContainerFromImageWithMappings(
		ctx,
		id,
		image,
		names,
		data,
		mappings,
	)
	if update, ok := errors.AsType[*native.ImageEvidenceChangedError](err); ok {
		if err := s.images.verifyImage(ctx, sys, policyRef, update.Image); err != nil {
			return ContainerInfo{}, err
		}

		opened, err = s.store.CreateContainerFromImageWithMappings(
			ctx,
			id,
			update.Image,
			names,
			data,
			mappings,
		)
	}

	if errors.Is(err, native.ErrContainerPublicationIncomplete) {
		return ContainerInfo{}, errors.Join(err, s.DeleteContainer(ctx, id))
	}

	if errors.Is(err, fs.ErrExist) {
		return ContainerInfo{}, fmt.Errorf(
			"%s: %w",
			metadata.ContainerName,
			cstorage.ErrDuplicateName,
		)
	}

	if err != nil {
		return ContainerInfo{}, err
	}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, s.store.DeleteContainer(id))
		}
	}()

	dir, err := s.store.WorkDir(id)
	if err != nil {
		return ContainerInfo{}, err
	}

	runDir, err := s.store.RunDir(id)
	if err != nil {
		return ContainerInfo{}, err
	}

	return ContainerInfo{ID: id, Dir: dir, RunDir: runDir, Config: opened.Config}, nil
}

func (s *nativeRootfs) findContainer(idOrName string) (*native.Container, error) {
	if len(idOrName) == 64 && isLowerHex(idOrName) {
		record, err := s.store.Container(idOrName)
		if err == nil || !errors.Is(err, native.ErrContainerUnknown) {
			return record, err
		}
	}

	records, err := s.store.Containers()
	if err != nil {
		return nil, err
	}

	for _, record := range records {
		if slices.Contains(record.Names, idOrName) {
			return record, nil
		}
	}

	return nil, fmt.Errorf("%s: %w", idOrName, cstorage.ErrNotAContainer)
}

func isLowerHex(id string) bool {
	return !strings.ContainsFunc(id, func(char rune) bool {
		return !strings.ContainsRune("0123456789abcdef", char)
	})
}

func (s *nativeRootfs) GetContainerMetadata(idOrName string) (RuntimeContainerMetadata, error) {
	record, err := s.findContainer(idOrName)
	if err != nil {
		return RuntimeContainerMetadata{}, err
	}

	var metadata RuntimeContainerMetadata

	err = json.Unmarshal(record.Metadata, &metadata)

	return metadata, err
}

func (s *nativeRootfs) SetContainerMetadata(
	idOrName string,
	metadata *RuntimeContainerMetadata,
) error {
	record, err := s.findContainer(idOrName)
	if err != nil {
		return err
	}

	data, err := json.Marshal(metadata)
	if err != nil {
		return err
	}

	return s.store.SetContainerMetadata(record.ID, data)
}

func (s *nativeRootfs) StartContainer(idOrName string) (string, error) {
	record, err := s.findContainer(idOrName)
	if err != nil {
		return "", err
	}

	var metadata RuntimeContainerMetadata
	if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
		return "", err
	}

	return s.store.MountContainer(record.ID, metadata.MountLabel)
}

func (s *nativeRootfs) StopContainer(_ context.Context, idOrName string) error {
	record, err := s.findContainer(idOrName)
	if err != nil {
		return err
	}

	return s.store.UnmountContainer(record.ID)
}

func (s *nativeRootfs) DeleteContainer(_ context.Context, idOrName string) error {
	id := idOrName
	if len(id) != digest.SHA256.Size()*2 || !isLowerHex(id) {
		record, err := s.findContainer(idOrName)
		if err != nil {
			return err
		}

		id = record.ID
	}

	err := s.store.DeleteContainer(id)
	if errors.Is(err, native.ErrContainerUnknown) {
		return nil
	}

	return err
}

func (s *nativeRootfs) GetWorkDir(id string) (string, error) {
	return s.store.WorkDir(id)
}

func (s *nativeRootfs) GetRunDir(id string) (string, error) {
	return s.store.RunDir(id)
}

func (s *nativeRootfs) CheckContainerStopped(id string) error {
	return s.store.CheckContainerStopped(id)
}

func (s *nativeRootfs) CheckWorkloadStopped(
	id string,
	monitorPID int,
	monitorStartTime string,
) error {
	return s.store.CheckWorkloadStopped(id, monitorPID, monitorStartTime)
}

func (s *nativeRootfs) UnmountSandboxShm(id string) error {
	return s.store.UnmountSandboxShm(id)
}
