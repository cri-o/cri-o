package server

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/cri-o/ocicni/pkg/ocicni"
	"k8s.io/client-go/util/workqueue"

	"github.com/cri-o/cri-o/internal/config/nsmgr"
	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
)

// Only the exported fields are persisted. Keep the original ADD inputs,
// even if a replacement later claims the same pod name.
type pendingNetworkCleanup struct {
	Pod         ocicni.PodNetwork       `json:"pod"`
	Ports       []*hostport.PortMapping `json:"ports,omitempty"`
	Pins        map[nsmgr.NSType]string `json:"pins,omitempty"`
	DELComplete bool                    `json:"delComplete"`

	path             string
	sb               *sandbox.Sandbox
	removeNamespaces func() error
}

func newPendingNetworkCleanup(
	sb *sandbox.Sandbox, pod *ocicni.PodNetwork, removeNamespaces func() error,
) *pendingNetworkCleanup {
	task := &pendingNetworkCleanup{
		Pod:              *pod,
		Ports:            sb.PortMappings(),
		sb:               sb,
		removeNamespaces: removeNamespaces,
	}

	if removeNamespaces != nil {
		task.Pins = make(map[nsmgr.NSType]string)
		for _, ns := range sb.NamespacePaths() {
			task.Pins[ns.Type()] = ns.Path()
		}
	}

	return task
}

func (s *Server) cleanupNetwork(ctx context.Context, task *pendingNetworkCleanup) error {
	if !task.DELComplete {
		if err := s.tearDownPodNetwork(ctx, &task.Pod, task.Ports); err != nil {
			return err
		}

		// A plugin may report success after its caller has been cancelled.
		// Leave the checkpoint and pins for the next daemon in that case.
		if err := ctx.Err(); err != nil {
			return err
		}

		task.DELComplete = true
		if task.sb != nil {
			if err := task.sb.SetNetworkStopped(ctx, false); err != nil {
				return err
			}
		}
	}

	if task.removeNamespaces != nil {
		// If namespace removal fails, restart should resume at this step.
		if task.path != "" {
			if err := ctx.Err(); err != nil {
				return err
			}

			if err := s.saveNetworkCleanup(task); err != nil {
				return err
			}
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		if err := task.removeNamespaces(); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if task.path != "" {
		if err := os.Remove(task.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	return nil
}

// Only rollback and failed restores need a background owner. For live
// sandboxes Stop and Remove report errors directly to the caller.
type networkCleanupQueue struct {
	mu      sync.Mutex
	closed  bool
	queue   workqueue.TypedRateLimitingInterface[*pendingNetworkCleanup]
	cancel  context.CancelFunc
	workers sync.WaitGroup
	drained chan struct{}
}

func (s *Server) enqueueNetworkCleanup(task *pendingNetworkCleanup) {
	c := &s.networkCleanup

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		log.Warnf(
			context.Background(),
			"Server shutting down with pending network cleanup for %s",
			task.Pod.ID,
		)

		return
	}

	if c.queue == nil {
		ctx, cancel := context.WithCancel(context.Background())
		c.cancel = cancel
		c.queue = workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemExponentialFailureRateLimiter[*pendingNetworkCleanup](
				500*time.Millisecond,
				time.Minute,
			),
		)

		// Bound concurrency while allowing another sandbox to make progress
		// even when a plugin takes the entire DEL timeout.
		for range 2 {
			c.workers.Go(func() {
				for s.processNetworkCleanup(ctx, c.queue) {
				}
			})
		}
	}

	c.queue.Add(task)
}

func (s *Server) processNetworkCleanup(
	ctx context.Context, queue workqueue.TypedRateLimitingInterface[*pendingNetworkCleanup],
) bool {
	task, shutdown := queue.Get()
	if shutdown {
		return false
	}
	defer queue.Done(task)

	if ctx.Err() != nil {
		queue.Forget(task)

		return false
	}

	if err := s.cleanupNetwork(ctx, task); err != nil && ctx.Err() == nil {
		log.Warnf(ctx, "Network cleanup for sandbox %s failed, retrying: %v", task.Pod.ID, err)
		queue.AddRateLimited(task)
	} else {
		queue.Forget(task)
	}

	return ctx.Err() == nil
}

func (s *Server) stopNetworkCleanup() {
	c := &s.networkCleanup

	c.mu.Lock()

	if !c.closed && c.queue != nil {
		c.cancel()
		c.queue.ShutDown()
		c.drained = make(chan struct{})

		go func() {
			c.workers.Wait()
			close(c.drained)
		}()
	}

	c.closed = true
	drained := c.drained
	c.mu.Unlock()

	if drained == nil {
		return
	}

	// CNI RawExec can still be draining inherited pipes after cancellation.
	// The manager stops polling but does not close the in-flight plugin.
	// A late DEL cannot start another operation or change the checkpoint.
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		log.Warnf(context.Background(), "Network cleanup still pending at shutdown")
	}
}
