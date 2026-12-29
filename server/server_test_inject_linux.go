//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package server

import (
	"context"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/resourcestore"
	"github.com/cri-o/cri-o/internal/runtimehandlerhooks"
)

// HooksRetriever returns the retriever of the runtime handler hooks.
func (s *Server) HooksRetriever() *runtimehandlerhooks.HooksRetriever {
	return s.hooksRetriever
}

// CreateAndStartInfraContainer creates and starts the infra container of the
// sandbox, registering its cleanup in the resource cleaner.
func (s *Server) CreateAndStartInfraContainer(
	ctx context.Context,
	sb *sandbox.Sandbox,
	container *oci.Container,
	resourceCleaner *resourcestore.ResourceCleaner,
) error {
	return s.createAndStartInfraContainer(ctx, sb, container, nil, sb.Name(), resourceCleaner)
}
