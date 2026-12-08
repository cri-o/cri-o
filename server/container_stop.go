package server

import (
	"context"
	"errors"
	"fmt"
	"os"

	"go.podman.io/storage/pkg/truncindex"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/runtimehandlerhooks"
)

// StopContainer stops a running container with a grace period (i.e., timeout).
func (s *Server) StopContainer(
	ctx context.Context,
	req *types.StopContainerRequest,
) (*types.StopContainerResponse, error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	log.Infof(ctx, "Stopping container: %s (timeout: %ds)", req.GetContainerId(), req.GetTimeout())

	c, err := s.GetContainerFromShortID(ctx, req.GetContainerId())
	if err != nil {
		// The StopContainer RPC is idempotent, and must not return an error if
		// the container has already been stopped. Ref:
		// https://github.com/kubernetes/cri-api/blob/c20fa40/pkg/apis/runtime/v1/api.proto#L67-L68
		if errors.Is(err, truncindex.ErrNotExist) {
			return &types.StopContainerResponse{}, nil
		}

		return nil, status.Errorf(
			codes.NotFound,
			"could not find container %q: %v",
			req.GetContainerId(),
			err,
		)
	}

	if err := s.stopContainer(ctx, c, req.GetTimeout()); err != nil {
		return nil, err
	}

	log.Infof(ctx, "Stopped container %s: %s", c.ID(), c.Description())

	return &types.StopContainerResponse{}, nil
}

// stopContainer stops a running container with a grace period (i.e., timeout).
func (s *Server) stopContainer(ctx context.Context, ctr *oci.Container, timeout int64) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	sb := s.getSandbox(ctx, ctr.Sandbox())

	if s.NativeRootfs() != nil && ctr.Restore() {
		lock := ctr.CheckpointRestoreMutex()
		lock.Lock()
		defer lock.Unlock()

		alreadyCanceled := ctr.CheckpointRestoreCanceled()
		if ctr.CancelCheckpointRestore() || alreadyCanceled {
			if published, err := s.PersistNativeCheckpointState(ctx, ctr); err != nil {
				if !published && !alreadyCanceled {
					ctr.PrepareCheckpointRestore()
				}

				return err
			}

			if err := os.Remove(
				ctr.RestoreArchivePath(),
			); err != nil &&
				!errors.Is(err, os.ErrNotExist) {
				log.Warnf(ctx, "Removing private checkpoint input for %s: %v", ctr.ID(), err)
			}

			s.postStopCleanup(ctx, ctr, sb, nil)

			return nil
		}
	}

	hooks := s.hooksRetriever.Get(ctx, sb.RuntimeHandler(), sb.Annotations())
	if hooks != nil {
		if err := hooks.PreStop(ctx, ctr, sb); err != nil {
			return fmt.Errorf("failed to run pre-stop hook for container %q: %w", ctr.ID(), err)
		}
	}

	if err := s.ContainerServer.Runtime().StopContainer(ctx, ctr, timeout); err != nil {
		// Map request cancellation, not a context error originating in the runtime.
		if ctxErr := ctx.Err(); ctxErr != nil && isContextError(err) {
			return status.Errorf(
				status.FromContextError(ctxErr).Code(),
				"failed to stop container %s: %v", ctr.ID(), err,
			)
		}

		return fmt.Errorf("failed to stop container %s: %w", ctr.ID(), err)
	}

	s.postStopCleanup(ctx, ctr, sb, hooks)

	return nil
}

func (s *Server) postStopCleanup(
	ctx context.Context,
	ctr *oci.Container,
	sb *sandbox.Sandbox,
	hooks runtimehandlerhooks.RuntimeHandlerHooks,
) {
	runtimeSvc, err := s.StorageRuntimeServer(sb)
	if err != nil {
		log.Errorf(ctx, "Failed to get runtime service for container %s: %v", ctr.ID(), err)
	} else if err := runtimeSvc.StopContainer(ctx, ctr.ID()); err != nil {
		log.Errorf(ctx, "Failed to unmount container %s: %v", ctr.ID(), err)
	}

	if hooks != nil {
		if err := hooks.PostStop(ctx, ctr, sb); err != nil {
			// The hook failure MUST NOT prevent the Pod termination
			log.Errorf(ctx, "Failed to run post-stop hook for container %s: %v", ctr.ID(), err)
		}
	}

	if s.nri.isEnabled() {
		if err := s.Runtime().UpdateContainerStatus(ctx, ctr); err != nil {
			log.Warnf(ctx, "Error updating the container status %q: %v", ctr.ID(), err)
		}
	}

	if err := s.nri.stopContainer(ctx, sb, ctr); err != nil {
		log.Warnf(ctx, "NRI stop container request of %s failed: %v", ctr.ID(), err)
	}

	// persist container state at the end, so there's no window where CRI-O reports the container
	// as stopped, but hasn't run post stop hooks.
	if err := s.ContainerStateToDiskWithUpdate(ctx, ctr); err != nil {
		log.Warnf(ctx, "Unable to write containers %s state to disk: %v", ctr.ID(), err)
	}
}
