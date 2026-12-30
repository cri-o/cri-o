package server

import (
	"context"
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
)

// Keep the original sandbox, not a name lookup: a replacement pod may
// already have claimed the same name by the time the plugin recovers.
type pendingNetworkCleanup struct {
	sb               *sandbox.Sandbox
	removeNamespaces func() error
}

func (s *Server) cleanupNetwork(ctx context.Context, task *pendingNetworkCleanup) error {
	if err := s.networkStop(ctx, task.sb); err != nil {
		return err
	}

	if task.removeNamespaces != nil {
		return task.removeNamespaces()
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
}

func (s *Server) enqueueNetworkCleanup(task *pendingNetworkCleanup) {
	c := &s.networkCleanup

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		log.Warnf(
			context.Background(),
			"Server shutting down with pending network cleanup for %s",
			task.sb.ID(),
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
		log.Warnf(ctx, "Network cleanup for sandbox %s failed, retrying: %v", task.sb.ID(), err)
		queue.AddRateLimited(task)
	} else {
		queue.Forget(task)
	}

	return true
}

func (s *Server) stopNetworkCleanup() {
	c := &s.networkCleanup

	c.mu.Lock()

	c.closed = true
	if c.queue != nil {
		c.cancel()
		c.queue.ShutDown()
	}
	c.mu.Unlock()

	c.workers.Wait()
}
