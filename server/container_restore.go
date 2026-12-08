package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	metadata "github.com/checkpoint-restore/checkpointctl/lib"
	spec "github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/storage/pkg/archive"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/annotations"
	"github.com/cri-o/cri-o/internal/factory/container"
	"github.com/cri-o/cri-o/internal/lib"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/storage"
)

// checkIfCheckpointOCIImage returns checks if the input refers to a checkpoint image.
// It returns the StorageImageID of the image the input resolves to, nil otherwise.
func (s *Server) checkIfCheckpointOCIImage(
	ctx context.Context,
	input string,
) (*storage.StorageImageID, error) {
	if input == "" {
		return nil, nil
	}

	if _, err := os.Stat(input); err == nil {
		return nil, nil
	}

	status, err := s.storageImageStatus(ctx, &types.ImageSpec{Image: input})
	if err != nil {
		return nil, err
	}

	if status == nil || status.Annotations == nil {
		return nil, nil
	}

	ann, ok := status.Annotations[annotations.CheckpointAnnotationName]
	if !ok {
		return nil, nil
	}

	log.Debugf(ctx, "Found checkpoint of container %v in %v", ann, input)

	return &status.ID, nil
}

// taken from Podman.
func (s *Server) CRImportCheckpoint(
	ctx context.Context,
	createConfig *types.ContainerConfig,
	sb *sandbox.Sandbox, sandboxUID string,
) (ctrID string, retErr error) {
	// Ensure that the image to restore the checkpoint from has been provided.
	if createConfig.GetImage() == nil || createConfig.GetImage().GetImage() == "" {
		return "", errors.New(`attribute "image" missing from container definition`)
	}

	if createConfig.GetMetadata() == nil || createConfig.GetMetadata().GetName() == "" {
		return "", errors.New(`attribute "metadata" missing from container definition`)
	}

	inputImage := createConfig.GetImage().GetImage()
	createMounts := createConfig.GetMounts()
	createAnnotations := createConfig.GetAnnotations()
	createLabels := createConfig.GetLabels()

	restoreStorageImageID, err := s.checkIfCheckpointOCIImage(ctx, inputImage)
	if err != nil {
		return "", err
	}

	source, err := s.openCheckpointSource(ctx, sb, createConfig.GetImage(), restoreStorageImageID)
	if err != nil {
		return "", err
	}

	defer func() {
		if source.release != nil {
			if err := source.release(); err != nil {
				if retErr != nil {
					retErr = errors.Join(retErr, err)
				} else {
					log.Warnf(ctx, "Removing checkpoint input for %s: %v", inputImage, err)
				}
			}
		}
	}()

	mountPoint, restoreArchivePath := source.directory, source.archive

	// Load spec.dump from temporary directory
	dumpSpec := new(spec.Spec)
	if err := s.readCheckpointJSON(dumpSpec, mountPoint, metadata.SpecDumpFile); err != nil {
		return "", fmt.Errorf("failed to read %q: %w", metadata.SpecDumpFile, err)
	}

	// Load config.dump from temporary directory
	config := new(metadata.ContainerConfig)
	if err := s.readCheckpointJSON(config, mountPoint, metadata.ConfigDumpFile); err != nil {
		return "", fmt.Errorf("failed to read %q: %w", metadata.ConfigDumpFile, err)
	}

	stopMutex := sb.StopMutex()

	stopMutex.RLock()
	defer stopMutex.RUnlock()

	if sb.Stopped() {
		return "", fmt.Errorf("CreateContainer failed as the sandbox was stopped: %s", sb.ID())
	}

	ctr, err := container.New()
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}

	// Newer checkpoints archives have RootfsImageRef set
	// and using it for the restore is more correct.
	// For the Kubernetes use case the output of 'crictl ps'
	// contains for the original container under 'IMAGE' something
	// like 'registry/path/container@sha256:123444444...'.
	// The restored container was, however, only displaying something
	// like 'registry/path/container'.
	// This had two problems, first, the output from the restored
	// container was different, but the bigger problem was, that
	// CRI-O might pull the wrong image from the registry.
	// If the container in the registry was updated (new latest tag)
	// all of a sudden the wrong base image would be downloaded.
	rootFSImage := config.RootfsImageName

	if config.RootfsImageRef != "" {
		id, err := storage.ParseStorageImageIDFromOutOfProcessData(config.RootfsImageRef)
		if err != nil {
			return "", fmt.Errorf("invalid RootfsImageRef %q: %w", config.RootfsImageRef, err)
		}
		// This is not quite out-of-process consumption, but types.ContainerConfig is at least
		// a cross-process API, and this value is correct in that API.
		rootFSImage = id.IDStringForOutOfProcessConsumptionOnly()
	}

	if s.NativeRootfs() != nil && strings.Contains(config.RootfsImageName, "@") {
		rootFSImage = config.RootfsImageName
	}

	containerConfig := &types.ContainerConfig{
		Metadata: &types.ContainerMetadata{
			Name:    createConfig.GetMetadata().GetName(),
			Attempt: createConfig.GetMetadata().GetAttempt(),
		},
		Image: &types.ImageSpec{
			Image: rootFSImage,
		},
		Linux: &types.LinuxContainerConfig{
			Resources:       &types.LinuxContainerResources{},
			SecurityContext: &types.LinuxContainerSecurityContext{},
		},
		Annotations: createAnnotations,
		Labels:      createLabels,
	}

	if s.NativeRootfs() != nil {
		containerConfig.Image.UserSpecifiedImage = config.RootfsImageName
	}

	if createConfig.GetLinux() != nil {
		if createConfig.GetLinux().GetResources() != nil {
			containerConfig.Linux.Resources = createConfig.GetLinux().GetResources()
		}

		if createConfig.GetLinux().GetSecurityContext() != nil {
			containerConfig.Linux.SecurityContext = createConfig.GetLinux().GetSecurityContext()
		}
	}

	if dumpSpec.Linux != nil {
		if dumpSpec.Linux.MaskedPaths != nil {
			containerConfig.Linux.SecurityContext.MaskedPaths = dumpSpec.Linux.MaskedPaths
		}

		if dumpSpec.Linux.ReadonlyPaths != nil {
			containerConfig.Linux.SecurityContext.ReadonlyPaths = dumpSpec.Linux.ReadonlyPaths
		}
	}

	ignoreMounts := map[string]bool{
		"/proc":              true,
		"/dev":               true,
		"/dev/pts":           true,
		"/dev/mqueue":        true,
		"/sys":               true,
		"/sys/fs/cgroup":     true,
		"/dev/shm":           true,
		"/etc/resolv.conf":   true,
		"/etc/hostname":      true,
		"/etc/passwd":        true,
		"/etc/group":         true,
		"/run/secrets":       true,
		"/run/.containerenv": true,
	}

	// It is necessary to ensure that all bind mounts in the checkpoint archive are defined
	// in the create container requested coming in via the CRI. If this check would not
	// be here it would be possible to create a checkpoint archive that mounts some random
	// file/directory on the host with the user knowing as it will happen without specifying
	// it in the container definition.
	missingMount := []string{}

	for _, m := range dumpSpec.Mounts {
		// Following mounts are ignored as they might point to the
		// wrong location and if ignored the mounts will correctly
		// be setup to point to the new location.
		if ignoreMounts[m.Destination] {
			continue
		}

		mount := &types.Mount{
			ContainerPath: m.Destination,
		}

		bindMountFound := false

		for _, createMount := range createMounts {
			if createMount.GetContainerPath() != m.Destination {
				continue
			}

			bindMountFound = true
			mount.HostPath = createMount.GetHostPath()
			mount.Readonly = createMount.GetReadonly()
			mount.RecursiveReadOnly = createMount.GetRecursiveReadOnly()
			mount.Propagation = createMount.GetPropagation()

			break
		}

		if !bindMountFound {
			missingMount = append(missingMount, m.Destination)
			// If one mount is missing we can skip over any further code as we have
			// to abort the restore process anyway. Not using break to get all missing
			// mountpoints in one error message.
			continue
		}

		log.Debugf(ctx, "Adding mounts %#v", mount)
		containerConfig.Mounts = append(containerConfig.Mounts, mount)
	}

	if len(missingMount) > 0 {
		return "", fmt.Errorf(
			"restoring %q expects following bind mounts defined (%s)",
			inputImage,
			strings.Join(missingMount, ","),
		)
	}

	sandboxConfig := &types.PodSandboxConfig{
		Metadata: &types.PodSandboxMetadata{
			Name:      sb.Metadata().GetName(),
			Uid:       sb.Metadata().GetUid(),
			Namespace: sb.Metadata().GetNamespace(),
			Attempt:   sb.Metadata().GetAttempt(),
		},
		Linux: &types.LinuxPodSandboxConfig{},
	}

	if err := ctr.SetConfig(containerConfig, sandboxConfig); err != nil {
		return "", fmt.Errorf("setting container config: %w", err)
	}

	if err := ctr.SetNameAndID(""); err != nil {
		return "", fmt.Errorf("setting container name and ID: %w", err)
	}

	if _, err = s.ReserveContainerName(ctr.ID(), ctr.Name()); err != nil {
		return "", fmt.Errorf(
			"kubelet may be retrying requests that are timing out in CRI-O due to system load: %w",
			err,
		)
	}

	defer func() {
		if retErr != nil {
			log.Infof(ctx, "RestoreCtr: releasing container name %s", ctr.Name())
			s.ReleaseContainerName(ctx, ctr.Name())
		}
	}()

	ctr.SetRestore(true)

	newContainer, err := s.createSandboxContainer(ctx, ctr, sb)
	if err != nil {
		return "", err
	}

	defer func() {
		if retErr != nil {
			log.Infof(ctx, "RestoreCtr: deleting container %s from storage", ctr.ID())

			runtimeSvc, err2 := s.StorageRuntimeServer(sb)
			if err2 == nil {
				err2 = runtimeSvc.DeleteContainer(ctx, ctr.ID())
			}

			if err2 != nil {
				log.Warnf(ctx, "Failed to cleanup container directory: %v", err2)
			}
		}
	}()

	if s.NativeRootfs() != nil {
		input := filepath.Join(newContainer.Dir(), lib.NativeCheckpointInput)
		if restoreStorageImageID != nil {
			if err := lib.SnapshotNativeCheckpoint(mountPoint, input); err != nil {
				return "", err
			}

			if err := source.release(); err != nil {
				return "", err
			}

			source.release = nil
		} else {
			// Publish the private, already synced archive without copying it
			// again. A separately mounted container directory needs a copy.
			if err := os.Link(restoreArchivePath, input); errors.Is(err, syscall.EXDEV) {
				if err := lib.StageNativeCheckpoint(restoreArchivePath, input); err != nil {
					return "", err
				}
			} else if err != nil {
				return "", err
			}
		}

		restoreArchivePath, restoreStorageImageID = input, nil
	}

	newContainer.SetCreated()
	newContainer.SetRestore(true)
	newContainer.SetRestoreArchivePath(restoreArchivePath)
	newContainer.SetRestoreStorageImageID(restoreStorageImageID)
	newContainer.SetCheckpointedAt(config.CheckpointedAt)

	if s.NativeRootfs() != nil {
		newContainer.PrepareCheckpointRestore()

		if _, err := s.PersistNativeCheckpointState(ctx, newContainer); err != nil {
			return "", err
		}
	}

	s.addContainer(ctx, newContainer)

	defer func() {
		if retErr != nil {
			log.Infof(ctx, "RestoreCtr: removing container %s", newContainer.ID())
			s.removeContainer(ctx, newContainer)
		}
	}()

	if err := s.ContainerServer.CtrIDIndex().Add(ctr.ID()); err != nil {
		return "", err
	}

	defer func() {
		if retErr != nil {
			log.Infof(ctx, "RestoreCtr: deleting container ID %s from idIndex", ctr.ID())

			if err := s.ContainerServer.CtrIDIndex().Delete(ctr.ID()); err != nil {
				log.Warnf(ctx, "Couldn't delete ctr id %s from idIndex", ctr.ID())
			}
		}
	}()

	if isContextError(ctx.Err()) {
		log.Infof(
			ctx,
			"RestoreCtr: context was either canceled or the deadline was exceeded: %v",
			ctx.Err(),
		)

		return "", ctx.Err()
	}

	return ctr.ID(), nil
}

func (s *Server) readCheckpointJSON(value any, directory, name string) error {
	if s.NativeRootfs() != nil {
		return lib.ReadNativeCheckpointJSON(directory, name, value)
	}

	_, err := metadata.ReadJSONFile(value, directory, name)

	return err
}

type checkpointSource struct {
	directory string
	archive   string
	release   func() error
}

func (s *Server) openCheckpointSource(
	ctx context.Context,
	sb *sandbox.Sandbox,
	image *types.ImageSpec,
	id *storage.StorageImageID,
) (checkpointSource, error) {
	if id == nil {
		return s.openCheckpointArchive(image.GetImage())
	}

	systemCtx, err := s.contextForNamespace(sb.Namespace())
	if err != nil {
		return checkpointSource{}, fmt.Errorf("get context for namespace: %w", err)
	}

	if rootfs := s.NativeRootfs(); rootfs != nil {
		path, release, err := rootfs.MountCheckpointImage(
			ctx, &systemCtx, image.GetImage(), image.GetUserSpecifiedImage(), *id,
		)

		return checkpointSource{directory: path, release: release}, err
	}

	// Legacy checkpoint imports cannot verify a namespace-specific policy.
	if systemCtx.SignaturePolicyPath != "" {
		return checkpointSource{}, fmt.Errorf(
			"namespaced signature policy %s defined for pods in namespace %s; signature validation is not supported for container restore",
			systemCtx.SignaturePolicyPath,
			sb.Namespace(),
		)
	}

	imageServer, err := s.StorageImageServer(sb)
	if err != nil {
		return checkpointSource{}, err
	}

	rawID := id.IDStringForOutOfProcessConsumptionOnly()

	path, err := imageServer.GetStore().MountImage(rawID, nil, "")
	if err != nil {
		return checkpointSource{}, err
	}

	release := func() error {
		_, err := imageServer.GetStore().UnmountImage(rawID, true)

		return err
	}

	return checkpointSource{directory: path, release: release}, nil
}

func (s *Server) openCheckpointArchive(input string) (_ checkpointSource, retErr error) {
	rootfs := s.NativeRootfs()

	var directory string

	var err error

	if rootfs != nil {
		directory, err = rootfs.CreateCheckpointStaging()
	} else {
		directory, err = os.MkdirTemp("", "checkpoint")
	}

	if err != nil {
		return checkpointSource{}, err
	}

	release := func() error { return os.RemoveAll(directory) }

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, release())
		}
	}()

	if rootfs != nil {
		path := filepath.Join(directory, lib.NativeCheckpointInput)
		if err := lib.StageNativeCheckpoint(input, path); err != nil {
			return checkpointSource{}, err
		}

		if err := lib.ImportNativeCheckpointMetadata(path, directory); err != nil {
			return checkpointSource{}, err
		}

		return checkpointSource{directory: directory, archive: path, release: release}, nil
	}

	file, err := os.Open(input)
	if err != nil {
		return checkpointSource{}, fmt.Errorf(
			"failed to open checkpoint archive %s for import: %w",
			input,
			err,
		)
	}
	defer file.Close()

	options := &archive.TarOptions{
		// Read the configuration first. The legacy runtime extracts the payload at Start.
		ExcludePatterns: []string{
			"artifacts", "ctr.log", metadata.RootFsDiffTar, metadata.NetworkStatusFile,
			metadata.DeletedFilesFile, metadata.CheckpointDirectory,
		},
	}
	if err := archive.Untar(file, directory, options); err != nil {
		return checkpointSource{}, fmt.Errorf(
			"unpacking of checkpoint archive %s failed: %w",
			directory,
			err,
		)
	}

	return checkpointSource{directory: directory, archive: input, release: release}, nil
}
