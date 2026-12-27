package oci_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	task "github.com/containerd/containerd/api/runtime/task/v2"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/ttrpc"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/oci"
	crioconfig "github.com/cri-o/cri-o/pkg/config"
)

type fakeTaskService struct {
	task.TaskService

	killErr        error
	killCtx        context.Context
	killSig        syscall.Signal
	killCalls      atomic.Int32
	deleteErr      error
	deleteBlock    bool
	shutdownErr    error
	shutdownBlock  bool
	shutdownCalls  int
	shutdownCtxErr error
	stateResp      *task.StateResponse
	stateErr       error
	stateCtx       context.Context
	stateBlock     bool
	startErr       error
	waitResp       *task.WaitResponse
	waitErr        error
	waitCalls      atomic.Int32
	waitBlock      bool
	waitDone       chan struct{}
}

func (f *fakeTaskService) Start(
	_ context.Context, _ *task.StartRequest,
) (*task.StartResponse, error) {
	return &task.StartResponse{Pid: uint32(os.Getpid())}, f.startErr
}

func (f *fakeTaskService) Wait(
	ctx context.Context, _ *task.WaitRequest,
) (*task.WaitResponse, error) {
	f.waitCalls.Add(1)

	if f.waitDone != nil {
		defer close(f.waitDone)
	}

	if f.waitBlock {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	return f.waitResp, f.waitErr
}

func (f *fakeTaskService) Kill(ctx context.Context, req *task.KillRequest) (*emptypb.Empty, error) {
	f.killCalls.Add(1)
	f.killCtx = ctx
	f.killSig = syscall.Signal(req.GetSignal())

	return nil, f.killErr
}

func (f *fakeTaskService) State(
	ctx context.Context, _ *task.StateRequest,
) (*task.StateResponse, error) {
	f.stateCtx = ctx

	if f.stateBlock {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	if f.stateErr != nil {
		return nil, f.stateErr
	}

	return f.stateResp, nil
}

func (f *fakeTaskService) Delete(
	ctx context.Context,
	_ *task.DeleteRequest,
) (*task.DeleteResponse, error) {
	if f.deleteBlock {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	return nil, f.deleteErr
}

func (f *fakeTaskService) Shutdown(
	ctx context.Context,
	_ *task.ShutdownRequest,
) (*emptypb.Empty, error) {
	f.shutdownCalls++
	f.shutdownCtxErr = ctx.Err()

	if f.shutdownBlock {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	return nil, f.shutdownErr
}

func newTestContainerWithBundle(bundlePath string) *oci.Container {
	c, err := oci.NewContainer("test-ctr-id", "test-ctr", bundlePath, "",
		map[string]string{}, map[string]string{},
		map[string]string{}, "", nil, nil, "",
		&types.ContainerMetadata{}, "test-sandbox", false,
		false, false, "", "", time.Now(), "")
	Expect(err).ToNot(HaveOccurred())

	return c
}

// newTestContainerWithState returns a container in a fresh temp bundle with
// the provided state.
func newTestContainerWithState(state *oci.ContainerState) *oci.Container {
	c := newTestContainerWithBundle(GinkgoT().TempDir())
	c.SetState(state)

	return c
}

// runtimeWithTaskService returns a runtime backed by the provided handler and
// task service.
func runtimeWithTaskService(
	handler *crioconfig.RuntimeHandler,
	ctrID string,
	svc *fakeTaskService,
) oci.RuntimeVM {
	server, conn := net.Pipe()

	DeferCleanup(func() {
		_ = server.Close()
		_ = conn.Close()
	})

	r := oci.NewRuntimeVMWithHandler(handler)
	r.AddContainer(ctrID)
	r.SetTask(svc)
	r.SetClient(ttrpc.NewClient(conn))

	return r
}

var _ = t.Describe("RuntimeVM updateContainerStatus", func() {
	It("should mark container stopped when shim address is missing", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateCreated

		r := oci.NewRuntimeVM()
		err := r.UpdateContainerStatus(context.Background(), c)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().Finished.IsZero()).To(BeFalse())
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(255)))
	})

	It("should keep stopped status when shim address is missing and already stopped", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateStopped

		r := oci.NewRuntimeVM()
		err := r.UpdateContainerStatus(context.Background(), c)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
	})

	It("should mark container stopped when shim connection fails", func() {
		bundleDir := GinkgoT().TempDir()
		addressPath := filepath.Join(bundleDir, "address")
		Expect(os.WriteFile(
			addressPath, []byte("unix:///nonexistent/shim.sock\n"), 0o644,
		)).To(Succeed())

		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateRunning

		r := oci.NewRuntimeVM()
		err := r.UpdateContainerStatus(context.Background(), c)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().Finished.IsZero()).To(BeFalse())
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(255)))
	})

	It("should preserve finished time and exit code when already stopped and shim connection fails",
		func() {
			bundleDir := GinkgoT().TempDir()
			addressPath := filepath.Join(bundleDir, "address")
			Expect(os.WriteFile(
				addressPath, []byte("unix:///nonexistent/shim.sock\n"), 0o644,
			)).To(Succeed())

			originalFinished := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
			originalExitCode := int32(137)

			c := newTestContainerWithBundle(bundleDir)
			c.SetState(&oci.ContainerState{})
			c.State().Status = oci.ContainerStateStopped
			c.State().Finished = originalFinished
			c.State().ExitCode = &originalExitCode

			r := oci.NewRuntimeVM()
			err := r.UpdateContainerStatus(context.Background(), c)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
			Expect(c.State().Finished).To(Equal(originalFinished))
			Expect(c.State().ExitCode).ToNot(BeNil())
			Expect(*c.State().ExitCode).To(Equal(originalExitCode))
		})

	It("should record 255 when the container was already stopped without an exit code", func() {
		bundleDir := GinkgoT().TempDir()
		addressPath := filepath.Join(bundleDir, "address")
		Expect(os.WriteFile(
			addressPath, []byte("unix:///nonexistent/shim.sock\n"), 0o644,
		)).To(Succeed())

		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateStopped
		c.State().Finished = time.Now()

		r := oci.NewRuntimeVM()
		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(255)))
	})

	It("should not cache the exit state of a running task", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateCreated,
		})

		svc := &fakeTaskService{stateResp: &task.StateResponse{
			Status:     tasktypes.Status_RUNNING,
			ExitStatus: 0,
		}}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateRunning))
		Expect(c.State().ExitCode).To(BeNil())
		Expect(c.State().Finished.IsZero()).To(BeTrue())

		// The shim disconnects: the container stops at the time of detection.
		svc.stateResp = nil
		svc.stateErr = ttrpc.ErrClosed

		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(255)))
		Expect(c.State().Finished).To(BeTemporally("~", time.Now(), time.Minute))
	})

	It("should replace a stale finish time when the shim dies", func() {
		// An unset exit time reported by a running task is cached as the Unix
		// epoch by older versions, which IsZero does not recognize. A container
		// dying with that timestamp must not report finished_at = 0.
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})
		c.State().Finished = time.Unix(0, 0)

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{}, c.ID(),
			&fakeTaskService{stateErr: ttrpc.ErrClosed},
		)

		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(255)))
		Expect(c.State().Finished).To(BeTemporally("~", time.Now(), time.Minute))
	})

	It("should keep the exit code reported by the wait when the shim is unreachable", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		waitExitCode := int32(42)
		c.State().ExitCode = &waitExitCode

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{}, c.ID(),
			&fakeTaskService{stateErr: ttrpc.ErrClosed},
		)

		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(waitExitCode))
	})

	It("should keep the exit code of a stopped task after the shim disconnects", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		svc := &fakeTaskService{stateResp: &task.StateResponse{
			Status:     tasktypes.Status_STOPPED,
			ExitStatus: 0,
		}}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(0)))

		// The shim disconnects after it reported the exit.
		svc.stateResp = nil
		svc.stateErr = ttrpc.ErrClosed

		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(0)))
	})

	It("should return error when shim address is unreadable", func() {
		bundleDir := GinkgoT().TempDir()
		addressPath := filepath.Join(bundleDir, "address")
		Expect(os.Mkdir(addressPath, 0o755)).To(Succeed())

		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateRunning

		r := oci.NewRuntimeVM()
		err := r.UpdateContainerStatus(context.Background(), c)
		Expect(err).To(HaveOccurred())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateRunning))
	})

	It("should bound the status refresh by the request context", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{},
			c.ID(), &fakeTaskService{stateBlock: true},
		)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		// A shim which stays connected but does not answer must not hold the
		// status refresh open beyond the request.
		err := r.UpdateContainerStatus(ctx, c)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
	})

	It("should not reconnect to the shim after a deletion closed the client", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{Status: oci.ContainerStateRunning})

		// A refresh without the deletion guard would read this address, fail to
		// connect, and mark the container stopped.
		Expect(os.WriteFile(
			filepath.Join(bundleDir, "address"), []byte("missing.sock"), 0o644,
		)).To(Succeed())

		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), &fakeTaskService{})
		r.CloseForDeletion()

		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateRunning))
	})
})

var _ = t.Describe("RuntimeVM StopContainer after restore", func() {
	It("should short-circuit when container was marked stopped during restore", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateRunning

		r := oci.NewRuntimeVM()
		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(r.HasTask()).To(BeFalse())

		Expect(r.StopContainer(context.Background(), c, 30)).To(Succeed())
	})

	It("should not panic when task is nil and container is stopped", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateStopped
		c.State().Finished = time.Now()

		r := oci.NewRuntimeVM()
		Expect(r.HasTask()).To(BeFalse())
		Expect(r.StopContainer(context.Background(), c, 30)).To(Succeed())
	})
})

var _ = t.Describe("RuntimeVM DeleteContainer after restore", func() {
	It("should succeed when container is stopped and has no shim info", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateRunning

		r := oci.NewRuntimeVM()
		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
	})
})

var _ = t.Describe("RuntimeVM kill", func() {
	It("should return nil when shim has already exited (ttrpc.ErrClosed) for stop signals", func() {
		r := oci.NewRuntimeVMWithTask(&fakeTaskService{killErr: ttrpc.ErrClosed})
		Expect(r.Kill(context.Background(), "ctr-id", "", syscall.SIGTERM)).NotTo(HaveOccurred())
	})

	It("should report not alive instead of panicking when the shim is not connected", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{})

		r := oci.NewRuntimeVM()
		Expect(r.HasTask()).To(BeFalse())

		alive, err := r.IsContainerAlive(context.Background(), c)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("is not connected"))
		Expect(alive).To(BeFalse())
	})

	It("should propagate errors that are not ttrpc.ErrClosed", func() {
		r := oci.NewRuntimeVMWithTask(&fakeTaskService{killErr: context.DeadlineExceeded})
		Expect(r.Kill(context.Background(), "ctr-id", "", syscall.SIGTERM)).To(HaveOccurred())
	})

	It("should return nil when kill succeeds", func() {
		r := oci.NewRuntimeVMWithTask(&fakeTaskService{killErr: nil})
		Expect(r.Kill(context.Background(), "ctr-id", "", syscall.SIGTERM)).NotTo(HaveOccurred())
	})
})

var _ = t.Describe("RuntimeVM IsContainerAlive", func() {
	It("should report a stopped container as not alive without asking the shim", func() {
		r := oci.NewRuntimeVM()
		c := newTestContainerWithBundle(GinkgoT().TempDir())
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateStopped

		Expect(r.HasTask()).To(BeFalse())

		alive, err := r.IsContainerAlive(context.Background(), c)
		Expect(err).ToNot(HaveOccurred())
		Expect(alive).To(BeFalse())
	})

	It("should ask the shim for the state with a bounded context", func() {
		taskService := &fakeTaskService{
			stateResp: &task.StateResponse{Status: tasktypes.Status_RUNNING},
		}
		r := oci.NewRuntimeVMWithTask(taskService)
		c := newTestContainerWithBundle(GinkgoT().TempDir())

		_, err := r.IsContainerAlive(context.Background(), c)
		Expect(err).ToNot(HaveOccurred())

		Expect(taskService.stateCtx).ToNot(BeNil())
		_, hasDeadline := taskService.stateCtx.Deadline()
		Expect(hasDeadline).To(BeTrue())

		// A Kill with an empty exec ID makes kata freeze and thaw the whole
		// container, which resumes a paused workload.
		Expect(taskService.killCtx).To(BeNil())
	})

	DescribeTable("should report the state from the shim",
		func(shimState tasktypes.Status, wantAlive bool) {
			r := oci.NewRuntimeVMWithTask(
				&fakeTaskService{stateResp: &task.StateResponse{Status: shimState}},
			)
			c := newTestContainerWithBundle(GinkgoT().TempDir())

			alive, err := r.IsContainerAlive(context.Background(), c)
			Expect(err).ToNot(HaveOccurred())
			Expect(alive).To(Equal(wantAlive))
		},
		Entry("running", tasktypes.Status_RUNNING, true),
		Entry("paused", tasktypes.Status_PAUSED, true),
		Entry("created", tasktypes.Status_CREATED, true),
		Entry("stopped", tasktypes.Status_STOPPED, false),
		Entry("unknown", tasktypes.Status_UNKNOWN, false),
	)

	DescribeTable("should report not alive when the shim no longer has the container",
		func(shimErr error) {
			r := oci.NewRuntimeVMWithTask(&fakeTaskService{stateErr: shimErr})
			c := newTestContainerWithBundle(GinkgoT().TempDir())

			alive, err := r.IsContainerAlive(context.Background(), c)
			Expect(err).ToNot(HaveOccurred())
			Expect(alive).To(BeFalse())
		},
		Entry("shim closed", ttrpc.ErrClosed),
		Entry("task not found", status.Error(codes.NotFound, "task not found")),
	)

	DescribeTable("should report an unknown state when the shim does not answer",
		func(shimErr error) {
			r := oci.NewRuntimeVMWithTask(&fakeTaskService{stateErr: shimErr})
			c := newTestContainerWithBundle(GinkgoT().TempDir())

			alive, err := r.IsContainerAlive(context.Background(), c)
			Expect(alive).To(BeFalse())
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("check whether container"))
		},
		Entry("deadline", context.DeadlineExceeded),
		Entry("cancellation", context.Canceled),
		Entry("shim error", status.Error(codes.Unavailable, "shim busy")),
	)
})

var _ = t.Describe("RuntimeVM exec eligibility", func() {
	execContainer := func(r oci.RuntimeVM, c *oci.Container) error {
		return r.ExecContainer(
			context.Background(), c, []string{"true"}, nil, nil, nil, false, nil,
		)
	}

	It("should reject a container the shim reports as not running", func() {
		taskService := &fakeTaskService{
			stateResp: &task.StateResponse{Status: tasktypes.Status_STOPPED},
		}
		r := oci.NewRuntimeVMWithTask(taskService)
		c := newTestContainerWithBundle(GinkgoT().TempDir())

		err := execContainer(r, c)
		Expect(errors.Is(err, oci.ErrContainerNotRunning)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("container is not running"))

		// The exec asked the shim, so the deadline comes from the VM runtime.
		Expect(taskService.stateCtx).ToNot(BeNil())
	})

	It("should reject a container the shim no longer has on exec sync", func() {
		r := oci.NewRuntimeVMWithTask(&fakeTaskService{stateErr: ttrpc.ErrClosed})
		c := newTestContainerWithBundle(GinkgoT().TempDir())

		_, err := r.ExecSyncContainer(context.Background(), c, []string{"true"}, 0)
		Expect(errors.Is(err, oci.ErrContainerNotRunning)).To(BeTrue())
	})

	It("should reject a stopped container without a shim as not running", func() {
		r := oci.NewRuntimeVM()
		c := newTestContainerWithBundle(GinkgoT().TempDir())
		c.SetState(&oci.ContainerState{})
		c.State().Status = oci.ContainerStateStopped

		Expect(r.HasTask()).To(BeFalse())

		_, err := r.ExecSyncContainer(context.Background(), c, []string{"true"}, 0)
		Expect(errors.Is(err, oci.ErrContainerNotRunning)).To(BeTrue())
	})

	It("should report an unknown state when the shim does not answer", func() {
		r := oci.NewRuntimeVMWithTask(&fakeTaskService{stateErr: context.DeadlineExceeded})
		c := newTestContainerWithBundle(GinkgoT().TempDir())

		err := execContainer(r, c)

		var unknown *oci.ErrContainerStateUnknown
		Expect(errors.As(err, &unknown)).To(BeTrue())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
	})

	It("should report an unknown state when the shim is not connected", func() {
		r := oci.NewRuntimeVM()
		c := newTestContainerWithBundle(GinkgoT().TempDir())

		err := execContainer(r, c)

		var unknown *oci.ErrContainerStateUnknown
		Expect(errors.As(err, &unknown)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("is not connected"))
	})
})

var _ = t.Describe("RuntimeVM StartContainer exit", func() {
	It("should record the exit of the waited container before refreshing its status", func() {
		exitedAt := time.Now().Add(-time.Minute)

		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})
		svc := &fakeTaskService{
			waitResp: &task.WaitResponse{
				ExitStatus: 42,
				ExitedAt:   timestamppb.New(exitedAt),
			},
			// The status refresh after the exit fails, for example because a
			// sibling create holds the shim's lock past the deadline.
			stateErr: errors.New("state refresh unavailable"),
		}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)
		r.SetExitsPath(GinkgoT().TempDir())

		Expect(r.StartContainer(context.Background(), c)).To(Succeed())

		// The wait already confirmed the exit, so a failed refresh must not
		// leave CRI reporting the container as running.
		Eventually(func() string {
			return string(c.State().Status)
		}).Should(Equal(string(oci.ContainerStateStopped)))

		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(42)))
		Expect(c.State().Finished.Equal(exitedAt)).To(BeTrue())
	})
})

var _ = t.Describe("RuntimeVM StopContainer never-started task", func() {
	It("should stop and delete a created task without waiting when the shim reports CREATED", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateCreated,
		})
		svc := &fakeTaskService{
			stateResp: &task.StateResponse{Status: tasktypes.Status_CREATED},
			waitBlock: true,
		}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		Expect(r.StopContainer(context.Background(), c, 30)).To(Succeed())
		Expect(svc.waitCalls.Load()).To(BeZero())
		Expect(svc.killCalls.Load()).To(Equal(int32(1)))
		Expect(svc.killSig).To(Equal(syscall.SIGKILL))
		Expect(svc.killCtx).ToNot(BeNil())

		_, hasDeadline := svc.killCtx.Deadline()
		Expect(hasDeadline).To(BeTrue())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().Finished.IsZero()).To(BeFalse())
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(128 + int32(syscall.SIGKILL)))

		// Liveness must report false once CRI-O marks the never-started container
		// stopped, even while the shim still reports CREATED before Delete.
		alive, err := r.IsContainerAlive(context.Background(), c)
		Expect(err).ToNot(HaveOccurred())
		Expect(alive).To(BeFalse())

		// A post-stop status refresh before Delete must not revert a stopped
		// never-started container back to CREATED when the shim keeps CREATED.
		Expect(r.UpdateContainerStatus(context.Background(), c)).To(Succeed())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
	})

	It("should wait normally when a created container is already running on the shim", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateCreated,
		})
		svc := &fakeTaskService{
			stateResp: &task.StateResponse{Status: tasktypes.Status_RUNNING},
			waitResp:  &task.WaitResponse{ExitStatus: 0},
		}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		Expect(r.StopContainer(context.Background(), c, 30)).To(Succeed())
		Expect(svc.waitCalls.Load()).To(Equal(int32(1)))
		Expect(svc.killCalls.Load()).To(Equal(int32(1)))
		Expect(svc.killSig).To(Equal(c.StopSignal()))
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
	})

	It("should mark container stopped when created task is missing on the shim", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateCreated,
		})
		svc := &fakeTaskService{
			stateErr: status.Error(codes.NotFound, "task not found"),
		}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		Expect(r.StopContainer(context.Background(), c, 0)).To(Succeed())
		Expect(svc.waitCalls.Load()).To(BeZero())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateStopped))
		Expect(c.State().Finished.IsZero()).To(BeFalse())
		Expect(c.State().ExitCode).ToNot(BeNil())
		Expect(*c.State().ExitCode).To(Equal(int32(255)))
	})

	It("should propagate kill errors for a never-started task", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateCreated,
		})
		svc := &fakeTaskService{
			stateResp: &task.StateResponse{Status: tasktypes.Status_CREATED},
			killErr:   context.DeadlineExceeded,
		}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		err := r.StopContainer(context.Background(), c, 0)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
		Expect(string(c.State().Status)).To(Equal(oci.ContainerStateCreated))
	})

	It("should stop waiting when the caller context expires", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateCreated,
		})
		svc := &fakeTaskService{
			stateResp: &task.StateResponse{Status: tasktypes.Status_RUNNING},
			waitBlock: true,
			waitDone:  make(chan struct{}),
		}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		err := r.StopContainer(ctx, c, 30)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
		Expect(svc.killCalls.Load()).To(Equal(int32(1)))
		Eventually(svc.waitDone, time.Second).Should(BeClosed())
	})
})
