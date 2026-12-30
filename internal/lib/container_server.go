package lib

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	json "github.com/json-iterator/go"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	selinux "github.com/opencontainers/selinux/go-selinux"
	"github.com/sirupsen/logrus"
	"go.podman.io/common/pkg/hooks"
	cstorage "go.podman.io/storage"
	"go.podman.io/storage/pkg/ioutils"
	cmount "go.podman.io/storage/pkg/mount"
	"go.podman.io/storage/pkg/truncindex"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/annotations"
	"github.com/cri-o/cri-o/internal/config/node"
	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/lib/constants"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/lib/statsserver"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/memorystore"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/registrar"
	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/internal/storage/references"
	v2 "github.com/cri-o/cri-o/pkg/annotations/v2"
	libconfig "github.com/cri-o/cri-o/pkg/config"
)

const (
	probeInterval = 10 * time.Second
	probeJitter   = probeInterval / 10
)

// ContainerServer implements the ImageServer.
type ContainerServer struct {
	*statsserver.StatsServer

	runtime              *oci.Runtime
	store                cstorage.Store
	storageImgSvcMgr     *storage.ImageServiceManager
	storageRuntimeSvcMgr *storage.RuntimeServiceManager
	ctrNameIndex         *registrar.Registrar
	ctrIDIndex           *truncindex.TruncIndex
	podNameIndex         *registrar.Registrar
	podIDIndex           *truncindex.TruncIndex
	Hooks                *hooks.Manager

	stateLock sync.Locker
	state     *containerServerState
	config    *libconfig.Config

	// mountOperationsInProgress deduplicates concurrent MountImage calls for the
	// same image ID, avoiding lock contention in containers/storage when many
	// pods mount the same image volume simultaneously.
	mountOperationsInProgress map[string]*mountOperation
	mountOperationsLock       sync.Mutex

	// monitorCh is used to signal the monitor goroutine to exit.
	monitorCh chan struct{}
}

// mountOperation deduplicates concurrent MountImage calls for the same image.
type mountOperation struct {
	wg         sync.WaitGroup
	mountPoint string
	err        error
}

// Runtime returns the oci runtime for the ContainerServer.
func (c *ContainerServer) Runtime() *oci.Runtime {
	return c.runtime
}

// Store returns the Store for the ContainerServer.
func (c *ContainerServer) Store() cstorage.Store {
	return c.store
}

// MountImageByID deduplicates concurrent MountImage calls for the same image
// ID. Concurrent callers mounting the same image coalesce into a single
// MountImage call through the containers/storage lock chain, avoiding the
// serialization bottleneck when many pods mount the same image volume.
//
// This means the containers/storage mount ref count will be 1 instead of N for
// N concurrent callers. All existing UnmountImage call sites use force=true, so
// the lower ref count has no effect on cleanup.
func (c *ContainerServer) MountImageByID(ctx context.Context, imageID string) (string, error) {
	mountOp, inProgress := func() (*mountOperation, bool) {
		c.mountOperationsLock.Lock()
		defer c.mountOperationsLock.Unlock()

		op, exists := c.mountOperationsInProgress[imageID]
		if !exists {
			op = &mountOperation{}
			c.mountOperationsInProgress[imageID] = op
			op.wg.Add(1)
		}

		return op, exists
	}()

	if !inProgress {
		mountOp.err = errors.New("mountImage was aborted by a Go panic")

		defer func() {
			c.mountOperationsLock.Lock()
			delete(c.mountOperationsInProgress, imageID)
			mountOp.wg.Done()
			c.mountOperationsLock.Unlock()
		}()

		options := []string{"ro", "noexec", "nosuid", "nodev"}
		mountOp.mountPoint, mountOp.err = c.store.MountImage(imageID, options, "")

		if mountOp.err == nil {
			log.Infof(ctx, "Image mounted to: %s", mountOp.mountPoint)
		}
	} else {
		log.Debugf(ctx, "Waiting for in-progress mount of image %s", imageID)
		mountOp.wg.Wait()
	}

	return mountOp.mountPoint, mountOp.err
}

// StorageImageServer returns the ImageServer for the ContainerServer.
func (c *ContainerServer) StorageImageServer(sb *sandbox.Sandbox) (storage.ImageServer, error) {
	if sb == nil {
		return c.storageImgSvcMgr.GetImageService(nil)
	}

	return c.storageImgSvcMgr.GetImageService(sb)
}

// CtrIDIndex returns the TruncIndex for the ContainerServer.
func (c *ContainerServer) CtrIDIndex() *truncindex.TruncIndex {
	return c.ctrIDIndex
}

// PodIDIndex returns the index of pod IDs.
func (c *ContainerServer) PodIDIndex() *truncindex.TruncIndex {
	return c.podIDIndex
}

// Config gets the configuration for the ContainerServer.
func (c *ContainerServer) Config() *libconfig.Config {
	return c.config
}

// StorageRuntimeServer gets the runtime server for the ContainerServer.
func (c *ContainerServer) StorageRuntimeServer(
	sb storage.SandboxInfo,
) (storage.RuntimeServer, error) {
	if sb == nil {
		return c.storageRuntimeSvcMgr.GetRuntimeService(nil)
	}

	return c.storageRuntimeSvcMgr.GetRuntimeService(sb)
}

// StorageImageManager gets the ImageServiceManager for the ContainerServer.
func (c *ContainerServer) StorageImageManager() *storage.ImageServiceManager {
	return c.storageImgSvcMgr
}

// New creates a new ContainerServer with options provided.
func New(ctx context.Context, configIface libconfig.Iface) (*ContainerServer, error) {
	if configIface == nil {
		return nil, errors.New("provided config is nil")
	}

	store, err := configIface.GetStore()
	if err != nil {
		return nil, err
	}

	config := configIface.GetData()

	if config == nil {
		return nil, errors.New("cannot create container server: interface is nil")
	}

	if config.InternalRepair && ShutdownWasUnclean(config) {
		graphRoot := store.GraphRoot()
		log.Warnf(
			ctx,
			"Checking storage directory %s for errors because of unclean shutdown",
			graphRoot,
		)

		wipeStorage := false

		report, err := store.Check(checkQuick())
		if err == nil && CheckReportHasErrors(report) {
			log.Warnf(
				ctx,
				"Attempting to repair storage directory %s because of unclean shutdown",
				graphRoot,
			)

			if errs := store.Repair(report, cstorage.RepairEverything()); len(errs) > 0 {
				wipeStorage = true
			}
		} else if err != nil {
			// Storage check has failed with irrecoverable errors.
			wipeStorage = true
		}

		if wipeStorage {
			if config.NeverWipeImages {
				log.Warnf(
					ctx,
					"Unable to repair storage directory %s after unclean shutdown, keeping images because never_wipe_images is set",
					graphRoot,
				)
			} else {
				log.Warnf(ctx, "Wiping storage directory %s because of unclean shutdown", graphRoot)
			}

			// This will fail if there are any containers currently running.
			if err := RemoveStorageDirectory(config, store, false); err != nil {
				return nil, err
			}
		}
	}

	if config.NeverWipeImages {
		log.Warnf(
			ctx,
			"Option never_wipe_images is set: images are kept even if the storage cannot be repaired, which may require manual intervention",
		)
	}

	storageImageServiceMgr, err := storage.GetImageServiceManager(ctx, store, nil, config)
	if err != nil {
		return nil, err
	}

	storageRuntimeServiceMgr, err := storage.GetRuntimeServiceManager(
		ctx,
		storageImageServiceMgr,
		nil,
		config,
	)
	if err != nil {
		return nil, err
	}

	runtime, err := oci.New(config)
	if err != nil {
		return nil, err
	}

	newHooks, err := hooks.New(ctx, config.HooksDir, []string{})
	if err != nil {
		return nil, err
	}

	c := &ContainerServer{
		runtime:              runtime,
		store:                store,
		storageImgSvcMgr:     storageImageServiceMgr,
		storageRuntimeSvcMgr: storageRuntimeServiceMgr,
		ctrNameIndex:         registrar.NewRegistrar(),
		ctrIDIndex:           truncindex.NewTruncIndex([]string{}),
		podNameIndex:         registrar.NewRegistrar(),
		podIDIndex:           truncindex.NewTruncIndex([]string{}),
		Hooks:                newHooks,
		stateLock:            &sync.Mutex{},
		state: &containerServerState{
			containers:      memorystore.New[*oci.Container](),
			infraContainers: memorystore.New[*oci.Container](),
			sandboxes:       memorystore.New[*sandbox.Sandbox](),
			processLevels:   make(map[string]int),
		},
		config:                    config,
		mountOperationsInProgress: make(map[string]*mountOperation),
		monitorCh:                 make(chan struct{}),
	}
	c.StatsServer = statsserver.New(ctx, c)

	go c.probeMonitorProcesses(ctx)

	return c, nil
}

// LoadSandbox loads a sandbox from the disk into the sandbox store.
func (c *ContainerServer) LoadSandbox(
	ctx context.Context,
	id string,
) (sb *sandbox.Sandbox, retErr error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	config, err := c.store.FromContainerDirectory(id, "config.json")
	if err != nil {
		return nil, err
	}

	var m rspec.Spec
	if err := json.Unmarshal(config, &m); err != nil {
		return nil, fmt.Errorf("error unmarshalling sandbox spec: %w", err)
	}

	labels := make(map[string]string)
	if err := json.Unmarshal([]byte(m.Annotations[annotations.Labels]), &labels); err != nil {
		return nil, fmt.Errorf("error unmarshalling %s annotation: %w", annotations.Labels, err)
	}

	sbox := sandbox.NewBuilder()

	name := m.Annotations[annotations.Name]
	if name == "" {
		return nil, errors.New("sandbox name annotation cannot be empty")
	}

	name, err = c.ReservePodName(id, name)
	if err != nil {
		return nil, err
	}

	sbox.SetName(name)
	sbox.SetID(id)

	defer func() {
		if retErr != nil {
			c.ReleasePodName(name)
		}
	}()

	var metadata types.PodSandboxMetadata
	if err := json.Unmarshal([]byte(m.Annotations[annotations.Metadata]), &metadata); err != nil {
		return nil, fmt.Errorf("error unmarshalling %s annotation: %w", annotations.Metadata, err)
	}

	// Validate critical metadata fields to prevent restoring corrupt/malicious configs
	if metadata.GetName() == "" {
		return nil, errors.New("sandbox metadata name cannot be empty")
	}

	if metadata.GetNamespace() == "" {
		return nil, errors.New("sandbox metadata namespace cannot be empty")
	}

	if metadata.GetUid() == "" {
		return nil, errors.New("sandbox metadata uid cannot be empty")
	}

	processLabel := m.Process.SelinuxLabel
	mountLabel := m.Linux.MountLabel

	sbox.SetProcessLabel(processLabel)
	sbox.SetMountLabel(mountLabel)

	spp := m.Annotations[annotations.SeccompProfilePath]

	kubeAnnotations := make(map[string]string)
	if err := json.Unmarshal(
		[]byte(m.Annotations[annotations.Annotations]),
		&kubeAnnotations,
	); err != nil {
		return nil, fmt.Errorf(
			"error unmarshalling %s annotation: %w",
			annotations.Annotations,
			err,
		)
	}

	portMappings := []*hostport.PortMapping{}
	if err := json.Unmarshal(
		[]byte(m.Annotations[annotations.PortMappings]),
		&portMappings,
	); err != nil {
		return nil, fmt.Errorf(
			"error unmarshalling %s annotation: %w",
			annotations.PortMappings,
			err,
		)
	}

	privileged := isTrue(m.Annotations[annotations.PrivilegedRuntime])
	hostNetwork := isTrue(m.Annotations[annotations.HostNetwork])
	podNetwork := types.PodNetwork_POD_NETWORK_DEFAULT

	if value, ok := m.Annotations[annotations.PodNetwork]; ok {
		parsed, valid := types.PodNetwork_value[value]
		if !valid {
			return nil, fmt.Errorf("unknown pod network %q", value)
		}

		podNetwork = types.PodNetwork(parsed)
	}

	nsOpts := types.NamespaceOption{}
	if err := json.Unmarshal(
		[]byte(m.Annotations[annotations.NamespaceOptions]),
		&nsOpts,
	); err != nil {
		return nil, fmt.Errorf(
			"error unmarshalling %s annotation: %w",
			annotations.NamespaceOptions,
			err,
		)
	}

	created, err := time.Parse(time.RFC3339Nano, m.Annotations[annotations.Created])
	if err != nil {
		return nil, fmt.Errorf("parsing created timestamp annotation: %w", err)
	}

	sbox.SetCreatedAt(created)

	if err := sbox.SetCRISandbox(id, labels, kubeAnnotations, &metadata); err != nil {
		return nil, err
	}

	podLinuxOverhead := types.LinuxContainerResources{}
	if v, found := v2.GetAnnotationValue(m.Annotations, v2.PodLinuxOverhead); found {
		if err := json.Unmarshal([]byte(v), &podLinuxOverhead); err != nil {
			return nil, fmt.Errorf(
				"error unmarshalling %s annotation: %w",
				v2.PodLinuxOverhead,
				err,
			)
		}
	}

	podLinuxResources := types.LinuxContainerResources{}
	if v, found := v2.GetAnnotationValue(m.Annotations, v2.PodLinuxResources); found {
		if err := json.Unmarshal([]byte(v), &podLinuxResources); err != nil {
			return nil, fmt.Errorf(
				"error unmarshalling %s annotation: %w",
				v2.PodLinuxResources,
				err,
			)
		}
	}

	sbox.SetLogDir(filepath.Dir(m.Annotations[annotations.LogPath]))
	sbox.SetContainers(memorystore.New[*oci.Container]())
	sbox.SetShmPath(m.Annotations[annotations.ShmPath])
	sbox.SetCgroupParent(m.Annotations[annotations.CgroupParent])
	sbox.SetPrivileged(privileged)
	sbox.SetRuntimeHandler(m.Annotations[annotations.RuntimeHandler])
	sbox.SetResolvPath(m.Annotations[annotations.ResolvPath])
	sbox.SetHostname(m.Annotations[annotations.HostName])
	sbox.SetPortMappings(portMappings)
	sbox.SetHostNetwork(hostNetwork)
	sbox.SetPodNetwork(podNetwork)

	usernsMode, _ := v2.GetAnnotationValue(m.Annotations, v2.UsernsMode)
	sbox.SetUsernsMode(usernsMode)
	sbox.SetPodLinuxOverhead(&podLinuxOverhead)
	sbox.SetPodLinuxResources(&podLinuxResources)
	sbox.SetHostnamePath(m.Annotations[annotations.HostnamePath])
	sbox.SetNamespaceOptions(&nsOpts)
	sbox.SetSeccompProfilePath(spp)
	sbox.SetCreatedAt(created)

	namespace := m.Annotations[annotations.Namespace]
	if namespace == "" {
		return nil, errors.New("sandbox namespace cannot be empty")
	}

	sbox.SetNamespace(namespace)
	sbox.SetKubeName(m.Annotations[annotations.KubeName])

	sb, err = sbox.GetSandbox()
	if err != nil {
		return nil, err
	}

	defer func() {
		if retErr != nil {
			if err := sb.RemoveManagedNamespaces(); err != nil {
				log.Warnf(ctx, "Failed to remove namespaces: %v", err)
			}
		}
	}()

	if err := c.AddSandbox(ctx, sb); err != nil {
		return sb, err
	}

	defer func() {
		if retErr != nil {
			if err := c.RemoveSandbox(ctx, sb.ID()); err != nil {
				log.Warnf(ctx, "Could not remove sandbox ID %s: %v", sb.ID(), err)
			}
		}
	}()

	sandboxPath, err := c.store.ContainerRunDirectory(id)
	if err != nil {
		return sb, err
	}

	sandboxDir, err := c.store.ContainerDirectory(id)
	if err != nil {
		return sb, err
	}

	cID := m.Annotations[annotations.ContainerID]

	cname, err := c.ReserveContainerName(cID, m.Annotations[annotations.ContainerName])
	if err != nil {
		return sb, err
	}

	defer func() {
		if retErr != nil {
			c.ReleaseContainerName(ctx, cname)
		}
	}()

	var scontainer *oci.Container

	// We should not take whether the server currently has DropInfraCtr specified, but rather
	// whether the server used to.
	wasSpoofed := false
	if spoofed, ok := v2.GetAnnotationValue(m.Annotations, v2.Spoofed); ok && spoofed == "true" {
		wasSpoofed = true
	}

	if !wasSpoofed {
		stopSignal, _ := v2.GetAnnotationValue(m.Annotations, v2.StopSignal)

		scontainer, err = oci.NewContainer(
			m.Annotations[annotations.ContainerID],
			cname,
			sandboxPath,
			m.Annotations[annotations.LogPath],
			labels,
			m.Annotations,
			kubeAnnotations,
			m.Annotations[annotations.UserRequestedImage],
			nil,
			nil,
			"",
			nil,
			id,
			false,
			false,
			false,
			sb.RuntimeHandler(),
			sandboxDir,
			created,
			stopSignal,
		)
		if err != nil {
			return sb, err
		}
	} else {
		// Pods without the recorded runtime handler got created with the
		// default one.
		scontainer = oci.NewSpoofedContainer(
			cID,
			cname,
			labels,
			kubeAnnotations,
			id,
			m.Annotations[annotations.InfraRuntimeHandler],
			created,
			sandboxPath,
		)
	}

	scontainer.SetSpec(&m)
	scontainer.SetMountPoint(m.Annotations[annotations.MountPoint])

	// Restore ID mappings from the OCI spec if user namespace is in use
	if m.Linux != nil && len(m.Linux.UIDMappings) > 0 && len(m.Linux.GIDMappings) > 0 {
		if mappings := ConvertOCIToStorageIDMappings(
			m.Linux.UIDMappings,
			m.Linux.GIDMappings,
		); mappings != nil {
			scontainer.SetIDMappings(mappings)
			log.Debugf(ctx, "Restored ID mappings for sandbox %s from OCI spec", id)
		}
	}

	if err := restoreVolumes(&m, scontainer); err != nil {
		return sb, fmt.Errorf("restore volumes: %w", err)
	}

	if err := sb.SetInfraContainer(scontainer); err != nil {
		return sb, err
	}

	// We should restore the infraContainer to the container state store
	c.AddInfraContainer(ctx, scontainer)

	sb.RestoreStopped()
	// We add an NS only if we can load a permanent one.
	// Otherwise, the sandbox will live in the host namespace.
	namespacesToJoin := []struct {
		rspecNS  rspec.LinuxNamespaceType
		joinFunc func(string) error
	}{
		{rspecNS: rspec.NetworkNamespace, joinFunc: sb.NetNsJoin},
		{rspecNS: rspec.IPCNamespace, joinFunc: sb.IpcNsJoin},
		{rspecNS: rspec.UTSNamespace, joinFunc: sb.UtsNsJoin},
		{rspecNS: rspec.UserNamespace, joinFunc: sb.UserNsJoin},
	}
	for _, namespaceToJoin := range namespacesToJoin {
		path, err := configNsPath(&m, namespaceToJoin.rspecNS)
		if err == nil {
			if nsErr := namespaceToJoin.joinFunc(path); nsErr != nil {
				return sb, nsErr
			}
		}
	}

	if err := scontainer.FromDisk(); err != nil {
		return sb, fmt.Errorf("error reading sandbox state from disk %q: %w", scontainer.ID(), err)
	}

	// We write back the state because it is possible that crio did not have a chance to
	// read the exit file and persist exit code into the state on reboot.
	if err := c.ContainerStateToDiskWithUpdate(ctx, scontainer); err != nil {
		return sb, fmt.Errorf(
			"failed to write container %q state to disk: %w",
			scontainer.ID(),
			err,
		)
	}

	sb.SetCreated()

	if scontainer.State().Status == oci.ContainerStateStopped {
		sb.SetStopped(ctx, true)
	}

	if err := selinux.ReserveLabelV2(processLabel); err != nil {
		if !errors.Is(err, selinux.ErrMCSAlreadyExists) {
			return sb, fmt.Errorf(
				"unable to reserve selinux process label %q: %w",
				processLabel,
				err,
			)
		}

		log.Warnf(ctx, "SELinux label %q already reserved, ignoring: %v", processLabel, err)
	}

	if err := c.ctrIDIndex.Add(scontainer.ID()); err != nil {
		return sb, err
	}

	defer func() {
		if retErr != nil {
			if err1 := c.ctrIDIndex.Delete(scontainer.ID()); err1 != nil {
				log.Warnf(ctx, "Could not delete container ID %s: %v", scontainer.ID(), err1)
			}
		}
	}()

	if err := c.podIDIndex.Add(id); err != nil {
		return sb, err
	}

	return sb, nil
}

var ErrIsNonCrioContainer = errors.New("non CRI-O container")

// LoadContainer loads a container from the disk into the container store.
func (c *ContainerServer) LoadContainer(ctx context.Context, id string) (retErr error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	config, err := c.store.FromContainerDirectory(id, "config.json")
	if err != nil {
		return err
	}

	var m rspec.Spec
	if err := json.Unmarshal(config, &m); err != nil {
		return err
	}

	// Do not interact with containers of others
	if manager, ok := m.Annotations[annotations.ContainerManager]; ok &&
		manager != constants.ContainerManagerCRIO {
		return ErrIsNonCrioContainer
	}

	labels := make(map[string]string)
	if err := json.Unmarshal([]byte(m.Annotations[annotations.Labels]), &labels); err != nil {
		return err
	}

	name := m.Annotations[annotations.Name]

	name, err = c.ReserveContainerName(id, name)
	if err != nil {
		return err
	}

	defer func() {
		if retErr != nil {
			c.ReleaseContainerName(ctx, name)
		}
	}()

	var metadata types.ContainerMetadata
	if err := json.Unmarshal([]byte(m.Annotations[annotations.Metadata]), &metadata); err != nil {
		return err
	}

	sb := c.GetSandbox(m.Annotations[annotations.SandboxID])
	if sb == nil {
		return fmt.Errorf(
			"could not get sandbox with id %s, skipping",
			m.Annotations[annotations.SandboxID],
		)
	}

	tty := isTrue(m.Annotations[annotations.TTY])
	stdin := isTrue(m.Annotations[annotations.Stdin])
	stdinOnce := isTrue(m.Annotations[annotations.StdinOnce])

	containerPath, err := c.store.ContainerRunDirectory(id)
	if err != nil {
		return err
	}

	containerDir, err := c.store.ContainerDirectory(id)
	if err != nil {
		return err
	}

	userRequestedImage, ok := m.Annotations[annotations.UserRequestedImage]
	if !ok {
		userRequestedImage = ""
	}

	var someNameOfTheImage *references.RegistryImageReference

	if s, ok := m.Annotations[annotations.SomeNameOfTheImage]; ok && s != "" {
		name, err := references.ParseRegistryImageReferenceFromOutOfProcessData(s)
		if err != nil {
			return fmt.Errorf(
				"invalid %s annotation %q: %w",
				annotations.SomeNameOfTheImage,
				s,
				err,
			)
		}

		someNameOfTheImage = &name
	}

	var imageID *storage.StorageImageID

	if s, ok := m.Annotations[annotations.ImageRef]; ok {
		id, err := storage.ParseStorageImageIDFromOutOfProcessData(s)
		if err != nil {
			return fmt.Errorf("invalid %s annotation %q: %w", annotations.ImageRef, s, err)
		}

		imageID = &id
	}

	platformRuntimePath, ok := v2.GetAnnotationValue(m.Annotations, v2.PlatformRuntimePath)
	if !ok {
		platformRuntimePath = ""
	}

	stopSignal, ok := v2.GetAnnotationValue(m.Annotations, v2.StopSignal)
	if !ok {
		stopSignal = ""
	}

	kubeAnnotations := make(map[string]string)
	if err := json.Unmarshal(
		[]byte(m.Annotations[annotations.Annotations]),
		&kubeAnnotations,
	); err != nil {
		return err
	}

	created, err := time.Parse(time.RFC3339Nano, m.Annotations[annotations.Created])
	if err != nil {
		return err
	}

	someRepoDigest := ""
	if repoDigests := m.Annotations[annotations.ImageRepoDigests]; repoDigests != "" {
		someRepoDigest = strings.SplitN(repoDigests, ",", 2)[0]
	}

	ctr, err := oci.NewContainer(
		id,
		name,
		containerPath,
		m.Annotations[annotations.LogPath],
		labels,
		m.Annotations,
		kubeAnnotations,
		userRequestedImage,
		someNameOfTheImage,
		imageID,
		someRepoDigest,
		&metadata,
		sb.ID(),
		tty,
		stdin,
		stdinOnce,
		sb.RuntimeHandler(),
		containerDir,
		created,
		stopSignal,
	)
	if err != nil {
		return err
	}

	if err := restoreVolumes(&m, ctr); err != nil {
		return fmt.Errorf("restore volumes: %w", err)
	}

	ctr.SetSpec(&m)
	ctr.SetMountPoint(m.Annotations[annotations.MountPoint])
	spp := m.Annotations[annotations.SeccompProfilePath]
	ctr.SetSeccompProfilePath(spp)

	if err := ctr.FromDisk(); err != nil {
		return fmt.Errorf("error reading container state from disk %q: %w", ctr.ID(), err)
	}

	// We write back the state because it is possible that crio did not have a chance to
	// read the exit file and persist exit code into the state on reboot.
	if err := c.ContainerStateToDiskWithUpdate(ctx, ctr); err != nil {
		return fmt.Errorf("failed to write container state to disk %q: %w", ctr.ID(), err)
	}

	ctr.SetCreated()

	ctr.SetRuntimePathForPlatform(platformRuntimePath)

	c.AddContainer(ctx, ctr)

	return c.ctrIDIndex.Add(id)
}

func restoreVolumes(m *rspec.Spec, ctr *oci.Container) error {
	if m.Annotations[annotations.Volumes] != "" {
		containerVolumes := []oci.ContainerVolume{}
		if err := json.Unmarshal(
			[]byte(m.Annotations[annotations.Volumes]),
			&containerVolumes,
		); err != nil {
			return fmt.Errorf("failed to unmarshal container volumes: %w", err)
		}

		for _, cv := range containerVolumes {
			ctr.AddVolume(cv)
		}
	}

	return nil
}

func isTrue(annotaton string) bool {
	return annotaton == "true"
}

// ContainerStateToDiskWithUpdate refreshes the container status from the
// runtime (best-effort) and then writes the container's state to disk.
func (c *ContainerServer) ContainerStateToDiskWithUpdate(
	ctx context.Context,
	ctr *oci.Container,
) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	if err := c.Runtime().UpdateContainerStatus(ctx, ctr); err != nil {
		log.Warnf(ctx, "Error updating the container status %q: %v", ctr.ID(), err)
	}

	return c.ContainerStateToDisk(ctx, ctr)
}

// ContainerStateToDisk writes the container's state information to a JSON file
// on disk.
func (c *ContainerServer) ContainerStateToDisk(ctx context.Context, ctr *oci.Container) error {
	jsonSource, err := ioutils.NewAtomicFileWriter(ctr.StatePath(), 0o644)
	if err != nil {
		return err
	}

	defer jsonSource.Close()

	enc := json.NewEncoder(jsonSource)

	return enc.Encode(ctr.State())
}

// ReserveContainerName holds a name for a container that is being created.
func (c *ContainerServer) ReserveContainerName(id, name string) (string, error) {
	if err := c.ctrNameIndex.Reserve(name, id); err != nil {
		err = fmt.Errorf("error reserving ctr name %s for id %s: %w", name, id, err)
		logrus.Warn(err)

		return "", err
	}

	return name, nil
}

// ContainerIDForName gets the container ID given the container name from the ID Index.
func (c *ContainerServer) ContainerIDForName(name string) (string, error) {
	return c.ctrNameIndex.Get(name)
}

// ReleaseContainerName releases a container name from the index so that it can
// be used by other containers.
func (c *ContainerServer) ReleaseContainerName(ctx context.Context, name string) {
	_, span := log.StartSpan(ctx)
	defer span.End()

	c.ctrNameIndex.Release(name)
}

// ReservePodName holds a name for a pod that is being created.
func (c *ContainerServer) ReservePodName(id, name string) (string, error) {
	if err := c.podNameIndex.Reserve(name, id); err != nil {
		err = fmt.Errorf("error reserving pod name %s for id %s: %w", name, id, err)
		logrus.Warn(err)

		return "", err
	}

	return name, nil
}

// ReleasePodName releases a pod name from the index so it can be used by other
// pods.
func (c *ContainerServer) ReleasePodName(name string) {
	c.podNameIndex.Release(name)
}

// PodIDForName gets the pod ID given the pod name from the ID Index.
func (c *ContainerServer) PodIDForName(name string) (string, error) {
	return c.podNameIndex.Get(name)
}

// recoverLogError recovers a runtime panic and logs the returned error if
// existing.
func recoverLogError() {
	if err := recover(); err != nil {
		logrus.Error(err)
	}
}

// Shutdown attempts to shut down the server's storage cleanly.
func (c *ContainerServer) Shutdown() error {
	defer recoverLogError()

	close(c.monitorCh)

	_, err := c.store.Shutdown(false)
	if err != nil && !errors.Is(err, cstorage.ErrLayerUsedByContainer) {
		return err
	}

	c.StatsServer.Shutdown()

	return nil
}

type containerServerState struct {
	containers      memorystore.Storer[*oci.Container]
	infraContainers memorystore.Storer[*oci.Container]
	sandboxes       memorystore.Storer[*sandbox.Sandbox]
	// processLevels The number of sandboxes using the same SELinux MCS level. Need to release MCS Level, when count reaches 0
	processLevels map[string]int
}

// AddContainer adds a container to the container state store.
func (c *ContainerServer) AddContainer(ctx context.Context, ctr *oci.Container) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	newSandbox := c.state.sandboxes.Get(ctr.Sandbox())
	if newSandbox == nil {
		return
	}

	newSandbox.AddContainer(ctx, ctr)
	c.state.containers.Add(ctr.ID(), ctr)
}

// AddInfraContainer adds a container to the container state store.
func (c *ContainerServer) AddInfraContainer(ctx context.Context, ctr *oci.Container) {
	c.state.infraContainers.Add(ctr.ID(), ctr)
}

// GetContainer returns a container by its ID.
func (c *ContainerServer) GetContainer(ctx context.Context, id string) *oci.Container {
	return c.state.containers.Get(id)
}

// GetInfraContainer returns a container by its ID.
func (c *ContainerServer) GetInfraContainer(ctx context.Context, id string) *oci.Container {
	_, span := log.StartSpan(ctx)
	defer span.End()

	return c.state.infraContainers.Get(id)
}

// HasContainer checks if a container exists in the state.
func (c *ContainerServer) HasContainer(id string) bool {
	return c.state.containers.Get(id) != nil
}

// RemoveContainer removes a container from the container state store.
func (c *ContainerServer) RemoveContainer(ctx context.Context, ctr *oci.Container) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	sbID := ctr.Sandbox()

	sb := c.state.sandboxes.Get(sbID)
	if sb == nil {
		return
	}

	sb.RemoveContainer(ctx, ctr)
	c.RemoveStatsForContainer(ctr)

	if err := ctr.RemoveManagedPIDNamespace(); err != nil {
		log.Errorf(ctx, "Failed to remove container %s PID namespace: %v", ctr.ID(), err)
	}

	c.state.containers.Delete(ctr.ID())
}

// RemoveInfraContainer removes a container from the container state store.
func (c *ContainerServer) RemoveInfraContainer(ctx context.Context, ctr *oci.Container) {
	_, span := log.StartSpan(ctx)
	defer span.End()

	c.state.infraContainers.Delete(ctr.ID())
}

// listContainers returns a list of all containers stored by the server state.
func (c *ContainerServer) listContainers() []*oci.Container {
	return c.state.containers.List()
}

// ListContainers returns a list of all containers stored by the server state
// that match the given filter function.
func (c *ContainerServer) ListContainers(
	filters ...func(*oci.Container) bool,
) ([]*oci.Container, error) {
	containers := c.listContainers()
	if len(filters) == 0 {
		return containers, nil
	}

	filteredContainers := make([]*oci.Container, 0, len(containers))

	for _, container := range containers {
		for _, filter := range filters {
			if filter(container) {
				filteredContainers = append(filteredContainers, container)

				break
			}
		}
	}

	return filteredContainers, nil
}

// AddSandbox adds a sandbox to the sandbox state store.
func (c *ContainerServer) AddSandbox(ctx context.Context, sb *sandbox.Sandbox) error {
	_, span := log.StartSpan(ctx)
	defer span.End()

	c.state.sandboxes.Add(sb.ID(), sb)

	c.stateLock.Lock()
	defer c.stateLock.Unlock()

	return c.addSandboxPlatform(sb)
}

// GetSandbox returns a sandbox by its ID.
func (c *ContainerServer) GetSandbox(id string) *sandbox.Sandbox {
	return c.state.sandboxes.Get(id)
}

// GetSandboxContainer returns a sandbox's infra container.
func (c *ContainerServer) GetSandboxContainer(id string) *oci.Container {
	sb := c.state.sandboxes.Get(id)
	if sb == nil {
		return nil
	}

	return sb.InfraContainer()
}

// HasSandbox checks if a sandbox exists in the state.
func (c *ContainerServer) HasSandbox(id string) bool {
	return c.state.sandboxes.Get(id) != nil
}

// RemoveSandbox removes a sandbox from the state store.
func (c *ContainerServer) RemoveSandbox(ctx context.Context, id string) error {
	_, span := log.StartSpan(ctx)
	defer span.End()

	sb := c.state.sandboxes.Get(id)
	if sb == nil {
		return nil
	}

	c.stateLock.Lock()
	defer c.stateLock.Unlock()

	if err := c.removeSandboxPlatform(sb); err != nil {
		return err
	}

	c.RemoveStatsForSandbox(sb)
	c.RemoveMetricsForPodSandbox(sb)
	c.state.sandboxes.Delete(id)
	c.storageImgSvcMgr.RemoveImageService(id)
	c.storageRuntimeSvcMgr.RemoveRuntimeService(id)

	return nil
}

// ListSandboxes lists all sandboxes in the state store.
func (c *ContainerServer) ListSandboxes() []*sandbox.Sandbox {
	return c.state.sandboxes.List()
}

func (c *ContainerServer) UpdateContainerLinuxResources(
	ctr *oci.Container,
	resources *rspec.LinuxResources,
) {
	updatedSpec := ctr.Spec()
	if updatedSpec.Linux == nil {
		updatedSpec.Linux = &rspec.Linux{}
	}

	if updatedSpec.Linux.Resources == nil {
		updatedSpec.Linux.Resources = &rspec.LinuxResources{}
	}

	if updatedSpec.Linux.Resources.CPU == nil {
		updatedSpec.Linux.Resources.CPU = &rspec.LinuxCPU{}
	}

	if resources.CPU.Shares != nil {
		updatedSpec.Linux.Resources.CPU.Shares = resources.CPU.Shares
	}

	if resources.CPU.Quota != nil {
		updatedSpec.Linux.Resources.CPU.Quota = resources.CPU.Quota
	}

	if resources.CPU.Period != nil {
		updatedSpec.Linux.Resources.CPU.Period = resources.CPU.Period
	}

	if resources.CPU.Cpus != "" {
		updatedSpec.Linux.Resources.CPU.Cpus = resources.CPU.Cpus
	}

	if resources.CPU.Mems != "" {
		updatedSpec.Linux.Resources.CPU.Mems = resources.CPU.Mems
	}

	if updatedSpec.Linux.Resources.Memory == nil {
		updatedSpec.Linux.Resources.Memory = &rspec.LinuxMemory{}
	}

	if resources.Memory.Limit != nil {
		updatedSpec.Linux.Resources.Memory.Limit = resources.Memory.Limit
	}

	if resources.Memory.Swap != nil {
		updatedSpec.Linux.Resources.Memory.Swap = resources.Memory.Swap
	}

	if node.CgroupIsV2() && len(resources.Unified) != 0 {
		if updatedSpec.Linux.Resources.Unified == nil {
			updatedSpec.Linux.Resources.Unified = make(map[string]string, len(resources.Unified))
		}

		maps.Copy(updatedSpec.Linux.Resources.Unified, resources.Unified)
	}

	ctr.SetSpec(&updatedSpec)

	c.state.containers.Add(ctr.ID(), ctr)
}

func ShutdownWasUnclean(config *libconfig.Config) bool {
	// CleanShutdownFile not configured, skip
	if config.CleanShutdownFile == "" {
		return false
	}
	// CleanShutdownFile isn't supported, skip
	if _, err := os.Stat(config.CleanShutdownSupportedFileName()); err != nil {
		return false
	}
	// CleanShutdownFile is present, indicating clean shutdown
	if _, err := os.Stat(config.CleanShutdownFile); err == nil {
		return false
	}

	return true
}

// CrioContainersAndImages returns the IDs of the containers created by CRI-O
// and the IDs of the images they use. Containers created by other tools
// sharing the storage, such as Podman, are skipped.
func CrioContainersAndImages(store cstorage.Store) (crioContainers, crioImages []string, _ error) {
	containers, err := store.Containers()
	if err != nil {
		return nil, nil, err
	}

	for i := range containers {
		id := containers[i].ID

		metadataString, err := store.Metadata(id)
		if err != nil {
			continue
		}

		metadata := storage.RuntimeContainerMetadata{}
		if err := json.Unmarshal([]byte(metadataString), &metadata); err != nil {
			continue
		}

		if !storage.IsCrioContainer(&metadata) {
			continue
		}

		crioContainers = append(crioContainers, id)
		crioImages = append(crioImages, containers[i].ImageID)
	}

	return crioContainers, crioImages, nil
}

// DeleteContainer unmounts and deletes a container from the store.
// Failures are logged and do not abort the caller.
func DeleteContainer(store cstorage.Store, id string) {
	if mounted, err := store.Unmount(id, true); err != nil || mounted {
		logrus.Errorf("Unable to unmount container %s: %v", id, err)

		return
	}

	if err := store.DeleteContainer(id); err != nil {
		logrus.Errorf("Unable to delete container %s: %v", id, err)

		return
	}

	logrus.Infof("Deleted container %s", id)
}

// DeleteImage deletes an image from the store.
// Failures are logged and do not abort the caller.
func DeleteImage(store cstorage.Store, id string) {
	if _, err := store.DeleteImage(id, true); err != nil {
		logrus.Errorf("Unable to delete image %s: %v", id, err)

		return
	}

	logrus.Infof("Deleted image %s", id)
}

// removeCrioContainers deletes all CRI-O containers but keeps the images.
func removeCrioContainers(store cstorage.Store) error {
	containers, _, err := CrioContainersAndImages(store)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	for _, id := range containers {
		DeleteContainer(store, id)
	}

	return nil
}

// RemoveStorageDirectory wipes the whole storage directory. If
// never_wipe_images is set, only the CRI-O containers are removed.
func RemoveStorageDirectory(config *libconfig.Config, store cstorage.Store, force bool) error {
	if config.NeverWipeImages {
		logrus.Infof(
			"Removing CRI-O containers only and keeping images in %s because never_wipe_images is set",
			store.GraphRoot(),
		)

		return removeCrioContainers(store)
	}

	// If we do not do this, we may leak other resources that are not directly
	// in the graphroot. Erroring here should not be fatal though, it's a best
	// effort cleanup.
	if err := store.Wipe(); err != nil {
		logrus.Infof("Failed to wipe storage: %v", err)
	}

	// Unmount storage or else we will fail with -EBUSY.
	if _, err := store.Shutdown(true); err != nil {
		// CRI-O and Podman are often used together on the same node,
		// so the storage directory is shared between the two.
		//
		// Since a container started by Podman can be running, we will
		// try to detect this and return an error rather than proceed
		// with a storage wipe.
		//
		// The storage directory removal can also be forced, which will
		// then delete everything irregardless of whether there are any
		// containers running at the moment.
		if !force && errors.Is(err, cstorage.ErrLayerUsedByContainer) {
			return fmt.Errorf("failed to shutdown storage: %w", err)
		}

		logrus.Warnf("Failed to shutdown storage: %v", err)

		// At this point, storage is most likely corrupted
		// beyond repair, as such, remove any potentially
		// orphaned mounts that might still be there, and
		// prepare to completely remove the storage directory.
		if err := cmount.RecursiveUnmount(store.GraphRoot()); err != nil {
			logrus.Warnf("Failed to unmount storage: %v", err)
		}
	}

	// Completely remove storage, whatever is left (possibly orphaned layers).
	if err := os.RemoveAll(store.GraphRoot()); err != nil {
		return fmt.Errorf("failed to remove storage directory: %w", err)
	}

	return nil
}

// checkQuick returns custom storage check options with only checks known not to be
// resource-intensive enabled. Where known I/O and CPU-bound checks, such as the
// integrity and contents checks, are disabled.
func checkQuick() *cstorage.CheckOptions {
	// An alternative to `storage.CheckEverything()` and `storage.CheckMost()`
	// helper functions that turn off the expensive layers integrity verification,
	// which relies on calculating checksum for the content of the image. This is
	// both I/O and CPU intensive and, depending on the size of images, number of
	// layers, and number of files within each layer, can significantly impact the
	// node performance while the check is running. Additionally, turn off the
	// content check, which is also considered expensive.
	//
	// When the check runs, it can hold up CRI-O, eventually resulting in the node
	// being marked as "NotReady" by the kubelet, which is undesirable.
	//
	// Turning off the integrity check has the side effect of preventing CRI-O from
	// detecting whether a file is missing from the image or its content has changed.
	return &cstorage.CheckOptions{
		LayerDigests:   false, // Disabled for being I/O and CPU intensive.
		LayerMountable: true,
		LayerContents:  false, // Also disabled by `storage.CheckMost()`.
		LayerData:      true,
		ImageData:      true,
		ContainerData:  true,
	}
}

// CheckReportHasErrors checks if the report from a completed storage check includes
// any recoverable errors that storage repair could fix.
func CheckReportHasErrors(report cstorage.CheckReport) bool {
	// The `storage.Check()` returns a report object and an error,
	// where errors are most likely irrecoverable and should be
	// handled as such; the report, on the contrary, can contain
	// errors that the `storage.Repair()` could potentially fix.
	return len(report.Layers) > 0 || len(report.ROLayers) > 0 ||
		len(report.Images) > 0 || len(report.ROImages) > 0 ||
		len(report.Containers) > 0
}

// probeMonitorProcesses periodically probes the monitor processes of all containers.
// This is used to detect the case where a container monitor process exits thought its container is running.
// The way probing is delegated to each runtime implementation.
func (c *ContainerServer) probeMonitorProcesses(ctx context.Context) {
	timer := time.NewTimer(probeInterval)

	for {
		select {
		case <-c.monitorCh:
			return
		case <-timer.C:
		}

		log.Tracef(ctx, "Probe monitor processes")

		for _, ctr := range c.listContainers() {
			err := c.runtime.ProbeMonitor(ctx, ctr)
			if err != nil {
				log.Errorf(
					ctx,
					"Error handling container monitor for container %s: %v",
					ctr.ID(),
					err,
				)
			}
		}

		timer.Reset(probeInterval + time.Duration(rand.Int63n(probeJitter.Nanoseconds())))
	}
}
