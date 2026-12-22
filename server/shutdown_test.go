//go:build test

package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cstorage "go.podman.io/storage"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/lib"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/resourcestore"
	"github.com/cri-o/cri-o/pkg/config"
	cnimock "github.com/cri-o/cri-o/test/mocks/ocicni"
)

// Only shutdown operations are implemented; other storage operations must not run.
type shutdownStore struct {
	cstorage.Store

	root  string
	calls atomic.Int32
	err   error
}

func (s *shutdownStore) Shutdown(bool) ([]string, error) {
	s.calls.Add(1)

	return nil, s.err
}

func (s *shutdownStore) GraphRoot() string { return s.root }

func newShutdownServer(t *testing.T) (*Server, *shutdownStore) {
	t.Helper()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}

	cfg.EnablePodEvents = true
	root := t.TempDir()
	cfg.CleanShutdownFile = filepath.Join(root, "clean.shutdown")
	plugin := cnimock.NewMockCNIPlugin(gomock.NewController(t))
	plugin.EXPECT().StatusWithContext(gomock.Any()).Return(nil)

	if err := cfg.SetCNIPlugin(plugin); err != nil {
		t.Fatal(err)
	}

	store := &shutdownStore{root: root}
	s := &Server{
		ContainerServer:     lib.NewContainerServerForTest(store),
		config:              *cfg,
		resourceStore:       resourcestore.New(),
		ContainerEventsChan: make(chan types.ContainerEventResponse, 1),
	}
	t.Cleanup(s.resourceStore.Close)

	return s, store
}

func TestShutdownDoesNotFinalizeLiveHandler(t *testing.T) {
	s, store := newShutdownServer(t)

	_, shutdownRelease, err := s.shutdownNotifier.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer shutdownRelease()

	err = s.Shutdown(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown error = %v, want drain timeout", err)
	}

	if calls := store.calls.Load(); calls != 0 {
		t.Fatalf("storage finalized %d times while a handler still owns it", calls)
	}

	if _, err := os.Stat(s.config.CleanShutdownFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean marker after drain timeout: %v", err)
	}
	// A late handler must still be able to publish an event without panicking.
	s.ContainerEventsChan <- types.ContainerEventResponse{}

	if again := s.Shutdown(context.Background()); !errors.Is(again, err) {
		t.Fatalf("repeated shutdown returned %v, want original error %v", again, err)
	}
}

func TestShutdownDoesNotFinalizeRunningCleanup(t *testing.T) {
	s, store := newShutdownServer(t)
	s.resourceStore.Close()

	s.resourceStore = resourcestore.NewWithTimeout(time.Millisecond)
	defer s.resourceStore.Close()

	started := make(chan struct{})

	release := make(chan struct{})
	defer close(release)

	cleaner := resourcestore.NewResourceCleaner()
	cleaner.Add(t.Context(), "blocked cleanup", func() error {
		close(started)
		<-release

		return nil
	})

	if err := s.resourceStore.Put("cached", &sandbox.Sandbox{}, cleaner); err != nil {
		t.Fatal(err)
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not start")
	}

	if err := s.Shutdown(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown with active cached cleanup: %v", err)
	}

	if calls := store.calls.Load(); calls != 0 {
		t.Fatalf("storage finalized %d times during cached cleanup", calls)
	}
}

func TestShutdownClosesAdmission(t *testing.T) {
	s, _ := newShutdownServer(t)
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, release, err := s.shutdownNotifier.acquire(
		context.Background(),
	); !errors.Is(
		err,
		errServerShuttingDown,
	) {
		if release != nil {
			release()
		}

		t.Fatalf("admission after shutdown: %v", err)
	}
}

func TestShutdownSingleOwner(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "storage error"}[fail], func(t *testing.T) {
			s, store := newShutdownServer(t)
			if fail {
				store.err = errors.New("storage shutdown failed")
			}

			var callers sync.WaitGroup
			for range 16 {
				callers.Go(func() {
					if err := s.Shutdown(context.Background()); !errors.Is(err, store.err) {
						t.Errorf("shutdown error = %v, want %v", err, store.err)
					}
				})
			}

			callers.Wait()

			if calls := store.calls.Load(); calls != 1 {
				t.Fatalf("storage shutdown called %d times, want 1", calls)
			}

			if !fail {
				if _, err := os.Stat(s.config.CleanShutdownFile); err != nil {
					t.Fatalf("clean marker missing: %v", err)
				}

				select {
				case <-s.ContainerEventsChan:
				default:
					t.Fatal("event channel still open")
				}
			}
		})
	}
}

func TestCleanupContextStartsWhenCleanupRuns(t *testing.T) {
	type contextKey struct{}

	ctx := context.WithValue(context.Background(), contextKey{}, "request")

	ctx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()

	cleaner := resourcestore.NewResourceCleaner()
	cleaner.Add(ctx, "cached resource", func() error {
		cleanupCtx, cleanupCancel := cleanupContext(ctx)
		defer cleanupCancel()

		if err := cleanupCtx.Err(); err != nil {
			t.Errorf("cleanup inherited expired request: %v", err)
		}

		deadline, ok := cleanupCtx.Deadline()
		if !ok || time.Until(deadline) < 50*time.Second || time.Until(deadline) > time.Minute {
			t.Errorf("cleanup did not get a fresh one-minute budget: %v", deadline)
		}

		if cleanupCtx.Value(contextKey{}) != "request" {
			t.Error("cleanup lost request context values")
		}

		return nil
	})

	if err := cleaner.Cleanup(); err != nil {
		t.Fatal(err)
	}
}
