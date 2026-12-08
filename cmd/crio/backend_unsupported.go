//go:build !linux

package main

import (
	"context"

	"github.com/cri-o/cri-o/internal/storage"
	libconfig "github.com/cri-o/cri-o/pkg/config"
)

type backendSession struct{}

func openBackendSession(_ context.Context, cfg *libconfig.Config) (*backendSession, error) {
	return nil, libconfig.RemoveUnusedSocket(cfg.Listen)
}

func (*backendSession) close() error                                { return nil }
func (*backendSession) record(*libconfig.Config) error              { return nil }
func (*backendSession) takeNativeServices() *storage.NativeServices { return nil }
