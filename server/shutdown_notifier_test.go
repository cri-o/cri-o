package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestShutdownNotifierCloseCancelsAndRefuses(t *testing.T) {
	var n shutdownNotifier

	startCtx, release, err := n.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-startCtx.Done():
		t.Fatal("start context canceled before admission closed")
	default:
	}

	n.close()

	select {
	case <-startCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("admission close did not cancel the start context")
	}

	if _, _, err := n.acquire(context.Background()); !errors.Is(err, errServerShuttingDown) {
		t.Fatalf("acquire after close: %v", err)
	}

	release()

	if err := n.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownNotifierCloseBeforeAcquire(t *testing.T) {
	var n shutdownNotifier
	n.close()
	n.close()

	if _, _, err := n.acquire(context.Background()); !errors.Is(err, errServerShuttingDown) {
		t.Fatalf("acquire after close: %v", err)
	}
}

func TestShutdownNotifierConcurrentClose(t *testing.T) {
	var (
		n       shutdownNotifier
		workers sync.WaitGroup
	)
	for range 128 {
		workers.Go(func() {
			shutdownCtx, shutdownRelease, err := n.acquire(context.Background())
			if err != nil {
				if !errors.Is(err, errServerShuttingDown) {
					t.Error(err)
				}

				return
			}
			defer shutdownRelease()

			<-shutdownCtx.Done()
		})
	}

	n.close()
	workers.Wait()

	if err := n.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownNotifierWaitHonorsContext(t *testing.T) {
	var n shutdownNotifier

	_, release, err := n.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	if err := n.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait error = %v", err)
	}
}
