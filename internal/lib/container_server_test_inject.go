//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package lib

import (
	"context"

	cstorage "go.podman.io/storage"

	"github.com/cri-o/cri-o/internal/lib/statsserver"
	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/pkg/config"
)

// NewContainerServerForTest creates a minimal ContainerServer for unit tests.
func NewContainerServerForTest(store cstorage.Store) *ContainerServer {
	c := &ContainerServer{
		store:                     store,
		config:                    &config.Config{},
		monitorCh:                 make(chan struct{}),
		mountOperationsInProgress: make(map[string]*mountOperation),
	}
	c.StatsServer = statsserver.New(context.Background(), c)

	return c
}

// SetStorageRuntimeServer sets the runtime server for the ContainerServer.
func (c *ContainerServer) SetStorageRuntimeServer(server storage.RuntimeServer) {
	c.storageRuntimeSvcMgr.SetStorageRuntimeServer(server)
}

// SetStorageImageServer sets the ImageServer for the ContainerServer.
func (c *ContainerServer) SetStorageImageServer(server storage.ImageServer) {
	c.storageImgSvcMgr.SetStorageImageServer(server)
}
