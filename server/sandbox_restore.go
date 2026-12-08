package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
	storageTypes "go.podman.io/storage/types"

	"github.com/cri-o/cri-o/internal/config/nsmgr"
	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/resourcestore"
	"github.com/cri-o/cri-o/internal/storage"
)

type failedSandbox struct {
	sandbox        *sandbox.Sandbox
	metadata       *storage.RuntimeContainerMetadata
	children       []string
	volumes        []string
	releaseNames   map[string]func()
	networkCleaned bool
	cachedNetNS    string
}

type failedNativeContainer struct {
	sandboxID      string
	sharedMonitor  *oci.ContainerMonitorProcess
	volumes        []string
	releaseNames   func()
	removeRuntime  func(context.Context, string, string) error
	runtimeCleaned bool
}

func newFailedSandbox(
	sb *sandbox.Sandbox,
	metadata *storage.RuntimeContainerMetadata,
) *failedSandbox {
	return &failedSandbox{
		sandbox: sb, metadata: metadata, releaseNames: make(map[string]func()),
	}
}

func (s *Server) reserveStoredNames(
	ctx context.Context,
	id string,
	names []string,
	podName string,
) func() {
	var release []func()

	for _, name := range names {
		if name == podName {
			if _, err := s.ReservePodName(id, name); err == nil {
				release = append(release, func() { s.ReleasePodName(name) })
			}
		} else if _, err := s.ReserveContainerName(id, name); err == nil {
			release = append(release, func() { s.ReleaseContainerName(ctx, name) })
		}
	}

	return func() {
		for _, fn := range release {
			fn()
		}
	}
}

func (s *Server) cleanupFailedSandboxes(
	ctx context.Context,
	pending map[string]*failedSandbox,
) error {
	if len(pending) == 0 {
		return nil
	}

	cleanup := func() error {
		var result error

		for id, failed := range pending {
			if err := s.cleanupFailedSandbox(ctx, id, failed); err != nil {
				result = errors.Join(
					result,
					fmt.Errorf("cleanup unrestored sandbox %s: %w", id, err),
				)

				continue
			}

			delete(pending, id)
		}

		return result
	}

	if s.switchingStorage {
		return cleanup()
	}

	cleaner := resourcestore.NewResourceCleaner()
	cleaner.Add(ctx, "cleanup unrestored native sandboxes", cleanup)

	go func() {
		if err := cleaner.Cleanup(); err != nil {
			log.Errorf(ctx, "Cleanup of unrestored native sandboxes failed: %v", err)
		}
	}()

	return nil
}

func (s *Server) cleanupFailedSandbox(
	ctx context.Context,
	id string,
	failed *failedSandbox,
) error {
	if err := s.checkStoredContainerStopped(id); err != nil {
		return err
	}

	for _, child := range failed.children {
		if err := s.checkStoredContainerStopped(child); err != nil {
			return fmt.Errorf("check child container %s: %w", child, err)
		}
	}

	if !failed.networkCleaned {
		if err := s.teardownUnrestoredSandboxNetwork(ctx, id, failed); err != nil {
			return err
		}

		failed.networkCleaned = true
	}

	if sb := failed.sandbox; sb != nil {
		if err := sb.RemoveManagedNamespaces(); err != nil {
			return err
		}

		if infra := sb.InfraContainer(); infra != nil {
			s.RemoveInfraContainer(ctx, infra)
		}
	}

	if err := s.removeCachedSandboxNamespaces(failed.cachedNetNS); err != nil {
		return err
	}

	if err := s.unmountStoredSandboxShm(id); err != nil {
		return err
	}

	for _, record := range slices.Concat(failed.volumes, failed.children, []string{id}) {
		if err := s.DeleteStoredContainer(ctx, record, ""); err != nil &&
			!errors.Is(err, storageTypes.ErrNotAContainer) {
			return err
		}

		if release := failed.releaseNames[record]; release != nil {
			release()
			delete(failed.releaseNames, record)
		}
	}

	return nil
}

func (s *Server) startFailedNativeContainerCleanup(ctx context.Context) {
	if len(s.failedNativeContainers) == 0 {
		return
	}

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	s.stopFailedNativeCleanup = func() {
		cancel()
		<-done
	}

	go func() {
		defer close(done)
		defer cancel()

		s.retryFailedNativeContainerCleanup(ctx)
	}()
}

func (s *Server) retryFailedNativeContainerCleanup(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	lastFailure := make(map[string]string)

	for {
		// The cleanup worker is the only writer after restore. Its deletions
		// lock against concurrent sandbox stop and remove operations.
		for id, failed := range s.failedNativeContainers {
			if ctx.Err() != nil {
				return
			}

			if err := s.cleanupFailedNativeContainer(ctx, id, failed); err != nil {
				if lastFailure[id] != err.Error() {
					log.Warnf(ctx, "Retaining unrestored container %s: %v", id, err)
					lastFailure[id] = err.Error()
				}

				continue
			}

			failed.releaseNames()

			s.failedNativeContainersMu.Lock()
			delete(s.failedNativeContainers, id)
			s.failedNativeContainersMu.Unlock()
			delete(lastFailure, id)
		}

		if len(s.failedNativeContainers) == 0 {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) checkFailedNativeContainerStopped(id string, failed *failedNativeContainer) error {
	if monitor := failed.sharedMonitor; monitor != nil {
		return s.NativeRootfs().CheckWorkloadStopped(id, monitor.Pid, monitor.StartTime)
	}

	return s.checkStoredContainerStopped(id)
}

func (s *Server) checkFailedNativeSandboxWorkloadsStopped(sandboxID string) error {
	s.failedNativeContainersMu.RLock()
	defer s.failedNativeContainersMu.RUnlock()

	for id, failed := range s.failedNativeContainers {
		if failed.sandboxID != sandboxID {
			continue
		}

		if err := s.checkFailedNativeContainerStopped(id, failed); err != nil {
			return fmt.Errorf(
				"cannot tear down sandbox %s with unrestored container %s: %w", sandboxID, id, err,
			)
		}
	}

	return nil
}

func (s *Server) cleanupFailedNativeContainer(
	ctx context.Context,
	id string,
	failed *failedNativeContainer,
) error {
	if err := s.checkFailedNativeContainerStopped(id, failed); err != nil {
		return err
	}

	if !failed.runtimeCleaned {
		if err := s.cleanupFailedNativeRuntime(ctx, id, failed); err != nil {
			return err
		}

		failed.runtimeCleaned = true
	}

	for _, record := range slices.Concat(failed.volumes, []string{id}) {
		if err := s.DeleteStoredContainer(ctx, record, ""); err != nil &&
			!errors.Is(err, storageTypes.ErrNotAContainer) {
			return err
		}
	}

	return nil
}

func (s *Server) cleanupFailedNativeRuntime(
	ctx context.Context,
	id string,
	failed *failedNativeContainer,
) error {
	if failed.removeRuntime != nil {
		bundle, err := s.NativeRootfs().GetRunDir(id)
		if err != nil {
			return err
		}

		if err := failed.removeRuntime(ctx, id, bundle); err != nil {
			return err
		}
	}

	if err := os.Remove(filepath.Join(s.config.ContainerExitsDir, id)); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove exit file for unrestored container %s: %w", id, err)
	}

	return nil
}

func (s *Server) checkStoredContainerStopped(id string) error {
	if rootfs := s.NativeRootfs(); rootfs != nil {
		return rootfs.CheckContainerStopped(id)
	}

	return s.checkLegacyContainerStopped(id)
}

func (s *Server) unmountStoredSandboxShm(id string) error {
	if rootfs := s.NativeRootfs(); rootfs != nil {
		return rootfs.UnmountSandboxShm(id)
	}

	return s.unmountLegacySandboxShm(id)
}

func (s *Server) teardownUnrestoredSandboxNetwork(
	ctx context.Context,
	id string,
	failed *failedSandbox,
) error {
	if sb := failed.sandbox; sb != nil {
		failed.cachedNetNS = sb.NetNsPath()
		if sb.HostNetwork() || failed.cachedNetNS != "" {
			return s.networkStop(ctx, sb)
		}
	}

	metadata := failed.metadata
	if metadata.MetadataName == "" || metadata.Namespace == "" || metadata.UID == "" {
		return errors.New("stored sandbox metadata has no complete CNI identity")
	}

	network, err := cachedSandboxNetwork(id)
	if err != nil {
		return err
	}

	network.Name = metadata.MetadataName
	network.Namespace = metadata.Namespace
	network.UID = metadata.UID

	stopCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	if err := s.config.CNIPlugin().TearDownPodWithContext(stopCtx, network); err != nil {
		return fmt.Errorf("network teardown failed: %w", err)
	}

	failed.cachedNetNS = network.NetNS

	mappings := metadata.HostPorts
	if failed.sandbox != nil {
		mappings = failed.sandbox.PortMappings()
	}

	if len(mappings) == 0 {
		if err := hostport.RemoveBySandboxID(s.hostportManager, id); err != nil {
			return fmt.Errorf("remove cached hostports for sandbox %s: %w", id, err)
		}
	} else if err := s.hostportManager.Remove(id, mappings); err != nil {
		return fmt.Errorf("remove stored hostports for sandbox %s: %w", id, err)
	}

	return nil
}

func (s *Server) removeCachedSandboxNamespaces(netNS string) error {
	// Pins created together by CRI-O use the same UUID in each namespace directory.
	name := filepath.Base(netNS)
	if err := uuid.Validate(name); err != nil ||
		filepath.Clean(netNS) != filepath.Join(s.config.NamespacesDir, "netns", name) {
		return nil
	}

	for _, nsType := range []nsmgr.NSType{nsmgr.NETNS, nsmgr.UTSNS, nsmgr.IPCNS, nsmgr.USERNS} {
		path := filepath.Join(s.config.NamespacesDir, string(nsType)+"ns", name)

		ns, err := nsmgr.GetNamespace(path, nsType)
		if ns == nil {
			return err
		}

		// On Linux the handle can remove the managed pin even if opening it failed.
		if removeErr := ns.Remove(); removeErr != nil {
			return errors.Join(err, removeErr)
		}
	}

	return nil
}
