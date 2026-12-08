package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	imageTypes "go.podman.io/image/v5/types"
	"go.podman.io/storage/pkg/idtools"
	storageTypes "go.podman.io/storage/types"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/cri-streaming/pkg/streaming"
	kubetypes "k8s.io/kubelet/pkg/types"

	"github.com/cri-o/cri-o/internal/cert"
	"github.com/cri-o/cri-o/internal/config/seccomp"
	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/lib"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
	nriIf "github.com/cri-o/cri-o/internal/nri"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/ociartifact"
	"github.com/cri-o/cri-o/internal/resourcestore"
	"github.com/cri-o/cri-o/internal/runtimehandlerhooks"
	"github.com/cri-o/cri-o/internal/securityprofile"
	"github.com/cri-o/cri-o/internal/signals"
	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/internal/version"
	"github.com/cri-o/cri-o/internal/watchdog"
	libconfig "github.com/cri-o/cri-o/pkg/config"
	"github.com/cri-o/cri-o/server/metrics"
	"github.com/cri-o/cri-o/utils"
)

const (
	rootlessEnvName                = "_CRIO_ROOTLESS"
	irqBalanceConfigRestoreDisable = "disable"
	debounceDuration               = 200 * time.Millisecond
	defaultRegistriesConfDDir      = "/etc/containers/registries.conf.d"
	streamChunkSize                = 3000
)

var errSandboxNotCreated = errors.New("sandbox not created")

// StreamService implements streaming.Runtime.
type StreamService struct {
	streaming.Runtime

	ctx                 context.Context
	runtimeServer       *Server // needed by Exec() endpoint
	streamServer        streaming.Server
	streamServerCloseCh chan struct{}
}

// Server implements the RuntimeService and ImageService.
type Server struct {
	*lib.ContainerServer
	types.UnimplementedImageServiceServer
	types.UnimplementedRuntimeServiceServer

	config          libconfig.Config
	stream          *StreamService
	hostportManager hostport.HostPortManager

	monitorsChan        chan struct{}
	defaultIDMappings   *idtools.IDMappings
	ContainerEventsChan chan types.ContainerEventResponse

	minimumMappableUID, minimumMappableGID int64

	// pullOperationsInProgress is used to avoid pulling the same image in parallel. Goroutines
	// will block on the pullResult.
	pullOperationsInProgress map[pullArguments]*pullOperation
	// pullOperationsLock is used to synchronize pull operations.
	pullOperationsLock sync.Mutex

	resourceStore *resourcestore.ResourceStore

	seccompNotifierChan chan seccomp.Notification
	seccompNotifiers    sync.Map

	containerEventClients           sync.Map
	containerEventStreamBroadcaster sync.Once

	// NRI runtime interface
	nri *nriAPI
	// hooksRetriever allows getting the runtime hooks for the sandboxes.
	hooksRetriever *runtimehandlerhooks.HooksRetriever

	artifactStore *ociartifact.Store

	// securityProfiles holds the security profiles pulled as OCI artifacts.
	securityProfiles  *securityprofile.Store
	switchingStorage  bool
	switchNetworkDone sync.Map

	failedNativeContainersMu sync.RWMutex
	failedNativeContainers   map[string]*failedNativeContainer
	stopFailedNativeCleanup  func()
}

// pullArguments are used to identify a pullOperation via an input image name and
// possibly specified credentials.
type pullArguments struct {
	image         string
	sandboxCgroup string
	credentials   imageTypes.DockerAuthConfig
	registryToken string
	namespace     string
	imageServer   storage.ImageServer
}

// pullOperation is used to synchronize parallel pull operations via the
// server's pullCache.  Goroutines can block the pullOperation's waitgroup and
// be released once the pull operation has finished.
type pullOperation struct {
	// wg allows for Goroutines trying to pull the same image to wait until the
	// currently running pull operation has finished.
	wg sync.WaitGroup
	// imageRef is the resolved image ID to return in the CRI PullImageResponse
	imageRef string
	// err is the error indicating if the pull operation has succeeded or not.
	err error
}

// StopStreamServer stops the stream server.
func (s *Server) StopStreamServer() error {
	return s.stream.streamServer.Stop()
}

// StreamingServerCloseChan returns the close channel for the streaming server.
func (s *Server) StreamingServerCloseChan() chan struct{} {
	return s.stream.streamServerCloseCh
}

// getExec returns exec stream request.
func (s *Server) getExec(req *types.ExecRequest) (*types.ExecResponse, error) {
	return s.stream.streamServer.GetExec(req)
}

// getAttach returns attach stream request.
func (s *Server) getAttach(req *types.AttachRequest) (*types.AttachResponse, error) {
	return s.stream.streamServer.GetAttach(req)
}

// getPortForward returns port forward stream request.
func (s *Server) getPortForward(req *types.PortForwardRequest) (*types.PortForwardResponse, error) {
	return s.stream.streamServer.GetPortForward(req)
}

// restore attempts to restore the sandboxes and containers.
// For every sandbox it fails to restore, it starts a cleanup routine attempting to call CNI DEL
// For every container it fails to restore, it returns that containers image, so that
// it can be cleaned up (if we're using internal_wipe).
func (s *Server) restore(ctx context.Context) ([]storage.StorageImageID, error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	containersAndTheirImages := map[string]storage.StorageImageID{}

	containers, err := s.StoredContainers()
	inventoryComplete := err == nil
	unclassified := make(map[string]bool)

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warnf(ctx, "Could not read containers and sandboxes: %v", err)
	}

	pods := map[string]*storage.RuntimeContainerMetadata{}
	podContainers := map[string]*storage.RuntimeContainerMetadata{}
	imageVolumes := map[string]string{}
	names := map[string][]string{}
	deletedPods := map[string]*sandbox.Sandbox{}
	unrestoredPods := map[string]*failedSandbox{}
	unrestoredContainers := map[string]*failedNativeContainer{}

	for i := range containers {
		// use the default runtime service here, as ContainerMetadata is not
		// treated differently for different runtimes.
		runtimeSvc, err2 := s.StorageRuntimeServer(nil)
		if err2 != nil {
			unclassified[containers[i].ID] = true
			log.Warnf(
				ctx,
				"Error getting runtime service for %s: %v, ignoring",
				containers[i].ID,
				err2,
			)

			continue
		}

		metadata, err2 := runtimeSvc.GetContainerMetadata(containers[i].ID)
		if err2 != nil {
			unclassified[containers[i].ID] = true
			log.Warnf(ctx, "Error parsing metadata for %s: %v, ignoring", containers[i].ID, err2)

			continue
		}

		if !storage.IsCrioContainer(&metadata) {
			log.Debugf(
				ctx,
				"Container %s determined to not be a CRI-O container or sandbox",
				containers[i].ID,
			)

			continue
		}

		// Image volumes are no containers to restore, they belong to one.
		if metadata.ImageVolumeOf != "" {
			imageVolumes[containers[i].ID] = metadata.ImageVolumeOf

			continue
		}

		names[containers[i].ID] = containers[i].Names

		if metadata.Pod {
			pods[containers[i].ID] = &metadata
		} else {
			podContainers[containers[i].ID] = &metadata

			imageID, err := storage.ParseStorageImageIDFromOutOfProcessData(containers[i].ImageID)
			if err != nil {
				log.Warnf(
					ctx,
					"Error parsing image ID %q of container %q: %v, ignoring",
					containers[i].ImageID,
					containers[i].ID,
					err,
				)

				continue
			}

			containersAndTheirImages[containers[i].ID] = imageID
		}
	}

	// Restore each sandbox and check live processes and network before discarding unrestored records.
	knownPods := []*sandbox.Sandbox{}

	loadSandbox := s.LoadSandbox
	if s.switchingStorage {
		loadSandbox = s.LoadSandboxForStorageSwitch
	}

	for sbID, metadata := range pods {
		sb, err := loadSandbox(ctx, sbID)
		if err != nil && (s.NativeRootfs() != nil || s.switchingStorage) {
			log.Warnf(ctx, "Could not restore sandbox %s: %v", sbID, err)

			failed := newFailedSandbox(sb, metadata)
			unrestoredPods[sbID] = failed
			failed.releaseNames[sbID] = s.reserveStoredNames(
				ctx,
				sbID,
				names[sbID],
				metadata.PodName,
			)

			continue
		}

		// If we were able to restore a sandbox, add the pod id to the list of deletedPods, to be able to call CNI DEL
		// on the sandbox network. Otherwise, exclude pods for which we weren't able to restore a sandbox from the
		// knownPods list so that any potential stale resource associated to them is cleaned up in the network plugin GC
		if sb != nil {
			knownPods = append(knownPods, sb)

			if err != nil {
				deletedPods[sbID] = sb
			}
		}

		if err == nil {
			continue
		}

		log.Warnf(ctx, "Could not restore sandbox %s: %v", sbID, err)

		s.removeFailedLegacySandbox(ctx, sbID, names[sbID])
		// Go through the containers and delete any container that was under the deleted pod
		log.Warnf(
			ctx,
			"Deleting all containers under sandbox %s since it could not be restored",
			sbID,
		)

		for k, v := range podContainers {
			if v.PodID != sbID {
				continue
			}

			for _, n := range names[k] {
				if err := s.DeleteStoredContainer(ctx, k, n); err != nil &&
					!errors.Is(err, storageTypes.ErrNotAContainer) {
					log.Warnf(ctx, "Unable to delete container %s: %v", n, err)
				}
				// Release the container name for future use
				s.ReleaseContainerName(ctx, n)
			}
			// Remove the container from the list of podContainers, or else we'll retry the delete later,
			// causing a useless debug message.
			delete(podContainers, k)
		}
	}

	// Restore workloads before deciding which stored records can be deleted.
	for containerID, metadata := range podContainers {
		if failed := unrestoredPods[metadata.PodID]; failed != nil {
			failed.children = append(failed.children, containerID)
			failed.releaseNames[containerID] = s.reserveStoredNames(
				ctx,
				containerID,
				names[containerID],
				"",
			)

			delete(containersAndTheirImages, containerID)

			continue
		}

		err := s.LoadContainer(ctx, containerID)
		if err == nil || errors.Is(err, lib.ErrIsNonCrioContainer) {
			delete(containersAndTheirImages, containerID)

			continue
		}

		log.Warnf(ctx, "Could not restore container %s: %v", containerID, err)

		if s.switchingStorage {
			if err := s.checkStoredContainerStopped(containerID); err != nil {
				return nil, fmt.Errorf("check unrestored container %s: %w", containerID, err)
			}

			if err := s.DeleteStoredContainer(ctx, containerID, ""); err != nil &&
				!errors.Is(err, storageTypes.ErrNotAContainer) {
				return nil, fmt.Errorf("delete unrestored container %s: %w", containerID, err)
			}

			for _, name := range names[containerID] {
				s.ReleaseContainerName(ctx, name)
			}

			continue
		}

		if s.NativeRootfs() != nil {
			failed := &failedNativeContainer{
				sandboxID:    metadata.PodID,
				releaseNames: s.reserveStoredNames(ctx, containerID, names[containerID], ""),
			}
			if sb := s.GetSandbox(metadata.PodID); sb != nil && sb.InfraContainer() != nil {
				infraID := sb.InfraContainer().ID()
				failed.sharedMonitor = s.Runtime().SharedSandboxMonitor(infraID)
				failed.removeRuntime = s.Runtime().UnrestoredWorkloadCleanup(infraID)
			}

			unrestoredContainers[containerID] = failed

			delete(containersAndTheirImages, containerID)

			continue
		}

		for _, n := range names[containerID] {
			if err := s.DeleteStoredContainer(ctx, containerID, n); err != nil &&
				!errors.Is(err, storageTypes.ErrNotAContainer) {
				log.Warnf(ctx, "Unable to delete container %s: %v", n, err)
			}
			// Release the container name
			s.ReleaseContainerName(ctx, n)
		}
	}

	for volumeID, ownerID := range imageVolumes {
		owner := podContainers[ownerID]
		if owner == nil {
			continue
		}

		if failed := unrestoredPods[owner.PodID]; failed != nil {
			failed.volumes = append(failed.volumes, volumeID)

			delete(imageVolumes, volumeID)
		} else if failed := unrestoredContainers[ownerID]; failed != nil {
			failed.volumes = append(failed.volumes, volumeID)

			delete(imageVolumes, volumeID)
		}
	}

	if inventoryComplete {
		for volumeID, ownerID := range imageVolumes {
			if unclassified[ownerID] {
				delete(imageVolumes, volumeID)
			}
		}

		s.deleteOrphanedImageVolumes(ctx, imageVolumes)
	}

	// Incomplete storage inventory cannot establish that an attachment is stale.
	if inventoryComplete && len(unclassified) == 0 {
		if err := s.networkGC(context.Background(), knownPods, unrestoredPods); err != nil {
			log.Errorf(
				ctx,
				"Garbage collect stale network resources during server startup failed: %v",
				err,
			)
		}
	}

	if err := s.cleanupFailedSandboxes(ctx, unrestoredPods); err != nil {
		return nil, err
	}

	s.failedNativeContainers = unrestoredContainers

	// Cleanup the deletedPods in the networking plugin
	wipeResourceCleaner := resourcestore.NewResourceCleaner()

	for _, sb := range deletedPods {
		cleanupFunc := func() error {
			if err := s.networkStop(context.Background(), sb); err != nil {
				return err
			}

			log.Infof(ctx, "Successfully cleaned up network for pod %s", sb.ID())

			return nil
		}

		wipeResourceCleaner.Add(ctx, "cleanup sandbox network", cleanupFunc)
	}

	// If any failed to be deleted, the networking plugin is likely not ready.
	// The cleanup should be retried until it succeeds.
	go func() {
		if err := wipeResourceCleaner.Cleanup(); err != nil {
			log.Errorf(ctx, "Cleanup during server startup failed: %v", err)
		}
	}()

	// Restore sandbox IPs
	for _, sb := range s.ListSandboxes() {
		ips, err := s.getSandboxIPs(ctx, sb)
		if err != nil {
			log.Warnf(ctx, "Could not restore sandbox IP for %v: %v", sb.ID(), err)

			continue
		}

		sb.AddIPs(ips)
	}

	// Return a slice of images to remove, if internal_wipe is set.
	imagesOfDeletedContainers := make([]storage.StorageImageID, 0, len(containersAndTheirImages))
	for _, image := range containersAndTheirImages {
		imagesOfDeletedContainers = append(imagesOfDeletedContainers, image)
	}

	return imagesOfDeletedContainers, nil
}

func (s *Server) removeFailedLegacySandbox(ctx context.Context, id string, names []string) {
	for _, name := range names {
		if err := s.DeleteStoredContainer(ctx, id, name); err != nil &&
			!errors.Is(err, storageTypes.ErrNotAContainer) {
			log.Warnf(ctx, "Unable to delete container %s: %v", name, err)
		}

		s.releaseStoredSandboxName(ctx, name)
	}
}

func (s *Server) releaseStoredSandboxName(ctx context.Context, name string) {
	if strings.Contains(name, oci.InfraContainerName) {
		s.ReleaseContainerName(ctx, name)
	} else {
		s.ReleasePodName(name)
	}
}

// deleteOrphanedImageVolumes deletes the image volumes of containers which
// are not known to the server. The image volumes map their ID to the ID of the
// container they belong to. Image volumes usually get deleted together with
// their container, which is not the case if it could not be restored.
func (s *Server) deleteOrphanedImageVolumes(ctx context.Context, imageVolumes map[string]string) {
	for volumeID, containerID := range imageVolumes {
		if s.GetContainer(ctx, containerID) != nil {
			continue
		}

		log.Warnf(ctx, "Deleting image volume %s of unknown container %s", volumeID, containerID)

		runtimeSvc, err := s.StorageRuntimeServer(nil)
		if err == nil {
			err = runtimeSvc.DeleteContainer(ctx, volumeID)
		}

		if err != nil {
			log.Warnf(ctx, "Unable to delete image volume %s: %v", volumeID, err)
		}
	}
}

// Shutdown attempts to shut down the server's storage cleanly.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.stopFailedNativeCleanup != nil {
		s.stopFailedNativeCleanup()
	}

	s.config.CNIManagerShutdown()
	s.resourceStore.Close()

	if err := s.ContainerServer.Shutdown(); err != nil {
		return err
	}

	// first, make sure we sync all the changes to the file system holding
	// the graph root
	if s.NativeRootfs() == nil {
		if err := utils.Syncfs(s.StorageRoot()); err != nil {
			return fmt.Errorf("failed to sync graph root after shutting down: %w", err)
		}
	}

	if s.config.CleanShutdownFile != "" {
		// then, we write the CleanShutdownFile
		// we do this after the sync, to ensure ordering.
		// Otherwise, we may run into situations where the CleanShutdownFile
		// is written before storage, causing us to think a corrupted storage
		// is not so.
		f, err := os.Create(s.config.CleanShutdownFile)
		if err != nil {
			return fmt.Errorf("failed to write file to indicate a clean shutdown: %w", err)
		}

		f.Close()

		// finally, attempt to sync the newly created file to disk.
		// It's still possible we crash after Create but before this Sync,
		// which will lead us to think storage wasn't synced.
		// However, that's much less likely than if we don't have a second Sync,
		// and less risky than if we don't Sync after the Create
		if err := utils.SyncParent(s.config.CleanShutdownFile); err != nil {
			return fmt.Errorf("failed to sync clean shutdown file: %w", err)
		}
	}

	if s.config.EnablePodEvents {
		// closing a non-nil channel only if the evented pleg is enabled
		close(s.ContainerEventsChan)
	}

	return nil
}

func getIDMappings(config *libconfig.Config) (*idtools.IDMappings, error) {
	if config.UIDMappings == "" || config.GIDMappings == "" {
		return nil, nil
	}

	parsedUIDsMappings, err := idtools.ParseIDMap(strings.Split(config.UIDMappings, ","), "UID")
	if err != nil {
		return nil, err
	}

	parsedGIDsMappings, err := idtools.ParseIDMap(strings.Split(config.GIDMappings, ","), "GID")
	if err != nil {
		return nil, err
	}

	return idtools.NewIDMappingsFromMaps(parsedUIDsMappings, parsedGIDsMappings), nil
}

// New creates a new Server with the provided context and configuration.
func New(
	ctx context.Context,
	configIface libconfig.Iface,
) (*Server, error) {
	return NewWithNativeServices(ctx, configIface, nil)
}

// NewWithNativeServices takes ownership of native storage opened before a switch.
func NewWithNativeServices(
	ctx context.Context,
	configIface libconfig.Iface,
	native *storage.NativeServices,
) (*Server, error) {
	return newServer(ctx, configIface, native, false)
}

func newServer(
	ctx context.Context,
	configIface libconfig.Iface,
	native *storage.NativeServices,
	switchingStorage bool,
) (_ *Server, retErr error) {
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, native.Close())
		}
	}()

	if configIface == nil || configIface.GetData() == nil {
		return nil, errors.New("provided configuration interface or its data is nil")
	}

	config := configIface.GetData()

	useDefaultUmask(ctx)

	config.SystemContext.AuthFilePath = config.GlobalAuthFile
	config.SystemContext.SignaturePolicyPath = config.SignaturePolicyPath

	if err := os.MkdirAll(config.ContainerAttachSocketDir, 0o755); err != nil {
		return nil, err
	}

	// This is used to monitor container exits using inotify
	if err := os.MkdirAll(config.ContainerExitsDir, 0o755); err != nil {
		return nil, err
	}

	containerServer, err := lib.NewWithNativeServices(ctx, configIface, native)
	native = nil

	if err != nil {
		return nil, err
	}

	defer func() {
		if retErr != nil && (containerServer.NativeRootfs() != nil || switchingStorage) {
			retErr = errors.Join(retErr, containerServer.Shutdown())
		}
	}()

	if strings.ToLower(
		strings.TrimSpace(config.IrqBalanceConfigRestoreFile),
	) != irqBalanceConfigRestoreDisable {
		log.Infof(
			ctx,
			"Attempting to restore irqbalance config from %s",
			config.IrqBalanceConfigRestoreFile,
		)

		err = runtimehandlerhooks.RestoreIrqBalanceConfig(
			context.TODO(),
			config.IrqBalanceConfigFile,
			config.IrqBalanceConfigRestoreFile,
			runtimehandlerhooks.IrqSmpAffinityProcFile,
		)
		if err != nil {
			return nil, err
		}
	}

	// Check for hostport mapping
	var hostportManager hostport.HostPortManager
	if config.DisableHostPortMapping {
		hostportManager = hostport.NewNoopHostportManager()
	} else {
		hostportManager, err = hostport.NewMetaHostportManager(ctx)
		if err != nil {
			return nil, fmt.Errorf(
				"%w (use --disable-hostport-mapping to disable HostPort handling)",
				err,
			)
		}
	}

	idMappings, err := getIDMappings(config)
	if err != nil {
		return nil, err
	}

	if idMappings != nil {
		log.Errorf(
			ctx,
			"Configuration options 'uid_mappings' and 'gid_mappings' are deprecated, and will be replaced with native Kubernetes support for user namespaces in the future",
		)
	}

	if os.Getenv(rootlessEnvName) == "" {
		// Not running as rootless, reset XDG_RUNTIME_DIR and DBUS_SESSION_BUS_ADDRESS
		os.Unsetenv("XDG_RUNTIME_DIR")
		os.Unsetenv("DBUS_SESSION_BUS_ADDRESS")
	}

	defaultImageServer, err := containerServer.StorageImageServer(nil)
	if err != nil {
		return nil, err
	}

	graphRoot := containerServer.StorageRoot()

	var artifactStore *ociartifact.Store
	if rootfs := containerServer.NativeRootfs(); rootfs != nil {
		artifactStore = rootfs.ArtifactStore()
	} else {
		artifactStore, err = ociartifact.NewStore(
			graphRoot,
			config.AdditionalArtifactStores,
			config.SystemContext,
			defaultImageServer.PinnedImageRegexps(),
		)
		if err != nil {
			return nil, err
		}
	}

	s := &Server{
		ContainerServer:          containerServer,
		hostportManager:          hostportManager,
		config:                   *config,
		stream:                   &StreamService{},
		monitorsChan:             make(chan struct{}),
		defaultIDMappings:        idMappings,
		minimumMappableUID:       config.MinimumMappableUID,
		minimumMappableGID:       config.MinimumMappableGID,
		pullOperationsInProgress: make(map[pullArguments]*pullOperation),
		resourceStore:            resourcestore.New(),
		hooksRetriever:           runtimehandlerhooks.NewHooksRetriever(ctx, config),
		artifactStore:            artifactStore,
		switchingStorage:         switchingStorage,
	}

	if s.config.EnablePodEvents {
		// creating a container events channel only if the evented pleg is enabled
		s.ContainerEventsChan = make(chan types.ContainerEventResponse, 1000)
	}

	if err := configureMaxThreads(); err != nil {
		return nil, err
	}

	// Close stdin, so shortnames will not prompt
	devNullFile, err := os.Open(os.DevNull)
	if err != nil {
		return nil, fmt.Errorf("open devnull file: %w", err)
	}

	defer devNullFile.Close()

	if err := unix.Dup2(int(devNullFile.Fd()), int(os.Stdin.Fd())); err != nil {
		return nil, fmt.Errorf("close stdin: %w", err)
	}

	deletedImages, err := s.restore(ctx)
	if err != nil {
		return nil, err
	}

	if switchingStorage {
		return s, nil
	}

	s.wipeIfAppropriate(ctx, deletedImages)

	var bindAddressStr string

	bindAddress := net.ParseIP(config.StreamAddress)
	if bindAddress != nil {
		bindAddressStr = bindAddress.String()
	}

	_, err = net.LookupPort("tcp", config.StreamPort)
	if err != nil {
		return nil, err
	}

	// Prepare streaming server
	streamServerConfig := streaming.DefaultConfig
	streamServerConfig.StreamIdleTimeout = config.GetStreamIdleTimeout()

	streamServerConfig.Addr = net.JoinHostPort(bindAddressStr, config.StreamPort)

	s.stream.streamServerCloseCh = make(chan struct{})

	if config.StreamEnableTLS {
		log.Debugf(ctx, "TLS enabled for streaming server")

		certConf, err := cert.NewCertConfig(
			ctx,
			s.stream.streamServerCloseCh,
			config.StreamTLSCert,
			config.StreamTLSKey,
			config.StreamTLSCA,
			config.GetTLSMinVersion(),
			config.GetTLSCipherSuites(),
		)
		if err != nil {
			return nil, err
		}
		// We add the certs to the config, even thought the config is dynamic, because
		// the http package method, ServeTLS, checks to make sure there is a certificate in the
		// config or it throws an error.
		certificate, err := tls.LoadX509KeyPair(config.StreamTLSCert, config.StreamTLSKey)
		if err != nil {
			return nil, fmt.Errorf("load stream server x509 key pair: %w", err)
		}

		// #nosec G402 -- GetTLSMinVersion returns the validated TLS version. Any version older than TLS 1.2 will be rejected in config validation.
		streamServerConfig.TLSConfig = &tls.Config{
			GetConfigForClient: certConf.GetConfigForClient,
			Certificates:       []tls.Certificate{certificate},
			MinVersion:         config.GetTLSMinVersion(),
			CipherSuites:       config.GetTLSCipherSuites(),
		}

		log.Debugf(ctx, "Applying stream server TLS configuration")
	}

	s.stream.ctx = ctx
	s.stream.runtimeServer = s

	s.stream.streamServer, err = streaming.NewServer(streamServerConfig, s.stream)
	if err != nil {
		return nil, errors.New("unable to create streaming server")
	}

	go func() {
		defer close(s.stream.streamServerCloseCh)

		if err := s.stream.streamServer.Start(
			true,
		); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			log.Fatalf(ctx, "Failed to start streaming server: %v", err)
		}
	}()

	log.Debugf(ctx, "Sandboxes: %v", s.ListSandboxes())

	s.startReloadWatcher(ctx)

	if s.NativeRootfs() != nil || s.config.AutoReloadRegistries {
		go s.startWatcherForMirrorRegistries(
			ctx,
			s.config.SystemContext.SystemRegistriesConfDirPath,
		)
	}
	// Start the metrics server if configured to be enabled
	if s.config.EnableMetrics {
		if err := metrics.New(&s.config.MetricsConfig, &s.config.APIConfig).
			Start(ctx, s.monitorsChan); err != nil {
			return nil, err
		}
	} else {
		log.Debugf(ctx, "Metrics are disabled")
	}

	var profileBackend securityprofile.Backend
	if backend, ok := defaultImageServer.(securityprofile.Backend); ok {
		profileBackend = backend
	} else if s.NativeRootfs() != nil {
		return nil, errors.New("native image service does not provide security profile storage")
	}

	s.securityProfiles = securityprofile.New(ctx, &securityprofile.Options{
		Backend: profileBackend,
		Dir:     filepath.Join(graphRoot, "security-profiles"),
		MaxSize: config.SecurityProfileMaxSize,
		SystemContext: func(namespace string) (*imageTypes.SystemContext, error) {
			sys, err := s.contextForNamespace(namespace)

			return &sys, err
		},
	})

	if s.config.Seccomp().IsDisabled() {
		log.Infof(ctx, "Seccomp is disabled. Not starting notifier watcher")
	} else if err := s.startSeccompNotifierWatcher(ctx); err != nil {
		return nil, fmt.Errorf("start seccomp notifier watcher: %w", err)
	}

	// Set up our NRI adaptation.
	api, err := nriIf.New(s.config.NRI.WithTracing(s.config.EnableTracing))
	if err != nil {
		return nil, fmt.Errorf("failed to create NRI interface: %w", err)
	}

	s.nri = &nriAPI{
		cri: s,
		nri: api,
	}

	if err := s.nri.start(); err != nil {
		return nil, err
	}

	if err := watchdog.New(s.checkCRIHealth).Start(ctx); err != nil {
		return nil, fmt.Errorf("start systemd watchdog: %w", err)
	}

	s.startFailedNativeContainerCleanup(ctx)

	return s, nil
}

// startReloadWatcher starts a new SIGHUP go routine.
func (s *Server) startReloadWatcher(ctx context.Context) {
	// Setup the signal notifier
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, signals.Hup)

	go func() {
		for {
			// Block until the signal is received
			<-ch

			if err := s.config.Reload(ctx); err != nil {
				log.Errorf(ctx, "Unable to reload configuration: %v", err)

				continue
			}

			metrics.Instance().MetricDefaultRuntimeSet(s.config.DefaultRuntime)

			// ImageServer compiles the list with regex for both
			// pinned and sandbox/pause images, we need to update them.
			// For this operation, we set the "runtime handler" parameter to "",
			// so that the default ImageServer is used. There is no need to
			// update pinned images for runtimes that manage the images themselves.
			imageService, err := s.StorageImageServer(nil)
			if err != nil {
				log.Errorf(ctx, "Failed to get image server during config reload: %v", err)
			} else {
				if err := storage.ReloadNativeRegistryConfig(
					ctx,
					imageService,
					s.config.SystemContext,
				); err != nil {
					log.Errorf(ctx, "Failed to reload native registries configuration: %v", err)
				}

				imageService.UpdatePinnedImagesList(
					append(s.config.PinnedImages, s.config.PauseImage),
				)
				s.artifactStore.SetPinnedImageRegexps(imageService.PinnedImageRegexps())
			}

			log.Infof(ctx, "Configuration reload completed")
			// Print the current configuration.
			tomlConfig, err := s.config.ToString()
			if err != nil {
				log.Errorf(ctx, "Unable to print current configuration: %v", err)
			} else {
				log.Infof(ctx, "Current CRI-O configuration:\n%s", tomlConfig)
			}
		}
	}()

	log.Infof(ctx, "Registered SIGHUP reload watcher")
}

func useDefaultUmask(ctx context.Context) {
	const defaultUmask = 0o022

	oldUmask := unix.Umask(defaultUmask)
	if oldUmask != defaultUmask {
		log.Infof(ctx,
			"Using default umask 0o%#o instead of 0o%#o",
			defaultUmask, oldUmask,
		)
	}
}

// wipeIfAppropriate takes a list of images. If the config's VersionFilePersist
// indicates an upgrade has happened, it attempts to wipe that list of images.
// This attempt is best-effort.
func (s *Server) wipeIfAppropriate(ctx context.Context, imagesToDelete []storage.StorageImageID) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	if !s.config.InternalWipe {
		return
	}

	var (
		shouldWipeContainers, shouldWipeImages bool
		err                                    error
	)

	// Check if our persistent version file is out of date.
	// If so, we have upgrade, and we should wipe images.
	shouldWipeImages, err = version.ShouldCrioWipe(s.config.VersionFilePersist)
	if err != nil {
		log.Warnf(ctx, "Error encountered when checking whether cri-o should wipe images: %v", err)
	}

	// Unconditionally wipe containers if we should wipe images.
	if shouldWipeImages {
		shouldWipeContainers = true
	} else {
		// Check if our version file is out of date.
		// If so, we rebooted, and we should wipe containers.
		shouldWipeContainers, err = version.ShouldCrioWipe(s.config.VersionFile)
		if err != nil {
			log.Warnf(
				ctx,
				"Error encountered when checking whether cri-o should wipe containers: %v",
				err,
			)
		}
	}

	// Translate to a map so the images are only attempted to be deleted once.
	imageMapToDelete := make(map[storage.StorageImageID]struct{})
	for _, img := range imagesToDelete {
		imageMapToDelete[img] = struct{}{}
	}

	// Attempt to wipe containers, adding the images that were removed on the way.
	if shouldWipeContainers {
		// Best-effort append to imageMapToDelete
		if ctrs, err := s.ContainerServer.ListContainers(); err == nil {
			for _, ctr := range ctrs {
				if id := ctr.ImageID(); id != nil {
					imageMapToDelete[*id] = struct{}{}
				}
			}
		}

		for _, sb := range s.ListSandboxes() {
			if err := s.removePodSandbox(ctx, sb); err != nil {
				log.Warnf(ctx, "Failed to remove sandbox %s: %v", sb.ID(), err)
			}
		}
	}

	// Note: some of these will fail if some aspect of the pod cleanup failed as well,
	// but this is best-effort anyway, as the Kubelet will eventually cleanup images when
	// disk usage gets too high.
	if shouldWipeImages {
		for img := range imageMapToDelete {
			if err := s.ContainerServer.StorageImageManager().
				DeleteImage(ctx, s.config.SystemContext, img); err != nil {
				log.Warnf(ctx, "Failed to remove image %s: %v", img, err)
			}
		}
	}
}

func (s *Server) addSandbox(ctx context.Context, sb *sandbox.Sandbox) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	return s.AddSandbox(ctx, sb)
}

func (s *Server) getSandbox(ctx context.Context, id string) *sandbox.Sandbox {
	_, span := log.StartSpan(ctx)
	defer span.End()

	return s.GetSandbox(id)
}

func (s *Server) removeSandbox(ctx context.Context, id string) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	return s.RemoveSandbox(ctx, id)
}

func (s *Server) addContainer(ctx context.Context, c *oci.Container) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	s.AddContainer(ctx, c)
}

func (s *Server) addInfraContainer(ctx context.Context, c *oci.Container) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	s.AddInfraContainer(ctx, c)
}

func (s *Server) getInfraContainer(ctx context.Context, id string) *oci.Container {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	return s.GetInfraContainer(ctx, id)
}

func (s *Server) removeContainer(ctx context.Context, c *oci.Container) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	s.ContainerServer.RemoveContainer(ctx, c)
}

func (s *Server) removeInfraContainer(ctx context.Context, c *oci.Container) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	s.RemoveInfraContainer(ctx, c)
}

func (s *Server) getPodSandboxFromRequest(
	ctx context.Context,
	podSandboxID string,
) (*sandbox.Sandbox, error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	if podSandboxID == "" {
		return nil, sandbox.ErrIDEmpty
	}

	sandboxID, err := s.ContainerServer.PodIDIndex().Get(podSandboxID)
	if err != nil {
		return nil, fmt.Errorf(
			"PodSandbox with ID starting with %s not found: %w",
			podSandboxID,
			err,
		)
	}

	sb := s.getSandbox(ctx, sandboxID)
	if sb == nil {
		return nil, fmt.Errorf("specified pod sandbox not found: %s", sandboxID)
	}

	if !sb.Created() {
		return nil, errSandboxNotCreated
	}

	return sb, nil
}

// StopMonitors stops all the monitors.
func (s *Server) StopMonitors() {
	close(s.monitorsChan)
}

// MonitorsCloseChan returns the close chan for the exit monitor.
func (s *Server) MonitorsCloseChan() chan struct{} {
	return s.monitorsChan
}

// StartExitMonitor start a routine that monitors container exits
// and updates the container status.
func (s *Server) StartExitMonitor(ctx context.Context) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Fatalf(ctx, "Failed to create new watch: %v", err)
	}

	defer watcher.Close()

	done := make(chan struct{})
	go s.monitorExits(ctx, watcher, done)

	if err := watcher.Add(s.config.ContainerExitsDir); err != nil {
		log.Errorf(ctx, "Watcher.Add(%q) failed: %s", s.config.ContainerExitsDir, err)
		close(done)
	}

	<-done
}

func (s *Server) monitorExits(ctx context.Context, watcher *fsnotify.Watcher, done chan struct{}) {
	for {
		select {
		case event := <-watcher.Events:
			go s.handleExit(ctx, event)
		case err := <-watcher.Errors:
			log.Errorf(ctx, "Watch error: %v", err)
		case <-s.monitorsChan:
			log.Debugf(ctx, "Closing exit monitor...")
			close(done)

			return
		}
	}
}

func (s *Server) handleExit(ctx context.Context, event fsnotify.Event) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	log.Debugf(ctx, "Event: %v", event)

	if event.Op&fsnotify.Create != fsnotify.Create {
		return
	}

	containerID := filepath.Base(event.Name)
	log.Debugf(ctx, "Container or sandbox exited: %v", containerID)
	c := s.GetContainer(ctx, containerID)
	resource := "container"

	var sb *sandbox.Sandbox
	if c == nil {
		sb = s.GetSandbox(containerID)
		if sb == nil {
			return
		}

		c = sb.InfraContainer()
		resource = "sandbox infra"
		// We discovered the infra container stopped (potentially unexpectedly).
		// Since sandboxes status is now being judged by the sb.stopped boolean,
		// rather than the infra container's status, we have to manually set stopped here.
		// It's likely we're doing double the work here, but that's better than missing it
		// if the infra container crashed.
		sb.SetStopped(ctx, true)
	} else {
		sb = s.GetSandbox(c.Sandbox())
	}

	log.Debugf(ctx, "%s exited and found: %v", resource, containerID)

	s.postStopCleanup(ctx, c, sb, s.hooksRetriever.Get(ctx, sb.RuntimeHandler(), sb.Annotations()))

	s.generateCRIEvent(ctx, c, types.ContainerEventType_CONTAINER_STOPPED_EVENT)

	if err := os.Remove(event.Name); err != nil {
		log.Warnf(ctx, "Failed to remove exit file: %v", err)
	}
}

func (s *Server) getSandboxStatuses(
	ctx context.Context,
	sandboxID string,
) (*types.PodSandboxStatus, error) {
	sandboxStatusRequest := &types.PodSandboxStatusRequest{PodSandboxId: sandboxID}

	sandboxStatus, err := s.PodSandboxStatus(ctx, sandboxStatusRequest)
	if isNotFound(err) {
		return nil, err
	}

	if err != nil {
		return nil, fmt.Errorf("getSandboxStatuses: %w", err)
	}

	return sandboxStatus.GetStatus(), nil
}

func (s *Server) getContainerStatuses(
	ctx context.Context,
	sandboxUID string,
) ([]*types.ContainerStatus, error) {
	listContainerRequest := &types.ListContainersRequest{
		Filter: &types.ContainerFilter{
			LabelSelector: map[string]string{kubetypes.KubernetesPodUIDLabel: sandboxUID},
		},
	}

	containers, err := s.ListContainers(ctx, listContainerRequest)
	if err != nil {
		return []*types.ContainerStatus{}, err
	}

	containerStatuses := make([]*types.ContainerStatus, 0, len(containers.GetContainers()))

	for _, cc := range containers.GetContainers() {
		containerStatusRequest := &types.ContainerStatusRequest{ContainerId: cc.GetId()}

		resp, err := s.ContainerStatus(ctx, containerStatusRequest)
		if isNotFound(err) {
			continue
		}

		if err != nil {
			return []*types.ContainerStatus{}, err
		}

		containerStatuses = append(containerStatuses, resp.GetStatus())
	}

	return containerStatuses, nil
}

func (s *Server) getContainerStatusesFromSandboxID(
	ctx context.Context,
	sandboxID string,
) ([]*types.ContainerStatus, error) {
	listContainerRequest := &types.ListContainersRequest{
		Filter: &types.ContainerFilter{PodSandboxId: sandboxID},
	}

	containers, err := s.ListContainers(ctx, listContainerRequest)
	if err != nil {
		return []*types.ContainerStatus{}, err
	}

	containerStatuses := make([]*types.ContainerStatus, 0, len(containers.GetContainers()))

	for _, cc := range containers.GetContainers() {
		containerStatusRequest := &types.ContainerStatusRequest{
			ContainerId: cc.GetId(),
			Verbose:     false,
		}

		resp, err := s.ContainerStatus(ctx, containerStatusRequest)
		if isNotFound(err) {
			continue
		}

		if err != nil {
			return []*types.ContainerStatus{}, err
		}

		containerStatuses = append(containerStatuses, resp.GetStatus())
	}

	return containerStatuses, nil
}

func (s *Server) generateCRIEvent(
	ctx context.Context,
	container *oci.Container,
	eventType types.ContainerEventType,
) {
	// returning no error if the Evented PLEG feature is not enabled
	if !s.config.EnablePodEvents {
		return
	}

	// A deleted container keeps its last status, it got stopped before. Its
	// runtime implementation is gone, the lookup for the update would create
	// a new one which stays around, and start a conmon-rs server for an
	// infra container of the pod runtime type which nothing stops.
	if eventType != types.ContainerEventType_CONTAINER_DELETED_EVENT {
		if err := s.ContainerServer.Runtime().UpdateContainerStatus(ctx, container); err != nil {
			log.Errorf(
				ctx,
				"GenerateCRIEvent: event type: %s, failed to update the container status %s: %v",
				eventType,
				container.ID(),
				err,
			)

			return
		}
	}

	if !s.HasSandbox(container.Sandbox()) {
		return
	}

	sandboxStatuses, err := s.getSandboxStatuses(
		ctx,
		s.ContainerServer.GetSandbox(container.Sandbox()).ID(),
	)
	if isNotFound(err) {
		return
	}

	if err != nil {
		log.Errorf(
			ctx,
			"GenerateCRIEvent: event type: %s, failed to get sandbox statuses of the pod %s: %v",
			eventType,
			sandboxStatuses.GetMetadata().GetUid(),
			err,
		)

		return
	}

	containerStatuses, err := s.getContainerStatuses(ctx, sandboxStatuses.GetMetadata().GetUid())
	if err != nil {
		log.Errorf(
			ctx,
			"GenerateCRIEvent: event type: %s, failed to get container statuses of the pod %s: %v",
			eventType,
			sandboxStatuses.GetMetadata().GetUid(),
			err,
		)

		return
	}

	select {
	case s.ContainerEventsChan <- types.ContainerEventResponse{ContainerId: container.ID(), ContainerEventType: eventType, CreatedAt: time.Now().UnixNano(), PodSandboxStatus: sandboxStatuses, ContainersStatuses: containerStatuses}:
		log.Debugf(ctx, "Container event %s generated for %s", eventType, container.ID())
	default:
		log.Errorf(
			ctx,
			"GenerateCRIEvent: failed to generate event %s for container %s",
			eventType,
			container.ID(),
		)
		metrics.Instance().MetricContainersEventsDroppedInc()

		return
	}
}

func isNotFound(err error) bool {
	s, ok := status.FromError(err)
	if !ok {
		return ok
	}

	if s.Code() == codes.NotFound {
		return true
	}

	return false
}

// startWatcherForMirrorRegistries sets up a file watcher to monitor changes
// in the "registries.conf.d" directory (default: "/etc/containers/registries.conf.d").
// It then delegates the monitoring task to watchAndReloadMirrorRegistriesConfiguration.
func (s *Server) startWatcherForMirrorRegistries(ctx context.Context, registriesConfDDir string) {
	nativeStorage := s.NativeRootfs() != nil

	if registriesConfDDir == "" {
		log.Infof(
			ctx,
			"No registries.conf.d directory specified, defaulting to /etc/containers/registries.conf.d",
		)

		registriesConfDDir = defaultRegistriesConfDDir
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		if !nativeStorage {
			log.Fatalf(ctx, "Failed to create new watcher: %v", err)
		}

		log.Errorf(ctx, "Failed to create native registry watcher: %v", err)

		return
	}

	defer watcher.Close()

	paths := []string{registriesConfDDir}
	if nativeStorage {
		paths = append(
			paths,
			filepath.Dir(s.config.SystemContext.SystemRegistriesConfPath),
			filepath.Dir(registriesConfDDir),
		)
	}

	watching := false

	for _, path := range paths {
		if err := watcher.Add(path); err != nil {
			if !nativeStorage || !errors.Is(err, os.ErrNotExist) {
				log.Errorf(ctx, "Failed to add watcher for path %q: %s", path, err)
			}
		} else {
			watching = true
		}
	}

	if !watching {
		return
	}

	log.Infof(ctx, "Registered reload watcher for mirror registries configuration")

	s.watchAndReloadMirrorRegistriesConfiguration(ctx, watcher, filepath.Clean(registriesConfDDir))
}

func (s *Server) watchAndReloadMirrorRegistriesConfiguration(
	ctx context.Context,
	watcher *fsnotify.Watcher,
	dropInDir string,
) {
	timer := time.NewTimer(debounceDuration)
	timer.Stop()

	defer timer.Stop()

	var changed string

	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}

			directoryChanged := s.NativeRootfs() != nil && filepath.Clean(event.Name) == dropInDir
			if directoryChanged && event.Op&fsnotify.Create != 0 {
				// A replacement may arrive before fsnotify removes the old watch.
				if err := watcher.Remove(
					dropInDir,
				); err != nil &&
					!errors.Is(err, fsnotify.ErrNonExistentWatch) {
					log.Errorf(ctx, "Failed to remove old watcher for path %q: %v", dropInDir, err)
				}

				if err := watcher.Add(dropInDir); err != nil && !errors.Is(err, os.ErrNotExist) {
					log.Errorf(ctx, "Failed to add watcher for path %q: %v", dropInDir, err)
				}
			}

			if !directoryChanged && !strings.HasSuffix(filepath.Base(event.Name), ".conf") &&
				(s.NativeRootfs() == nil || filepath.Clean(event.Name) != filepath.Clean(s.config.SystemContext.SystemRegistriesConfPath)) {
				continue
			}

			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Chmod|fsnotify.Rename) != 0 {
				changed = event.Name

				timer.Reset(debounceDuration)
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}

			log.Errorf(ctx, "Watcher error: %v", err)

		case <-timer.C:
			log.Infof(ctx, "File %q changed, reloading registries configuration", changed)

			if err := s.reloadRegistryConfiguration(ctx); err != nil {
				log.Errorf(ctx, "Failed to reload registry configuration: %v", err)
			}
		}
	}
}

func (s *Server) reloadRegistryConfiguration(ctx context.Context) error {
	if s.NativeRootfs() == nil {
		return s.config.ReloadRegistries()
	}

	imageService, err := s.StorageImageServer(nil)
	if err != nil {
		return err
	}

	return storage.ReloadNativeRegistryConfig(ctx, imageService, s.config.SystemContext)
}

// ArtifactStore returns a new artifact store instance.
func (s *Server) ArtifactStore() *ociartifact.Store {
	return s.artifactStore
}
