//go:build test

package server

import (
	"context"
	"errors"
	"testing"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/resourcestore"
)

func TestSandboxCancellationPreservesOnlyRetryableWork(t *testing.T) {
	for _, tc := range []struct {
		name        string
		shutdown    bool
		closedStore bool
	}{
		{name: "client cancellation"},
		{name: "shutdown", shutdown: true},
		{name: "closed store", closedStore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newShutdownServer(t)

			requestCtx, cancel := context.WithCancel(context.Background())
			defer cancel()

			shutdownCtx, shutdownRelease, err := s.shutdownNotifier.acquire(requestCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer shutdownRelease()

			if tc.shutdown {
				s.CloseAdmission()
			} else {
				cancel()
			}

			if tc.shutdown || tc.closedStore {
				s.resourceStore.Close()
			}

			<-shutdownCtx.Done()

			storeResource := false

			_, err = s.finalizeSandboxCreation(
				shutdownCtx,
				&sandbox.Sandbox{},
				&oci.Container{},
				"id",
				"sandbox",
				resourcestore.NewResourceCleaner(),
				&storeResource,
			)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("finalize error: %v", err)
			}

			wantPreserved := !tc.shutdown && !tc.closedStore
			if storeResource != wantPreserved {
				t.Fatalf("preserve work = %t, want %t", storeResource, wantPreserved)
			}
		})
	}
}
