package oci

import (
	"context"
	"errors"
	"testing"
	"time"
)

type failedCreateServer struct {
	stopErr, ctxErr error
	closed          bool
}

func (s *failedCreateServer) PID() uint32 { return 1 }

func (s *failedCreateServer) Shutdown(ctx context.Context) error {
	s.ctxErr = ctx.Err()

	return s.stopErr
}

func (s *failedCreateServer) Kill(context.Context) error { return nil }

func (s *failedCreateServer) Close() error {
	s.closed = true

	return nil
}

func TestFailedPodCreateStopsServerAndReleasesRuntime(t *testing.T) {
	stopErr := errors.New("stop failed")

	for _, tc := range []struct {
		name        string
		stopErr     error
		replacement bool
		wantStored  bool
	}{
		{name: "canceled create"},
		{name: "stop failure retains ownership", stopErr: stopErr, wantStored: true},
		{name: "replacement is not removed", replacement: true, wantStored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewSpoofedContainer("infra", "name", nil, nil, "pod", "", time.Now(), "")
			impl := &runtimePod{}

			r := &Runtime{runtimeImplMap: map[string]RuntimeImpl{c.ID(): impl}}
			if tc.replacement {
				r.runtimeImplMap[c.ID()] = &runtimePod{}
			}

			server := &failedCreateServer{stopErr: tc.stopErr}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := r.cleanupFailedPodCreate(ctx, c, impl, server)
			if !errors.Is(err, tc.stopErr) {
				t.Fatalf("cleanup returned %v, want %v", err, tc.stopErr)
			}

			if server.ctxErr != nil {
				t.Fatalf("server shutdown inherited canceled context: %v", server.ctxErr)
			}

			if server.closed != (tc.stopErr == nil) {
				t.Fatalf("client closed=%t after stop error %v", server.closed, tc.stopErr)
			}

			if _, stored := r.runtimeImplMap[c.ID()]; stored != tc.wantStored {
				t.Fatalf("runtime retained=%t, want %t", stored, tc.wantStored)
			}
		})
	}
}
