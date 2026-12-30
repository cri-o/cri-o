//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package server

import (
	"context"
	"time"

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

// SecurityProfiles returns the store of the security profiles.
func (s *Server) SecurityProfiles() *securityprofile.Store {
	return s.securityProfiles
}

// SetDeleteRetryDelay sets the delay before the first retry of a failed
// runtime delete. It returns a function which restores the old delay.
func SetDeleteRetryDelay(delay time.Duration) func() {
	old := deleteRetryDelay
	deleteRetryDelay = delay

	return func() { deleteRetryDelay = old }
}
