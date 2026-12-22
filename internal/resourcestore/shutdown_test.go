package resourcestore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cri-o/cri-o/internal/resourcestore"
)

func TestClosedStoreRejectsPut(t *testing.T) {
	store := resourcestore.New()
	store.Close()

	if err := store.Put(
		"closed",
		&entry{id: "id"},
		resourcestore.NewResourceCleaner(),
	); err == nil {
		t.Fatal("closed store accepted a resource without a cleanup owner")
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	if err := store.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCloseWaitsForRunningCleanup(t *testing.T) {
	store := resourcestore.NewWithTimeout(time.Millisecond)
	defer store.Close()

	started := make(chan struct{})
	release := make(chan struct{})

	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()

	cleaner := resourcestore.NewResourceCleaner()
	cleaner.Add(t.Context(), "blocked cleanup", func() error {
		close(started)
		<-release

		return nil
	})

	if err := store.Put("cached", &entry{id: "id"}, cleaner); err != nil {
		t.Fatal(err)
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not start")
	}

	store.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := store.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait returned while cleanup was still running: %v", err)
	}

	unblock()

	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	if err := store.Wait(ctx); err != nil {
		t.Fatalf("cleanup did not finish: %v", err)
	}
}
