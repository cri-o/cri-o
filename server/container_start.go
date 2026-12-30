package server

import (
	"context"
	"fmt"

	metadata "github.com/checkpoint-restore/checkpointctl/lib"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/lib"
	"github.com/cri-o/cri-o/internal/log"
	oci "github.com/cri-o/cri-o/internal/oci"
)

// StartContainer starts the container.
func (s *Server) StartContainer(
	ctx context.Context,
	req *types.StartContainerRequest,
) (res *types.StartContainerResponse, retErr error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	log.Infof(ctx, "Starting container: %s", req.GetContainerId())

	c, err := s.GetContainerFromShortID(ctx, req.GetContainerId())
	if err != nil {
		return nil, status.Errorf(
			codes.NotFound,
			"could not find container %q: %v",
			req.GetContainerId(),
			err,
		)
	}

	if c.Restore() {
		// If the create command found a checkpoint image, the container
		// has the restore flag set to true. At this point we need to jump
		// into the restore code.
		log.Debugf(ctx, "Restoring container %q", req.GetContainerId())

		ctr, err := s.ContainerRestore(
			ctx,
			&metadata.ContainerConfig{
				ID: c.ID(),
			},
			&lib.ContainerCheckpointOptions{},
		)
		if err != nil {
			ociContainer, err1 := s.GetContainerFromShortID(ctx, c.ID())
			if err1 != nil {
				return nil, fmt.Errorf("failed to find container %s: %w", c.ID(), err1)
			}

			s.ReleaseContainerName(ctx, ociContainer.Name())

			sb, err2 := s.LookupSandbox(c.Sandbox())
			if err2 != nil {
				// log the error, but proceed with a "nil" sandbox
				// This will continue the cleanup process using the default
				// runtime server, as "best effort" cleanup.
				log.Warnf(ctx, "Failed to lookup sandbox %s: %v", c.Sandbox(), err2)
			}

			runtimeSvc, err2 := s.StorageRuntimeServer(sb)
			if err2 == nil {
				err2 = runtimeSvc.DeleteContainer(ctx, c.ID())
			}

			if err2 != nil {
				log.Warnf(ctx, "Failed to cleanup container directory: %v", err2)
			}

			s.removeContainer(ctx, ociContainer)

			return nil, err
		}

		log.Infof(ctx, "Restored container: %s", ctr)

		return &types.StartContainerResponse{}, nil
	}

	state := c.State()
	if state.Status != oci.ContainerStateCreated {
		return nil, fmt.Errorf("container %s is not in created state: %s", c.ID(), state.Status)
	}

	sandbox := s.getSandbox(ctx, c.Sandbox())

	hooks := s.hooksRetriever.Get(ctx, sandbox.RuntimeHandler(), sandbox.Annotations())

	defer func() {
		// Detach from client request cancellation/timeout so cleanup, runtime
		// deletion, and state persistence run to completion even if the request
		// context was canceled or timed out, while preserving trace and log context.
		cleanupCtx := context.WithoutCancel(ctx)
		// if the call to StartContainer fails below we still want to fill
		// some fields of a container status. In particular, we're going to
		// adjust container started/finished time and set an error to be
		// returned in the Reason field for container status call.
		if retErr != nil {
			c.SetStartFailed(retErr)

			if hooks != nil {
				if err := hooks.PreStop(cleanupCtx, c, sandbox); err != nil {
					log.Warnf(
						cleanupCtx,
						"Failed to run pre-stop hook for container %q: %v",
						c.ID(),
						err,
					)
				}
			}

			if err := s.nri.stopContainer(cleanupCtx, sandbox, c); err != nil {
				log.Warnf(cleanupCtx, "NRI stop failed for container %q: %v", c.ID(), err)
			}

			// The post-stop cleanup retries a failed runtime delete until it
			// works, so wait for it only until the request deadline. It keeps
			// running after that, and RemoveContainer waits for it.
			removeCtx := cleanupCtx

			if deadline, ok := ctx.Deadline(); ok {
				var cancel context.CancelFunc

				removeCtx, cancel = context.WithDeadline(cleanupCtx, deadline)
				defer cancel()
			}

			// The start failed, so kill the container right away instead of
			// waiting for a graceful stop until the request times out.
			if err := s.removeContainerInPod(removeCtx, sandbox, c, 0); err != nil {
				log.Warnf(cleanupCtx, "Failed to delete container in runtime %s: %v", c.ID(), err)
			} else {
				// RemoveContainer will not find the container any more,
				// so close its seccomp notifier here.
				s.removeSeccompNotifier(cleanupCtx, c)
			}

			// The container failed to start, so report it as exited even if
			// its removal failed.
			c.SetPostStopDone()
		} else {
			if err := s.Runtime().UpdateContainerStatus(cleanupCtx, c); err != nil {
				log.Warnf(cleanupCtx, "Error updating the container status %q: %v", c.ID(), err)
			}
		}

		if err := s.ContainerStateToDisk(cleanupCtx, c); err != nil {
			log.Warnf(cleanupCtx, "Unable to write containers %s state to disk: %v", c.ID(), err)
		}
	}()

	if hooks != nil {
		if err := hooks.PreStart(ctx, c, sandbox); err != nil {
			return nil, fmt.Errorf("failed to run pre-start hook for container %q: %w", c.ID(), err)
		}
	}

	// After PreStart, so the cleanup above never runs PreStop for a
	// container whose PreStart did not run.
	if err := s.nri.startContainer(ctx, sandbox, c); err != nil {
		return nil, fmt.Errorf("NRI start failed for container %q: %w", c.ID(), err)
	}

	if err := s.ContainerServer.Runtime().StartContainer(ctx, c); err != nil {
		return nil, fmt.Errorf("failed to start container %s: %w", c.ID(), err)
	}

	s.generateCRIEvent(ctx, c, types.ContainerEventType_CONTAINER_STARTED_EVENT)

	if err := s.nri.postStartContainer(ctx, sandbox, c); err != nil {
		log.Warnf(ctx, "NRI post-start failed for container %q: %v", c.ID(), err)
	}

	log.WithFields(ctx, map[string]any{
		"description": c.Description(),
		"containerID": c.ID(),
		"sandboxID":   sandbox.ID(),
		"PID":         state.Pid,
	}).Infof("Started container")

	return &types.StartContainerResponse{}, nil
}
