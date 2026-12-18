package server

import (
	"context"
	"errors"
	"sync"
)

var errServerShuttingDown = errors.New("server is shutting down")

// shutdownNotifier controls admission of new workload starts and notifies them
// when the host or daemon is shutting down. It owns the context canceled when
// admission closes. The zero value is ready to use.
type shutdownNotifier struct {
	mu     sync.Mutex
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// acquire returns a context canceled by either the request or shutdown
// admission, plus a release function. New starts are refused once admission is
// closed.
func (n *shutdownNotifier) acquire(ctx context.Context) (context.Context, func(), error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.closed {
		return nil, nil, errServerShuttingDown
	}

	if n.ctx == nil {
		n.ctx, n.cancel = context.WithCancel(context.Background())
	}

	startCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(n.ctx, cancel)
	n.wg.Add(1)

	return startCtx, func() {
		stop()
		cancel()
		n.wg.Done()
	}, nil
}

// isClosed reports whether new starts are being refused.
func (n *shutdownNotifier) isClosed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.closed
}

// close refuses new starts and cancels in-flight ones.
func (n *shutdownNotifier) close() {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.closed {
		return
	}

	n.closed = true
	if n.cancel != nil {
		n.cancel()
	}
}

// wait blocks until all admitted start handlers have returned.
func (n *shutdownNotifier) wait(ctx context.Context) error {
	done := make(chan struct{})

	go func() {
		n.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
