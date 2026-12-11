//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package oci

import (
	"context"
	"syscall"
	"time"

	task "github.com/containerd/containerd/api/runtime/task/v2"
	"github.com/containerd/ttrpc"

	"github.com/cri-o/cri-o/pkg/config"
)

// SetState sets the container state.
func (c *Container) SetState(state *ContainerState) {
	c.state = state
}

// SetStateAndSpoofPid sets the container state
// as well as configures the ProcessInformation to succeed
// useful for tests that don't care about pid handling.
func (c *Container) SetStateAndSpoofPid(state *ContainerState) {
	// we do this hack because most of the tests
	// don't care to set a Pid.
	// but rely on calling Pid()
	if state.Pid == 0 {
		state.Pid = 1
		state.SetInitPid(state.Pid) //nolint:errcheck // error not relevant in test setup
	}

	c.state = state
}

// LockOp takes the container's op lock, as a runtime operation like a stop
// does, and returns the function releasing it.
func (c *Container) LockOp() (unlock func()) {
	c.opLock.Lock()

	return c.opLock.Unlock
}

type RuntimeOCI struct {
	*runtimeOCI
}

func NewRuntimeOCI(r *Runtime, handler *config.RuntimeHandler) RuntimeOCI {
	return RuntimeOCI{
		runtimeOCI: &runtimeOCI{
			Runtime: r,
			root:    handler.RuntimeRoot,
			handler: handler,
		},
	}
}

type RuntimeVM struct {
	*runtimeVM
}

func newTestRuntimeVM(handler *config.RuntimeHandler) RuntimeVM {
	return RuntimeVM{
		runtimeVM: &runtimeVM{
			ctx:     context.Background(),
			handler: handler,
			ctrs:    make(map[string]containerInfo),
		},
	}
}

func NewRuntimeVM() RuntimeVM {
	return newTestRuntimeVM(&config.RuntimeHandler{})
}

func (r RuntimeVM) UpdateContainerStatus(ctx context.Context, c *Container) error {
	return r.updateContainerStatus(ctx, c)
}

func (r RuntimeVM) StopContainer(ctx context.Context, c *Container, timeout int64) error {
	return r.runtimeVM.StopContainer(ctx, c, timeout)
}

func (r RuntimeVM) DeleteContainer(ctx context.Context, c *Container) error {
	return r.runtimeVM.DeleteContainer(ctx, c)
}

func (r RuntimeVM) HasTask() bool {
	return r.task != nil
}

func NewRuntimeVMWithTask(t task.TaskService) RuntimeVM {
	r := newTestRuntimeVM(nil)
	r.task = t

	return r
}

// NewRuntimeVMWithHandler creates a RuntimeVM for the given runtime handler.
func NewRuntimeVMWithHandler(handler *config.RuntimeHandler) RuntimeVM {
	return newTestRuntimeVM(handler)
}

func (r RuntimeVM) Kill(ctx context.Context, ctrID, execID string, signal syscall.Signal) error {
	return r.kill(ctx, ctrID, execID, signal)
}

// ShimDeleteArgs returns the arguments of the shim binary's delete command.
func ShimDeleteArgs(id, bundlePath string, debug bool) []string {
	return shimArgs(id, "delete", debug, "-bundle", bundlePath)
}

// CleanupAfterDeadShim runs the shim's delete command synchronously.
func (r RuntimeVM) CleanupAfterDeadShim(ctx context.Context, c *Container) error {
	return r.cleanupAfterDeadShim(ctx, c)
}

// SetShimStatsTimeout sets the timeout of shim stats RPCs and returns a
// function to restore the previous one.
func SetShimStatsTimeout(timeout time.Duration) (restore func()) {
	previous := shimStatsTimeout
	shimStatsTimeout = timeout

	return func() { shimStatsTimeout = previous }
}

// SetTask sets the task service of the runtime.
func (r RuntimeVM) SetTask(t task.TaskService) {
	r.task = t
}

// SetClient sets the ttrpc client of the runtime.
func (r RuntimeVM) SetClient(cl *ttrpc.Client) {
	r.client = cl
}

// SetExitsPath sets the directory where exit marker files are written.
func (r RuntimeVM) SetExitsPath(path string) {
	r.exitsPath = path
}

// AddContainer registers a container in the runtime without any container IO.
func (r RuntimeVM) AddContainer(ctrID string) {
	r.Lock()
	r.ctrs[ctrID] = containerInfo{}
	r.Unlock()
}

// DeleteContainerForce runs the forced cleanup path of a container deletion.
func (r RuntimeVM) DeleteContainerForce(ctx context.Context, c *Container) error {
	c.opLock.Lock()
	defer c.opLock.Unlock()

	return r.deleteContainer(ctx, c, true)
}

// IsDeleting reports whether the runtime is deleting the container.
func (r RuntimeVM) IsDeleting() bool {
	return r.isDeleting()
}

// MarkShimUnreachable records that the container's shim connection is gone.
func (r RuntimeVM) MarkShimUnreachable() {
	r.markShimUnreachable()
}

// CloseForDeletion closes the client as a deletion does.
func (r RuntimeVM) CloseForDeletion() {
	r.closeForDeletion()
}
