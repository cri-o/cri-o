//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package sandbox

import (
	"github.com/cri-o/cri-o/internal/hostport"
)

// SetPortMappings sets the PortMappings for the Sandbox.
func (s *Sandbox) SetPortMappings(portMappings []*hostport.PortMapping) {
	s.portMappings = portMappings
}

// SetShmPath sets the ShmPath for the Sandbox.
func (s *Sandbox) SetShmPath(shmPath string) {
	s.shmPath = shmPath
}

// SetRuntimeHandler sets the RuntimeHandler for the Sandbox.
func (s *Sandbox) SetRuntimeHandler(runtimeHandler string) {
	s.runtimeHandler = runtimeHandler
}
