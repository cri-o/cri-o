//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package server

import (
	"context"

	"github.com/cri-o/cri-o/internal/securityprofile"
)

// SetStorageRuntimeServer sets the runtime server for the ContainerServer.
func (s *StreamService) SetRuntimeServer(server *Server) {
	s.runtimeServer = server
}

// SetContext sets the context of the StreamService.
func (s *StreamService) SetContext(ctx context.Context) {
	s.ctx = ctx
}

// MonitorStreamingURL returns the URL of the container monitor for a
// streaming request, or an empty one if CRI-O's streaming server serves it.
func MonitorStreamingURL(
	ctx context.Context,
	enabled func(runtimeHandler string) (bool, error),
	runtimeHandler, request, target string,
	serve func() (string, error),
) (string, error) {
	return monitorStreamingURL(ctx, enabled, runtimeHandler, request, target, serve)
}

// DeleteOrphanedImageVolumes deletes the image volumes of unknown containers.
func (s *Server) DeleteOrphanedImageVolumes(ctx context.Context, imageVolumes map[string]string) {
	s.deleteOrphanedImageVolumes(ctx, imageVolumes)
}

// PullImageWaiters returns the number of callers waiting for in-progress
// pulls of the image.
func (s *Server) PullImageWaiters(image string) int {
	s.pullOperationsLock.Lock()
	defer s.pullOperationsLock.Unlock()

	waiters := 0

	for pullArgs, pullOp := range s.pullOperationsInProgress {
		if pullArgs.image == image {
			waiters += pullOp.waiters
		}
	}

	return waiters
}

// PullImageWaitersWithAuth returns the number of callers waiting for
// in-progress pulls of the image which use a namespaced auth file.
func (s *Server) PullImageWaitersWithAuth(image string) int {
	s.pullOperationsLock.Lock()
	defer s.pullOperationsLock.Unlock()

	waiters := 0

	for pullArgs, pullOp := range s.pullOperationsInProgress {
		if pullArgs.image == image && pullArgs.namespacedAuth {
			waiters += pullOp.waiters
		}
	}

	return waiters
}

// SecurityProfiles returns the store of the security profiles.
func (s *Server) SecurityProfiles() *securityprofile.Store {
	return s.securityProfiles
}

// WaitForPullOperations waits until all goroutines running pull operations
// have returned.
func (s *Server) WaitForPullOperations() {
	s.pullOperationsRunning.Wait()
}
