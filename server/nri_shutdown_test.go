//go:build test

package server

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/nri"
	"github.com/cri-o/cri-o/internal/oci"
)

type nriCleanupKey struct{}

type cleanupNRI struct {
	nri.API

	t        *testing.T
	stopErr  error
	calls    []string
	contexts []context.Context
}

func (*cleanupNRI) IsEnabled() bool { return true }

func (n *cleanupNRI) record(ctx context.Context, operation string) {
	n.t.Helper()

	if err := ctx.Err(); err != nil {
		n.t.Errorf("%s inherited canceled request: %v", operation, err)
	}

	if ctx.Value(nriCleanupKey{}) != "request" {
		n.t.Errorf("%s lost request context values", operation)
	}

	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) < 50*time.Second || time.Until(deadline) > time.Minute {
		n.t.Errorf("%s did not receive a fresh bounded cleanup context: %v", operation, deadline)
	}

	n.calls = append(n.calls, operation)
	n.contexts = append(n.contexts, ctx)
}

func (n *cleanupNRI) StopContainer(ctx context.Context, _ nri.PodSandbox, _ nri.Container) error {
	n.record(ctx, "stop")

	return n.stopErr
}

func (n *cleanupNRI) RemoveContainer(ctx context.Context, _ nri.PodSandbox, _ nri.Container) error {
	n.record(ctx, "remove")

	return nil
}

func TestNRIRollbackAfterCancellation(t *testing.T) {
	for _, stopErr := range []error{nil, errors.New("stop failed")} {
		t.Run(
			map[bool]string{false: "success", true: "stop error"}[stopErr != nil],
			func(t *testing.T) {
				ctx := context.WithValue(t.Context(), nriCleanupKey{}, "request")
				ctx, cancel := context.WithCancel(ctx)
				cancel()

				plugin := &cleanupNRI{t: t, stopErr: stopErr}
				api := &nriAPI{nri: plugin}
				api.undoCreateContainer(ctx, &generate.Generator{Config: &rspec.Spec{}},
					&sandbox.Sandbox{}, &oci.Container{})

				if !reflect.DeepEqual(plugin.calls, []string{"stop", "remove"}) {
					t.Fatalf("rollback calls = %v, want stop then remove", plugin.calls)
				}

				for _, cleanupCtx := range plugin.contexts {
					if !errors.Is(cleanupCtx.Err(), context.Canceled) {
						t.Error("cleanup context was not released after rollback")
					}
				}
			},
		)
	}
}
