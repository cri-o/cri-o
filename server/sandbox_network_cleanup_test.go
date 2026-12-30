package server

import (
	"context"
	"errors"
	"testing"
	"time"

	cnicurrent "github.com/containernetworking/cni/pkg/types/100"
	"github.com/cri-o/ocicni/pkg/ocicni"
	"go.uber.org/mock/gomock"
	"k8s.io/client-go/util/workqueue"

	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/resourcestore"
	ocicnitypesmock "github.com/cri-o/cri-o/test/mocks/ocicni"
)

func TestRollbackNetworkCleanup(t *testing.T) {
	t.Parallel()

	for _, partial := range []bool{false, true} {
		name := "after successful ADD"
		if partial {
			name = "after partial ADD"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plugin := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
			s := newNetworkStopTestServer(t, plugin)
			t.Cleanup(s.stopNetworkCleanup)
			sb := newNetworkStopTestSandbox(t)

			var setupErr error
			if partial {
				setupErr = context.DeadlineExceeded
			} else {
				plugin.EXPECT().GetPodNetworkStatusWithContext(gomock.Any(), gomock.Any()).
					Return([]ocicni.NetResult{{Result: &cnicurrent.Result{CNIVersion: "1.0.0"}}}, nil)
			}

			plugin.EXPECT().SetUpPodWithContext(gomock.Any(), gomock.Any()).Return(nil, setupErr)

			recoverPlugin := make(chan struct{})

			gomock.InOrder(
				plugin.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
					Return(errors.New("DEL failed")),
				plugin.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
					DoAndReturn(func(ctx context.Context, pod ocicni.PodNetwork) error {
						if pod.ID != sb.ID() {
							t.Errorf("retried DEL for %s, want %s", pod.ID, sb.ID())
						}

						select {
						case <-recoverPlugin:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					}),
			)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			cleaner := resourcestore.NewResourceCleaner()
			released := 0

			cleaner.Add(ctx, "release pod name", func() error {
				released++

				return nil
			})

			removed := make(chan struct{})

			_, _, err := s.networkStart(ctx, sb, cleaner, func() error {
				close(removed)

				return nil
			})
			if !errors.Is(err, setupErr) {
				t.Fatalf("networkStart: %v, want %v", err, setupErr)
			}

			// Rollback must be independent of the expired Run request.
			cancel()

			if err := cleaner.Cleanup(); err != nil {
				t.Fatal(err)
			}

			if released != 1 || sb.NetworkStopped() {
				t.Fatal("rollback must release the name but keep the network pending")
			}

			select {
			case <-removed:
				t.Fatal("namespace removed before DEL succeeded")
			default:
			}

			close(recoverPlugin)

			select {
			case <-removed:
			case <-time.After(5 * time.Second):
				t.Fatal("network rollback lost after failed DEL")
			}

			s.stopNetworkCleanup()

			if !sb.NetworkStopped() || released != 1 {
				t.Fatal("recovery must finish DEL without replaying other cleanup")
			}
		})
	}
}

func testNetworkCleanup(t *testing.T, s *Server, id string) *pendingNetworkCleanup {
	t.Helper()

	sb := networkStopTestSandboxWithID(t, id)

	pod, err := s.newPodNetwork(t.Context(), sb)
	if err != nil {
		t.Fatal(err)
	}

	return newPendingNetworkCleanup(sb, &pod, nil)
}

func TestNetworkCleanupRetriesIndependently(t *testing.T) {
	t.Parallel()

	plugin := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
	s := newNetworkStopTestServer(t, plugin)
	a := testNetworkCleanup(t, s, "old")
	b := testNetworkCleanup(t, s, "other")

	// The same pod name can be reused. Only the original ID should retry.
	const failures = 21

	attempts := 0

	plugin.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, pod ocicni.PodNetwork) error {
			if pod.ID == a.sb.ID() {
				attempts++
				if attempts <= failures {
					return errors.New("plugin unavailable")
				}
			}

			return nil
		}).Times(failures + 2)

	// Drive the startup worker synchronously without sleeping for backoff.
	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.NewTypedItemExponentialFailureRateLimiter[*pendingNetworkCleanup](0, 0),
	)
	defer q.ShutDown()

	q.Add(a)
	q.Add(b)

	step := func() {
		t.Helper()

		if q.Len() == 0 || !s.processNetworkCleanup(t.Context(), q) {
			t.Fatal("lost pending network cleanup")
		}
	}

	step()
	step()

	if !b.sb.NetworkStopped() || a.sb.NetworkStopped() || attempts != 1 {
		t.Fatal("one failing DEL must not block the other sandbox")
	}

	for range failures - 1 {
		step()
	}

	if q.NumRequeues(a) != failures || a.sb.NetworkStopped() {
		t.Fatal("failed DEL must stay pending beyond the old retry limit")
	}

	step()

	if !a.sb.NetworkStopped() || q.NumRequeues(a) != 0 || q.Len() != 0 {
		t.Fatal("successful DEL must retire only its own retry")
	}
}

func TestNetworkCleanupShutdown(t *testing.T) {
	t.Parallel()

	plugin := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
	s := newNetworkStopTestServer(t, plugin)
	t.Cleanup(s.stopNetworkCleanup)

	started := make(chan struct{})

	plugin.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ ocicni.PodNetwork) error {
			close(started)
			<-ctx.Done()

			return ctx.Err()
		})

	task := testNetworkCleanup(t, s, "shutdown")
	s.enqueueNetworkCleanup(task)

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup worker did not start")
	}

	s.stopNetworkCleanup()

	if task.sb.NetworkStopped() {
		t.Fatal("shutdown must not mark an interrupted DEL successful")
	}
}

type waitingHostport struct {
	hostport.HostPortManager

	started chan context.Context
}

func (h *waitingHostport) Remove(ctx context.Context, _ string, _ []*hostport.PortMapping) error {
	h.started <- ctx

	<-ctx.Done()

	return ctx.Err()
}

func TestNetworkCleanupShutdownDuringHostport(t *testing.T) {
	t.Parallel()

	plugin := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
	s := newNetworkStopTestServer(t, plugin)
	ports := &waitingHostport{started: make(chan context.Context, 1)}
	s.hostportManager = ports
	task := testNetworkCleanup(t, s, "pending-hostport")

	if err := s.saveNetworkCleanup(task); err != nil {
		t.Fatal(err)
	}

	s.enqueueNetworkCleanup(task)

	select {
	case ctx := <-ports.started:
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > time.Minute {
			t.Error("hostport cleanup is not covered by the network stop deadline")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hostport cleanup did not start")
	}

	done := make(chan struct{})

	go func() {
		s.stopNetworkCleanup()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not cancel hostport cleanup")
	}

	if task.sb.NetworkStopped() || s.loadNetworkCleanups(t.Context())[task.Pod.ID] == nil {
		t.Fatal("shutdown lost a pending DEL")
	}
}
