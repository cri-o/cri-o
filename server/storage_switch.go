package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/cri-o/cri-o/internal/storage"
	libconfig "github.com/cri-o/cri-o/pkg/config"
)

// TeardownStorage stops and removes CRI-O resources on the previous backend.
// The caller holds the backend transition lock and has stopped its daemon.
func TeardownStorage(ctx context.Context, cfg *libconfig.Config) (retErr error) {
	s, err := newServer(ctx, cfg, nil, true)
	if err != nil {
		return err
	}

	defer func() { retErr = errors.Join(retErr, s.Shutdown(ctx)) }()

	for _, sandbox := range s.ListSandboxes() {
		if err := s.stopPodSandbox(ctx, sandbox); err != nil {
			return fmt.Errorf("stop sandbox %s before switching storage: %w", sandbox.ID(), err)
		}

		if err := s.removePodSandbox(ctx, sandbox); err != nil {
			return fmt.Errorf("remove sandbox %s before switching storage: %w", sandbox.ID(), err)
		}
	}

	records, err := s.StoredContainers()
	if err != nil {
		return err
	}

	runtime, err := s.StorageRuntimeServer(nil)
	if err != nil {
		return err
	}

	for _, record := range records {
		metadata, err := runtime.GetContainerMetadata(record.ID)
		if err != nil {
			return fmt.Errorf("determine ownership of stored container %s: %w", record.ID, err)
		}

		if storage.IsCrioContainer(&metadata) {
			return fmt.Errorf(
				"container or sandbox %s still needs cleanup on the previous backend",
				record.ID,
			)
		}
	}

	return nil
}
