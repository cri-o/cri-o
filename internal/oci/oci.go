package oci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/docker/go-units"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/cri-streaming/pkg/streaming/remotecommand"

	"github.com/cri-o/cri-o/internal/config/seccomp"
	"github.com/cri-o/cri-o/internal/lib/stats"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/pkg/config"
)

const (
	// ContainerStateCreated represents the created state of a container.
	ContainerStateCreated = "created"
	// ContainerStatePaused represents the paused state of a container.
	ContainerStatePaused = "paused"
	// ContainerStateRunning represents the running state of a container.
	ContainerStateRunning = "running"
	// ContainerStateStopped represents the stopped state of a container.
	ContainerStateStopped = "stopped"

	// killContainerTimeout is the timeout that we wait for the container to
	// be SIGKILLed.
	killContainerTimeout = 2 * time.Minute

	// maxExecSyncSize is the maximum size of exec sync output CRI-O will process.
	// It is set to the amount of logs allowed in the dockershim implementation:
	// https://github.com/kubernetes/kubernetes/pull/82514
	maxExecSyncSize = 16 * 1024 * 1024
)

// Runtime is the generic structure holding both global and specific
// information about the runtime.
type Runtime struct {
	config              *config.Config
	runtimeImplMap      map[string]RuntimeImpl
	runtimeImplMapMutex sync.RWMutex
}

// RuntimeImpl is an interface used by the caller to interact with the
// container runtime. The purpose of this interface being to abstract
// implementations and their associated assumptions regarding the way to
// interact with containers. This will allow for new implementations of
// this interface, especially useful for the case of VM based container
// runtimes. Assumptions based on the fact that a container process runs
// on the host will be limited to the RuntimeOCI implementation.
type RuntimeImpl interface {
	CreateContainer(context.Context, *Container, string, bool) error
	StartContainer(context.Context, *Container) error
	ExecContainer(context.Context, *Container, []string, io.Reader, io.WriteCloser, io.WriteCloser,
		bool, <-chan remotecommand.TerminalSize) error
	ExecSyncContainer(context.Context, *Container, []string, int64) (*types.ExecSyncResponse, error)
	UpdateContainer(context.Context, *Container, *rspec.LinuxResources) error
	StopContainer(context.Context, *Container, int64) error
	DeleteContainer(context.Context, *Container) error
	UpdateContainerStatus(context.Context, *Container) error
	PauseContainer(context.Context, *Container) error
	UnpauseContainer(context.Context, *Container) error
	CgroupStats(context.Context, *Container, string) (*stats.CgroupStats, error)
	DiskStats(context.Context, *Container, string) (*stats.DiskStats, error)
	AttachContainer(context.Context, *Container, io.Reader, io.WriteCloser, io.WriteCloser,
		bool, <-chan remotecommand.TerminalSize) error
	PortForwardContainer(context.Context, *Container, string,
		int32, io.ReadWriteCloser) error
	ReopenContainerLog(context.Context, *Container) error
	CheckpointContainer(context.Context, *Container, *rspec.Spec, bool) error
	RestoreContainer(context.Context, *Container, string, string) error
	IsContainerAlive(context.Context, *Container) (bool, error)
	// ProbeMonitor is used to check the liveness of the container monitor process.
	ProbeMonitor(context.Context, *Container) error
	ServeExecContainer(
		context.Context,
		*Container,
		[]string,
		bool,
		bool,
		bool,
		bool,
	) (string, error)
	ServeAttachContainer(context.Context, *Container, bool, bool, bool) (string, error)
	ServePortForwardContainer(context.Context, *Container, string) (string, error)
}

// New creates a new Runtime with options provided.
func New(c *config.Config) (*Runtime, error) {
	execNotifyDir := filepath.Join(c.ContainerAttachSocketDir, "exec-pid-dir")
	if err := os.MkdirAll(execNotifyDir, 0o750); err != nil {
		return nil, fmt.Errorf("create oci runtime pid dir: %w", err)
	}

	// Publish the current runtime configuration as the initial snapshot,
	// so that all lookups of this runtime are backed by it from the very
	// beginning. This is idempotent with the publication of the validated
	// configuration in Config.Validate.
	c.PublishRuntimeSnapshot()

	return &Runtime{
		config:         c,
		runtimeImplMap: make(map[string]RuntimeImpl),
	}, nil
}

// Runtimes returns the map of OCI runtimes.
func (r *Runtime) Runtimes() config.Runtimes {
	return r.config.RuntimeSnapshot().Runtimes
}

// ValidateRuntimeHandler returns an error if the runtime handler string
// provided does not match any valid use case.
func (r *Runtime) ValidateRuntimeHandler(handler string) (*config.RuntimeHandler, error) {
	if handler == "" {
		return nil, errors.New("empty runtime handler")
	}

	snapshot := r.config.RuntimeSnapshot()

	runtimeHandler, ok := snapshot.Runtimes[handler]
	if !ok {
		return nil, fmt.Errorf("failed to find runtime handler %s from runtime list %v",
			handler, snapshot.Runtimes)
	}

	if runtimeHandler.RuntimePath == "" {
		return nil, fmt.Errorf("empty runtime path for runtime handler %s", handler)
	}

	return runtimeHandler, nil
}

func (r *Runtime) getRuntimeHandler(handler string) (*config.RuntimeHandler, error) {
	// Take a single snapshot of the runtime configuration, so that the
	// default runtime and the handler table of this lookup always match,
	// even when a reload publishes a new configuration concurrently.
	snapshot := r.config.RuntimeSnapshot()

	// Define the current runtime handler as the default runtime handler.
	rh := snapshot.RuntimeHandler("")
	if rh == nil {
		return nil, fmt.Errorf("default runtime handler %q not found in runtime list %v",
			snapshot.DefaultRuntime, snapshot.Runtimes)
	}

	// Override the current runtime handler with the runtime handler
	// corresponding to the runtime handler key provided with this
	// specific container.
	if handler != "" {
		runtimeHandler, err := r.ValidateRuntimeHandler(handler)
		if err != nil {
			return nil, err
		}

		rh = runtimeHandler
	}

	return rh, nil
}

// PrivilegedWithoutHostDevices returns a boolean value configured for the
// runtimeHandler indicating if devices on the host are passed/not passed
// to a container running as privileged.
func (r *Runtime) PrivilegedWithoutHostDevices(handler string) (bool, error) {
	rh, err := r.getRuntimeHandler(handler)
	if err != nil {
		return false, err
	}

	return rh.PrivilegedWithoutHostDevices, nil
}

// PlatformRuntimePath returns the runtime path for a given platform.
func (r *Runtime) PlatformRuntimePath(handler, platform string) (string, error) {
	rh, err := r.getRuntimeHandler(handler)
	if err != nil {
		return "", err
	}

	if runtimePath, ok := rh.PlatformRuntimePaths[platform]; ok {
		return runtimePath, nil
	}

	return "", nil
}

// AllowedAnnotations returns the allowed annotations for this runtime.
func (r *Runtime) AllowedAnnotations(handler string) ([]string, error) {
	rh, err := r.getRuntimeHandler(handler)
	if err != nil {
		return []string{}, err
	}

	return rh.AllowedAnnotations, nil
}

// RuntimeType returns the type of runtimeHandler
// This is needed when callers need to do specific work for oci vs vm
// containers, like monitor an oci container's conmon.
func (r *Runtime) RuntimeType(runtimeHandler string) (string, error) {
	rh, err := r.getRuntimeHandler(runtimeHandler)
	if err != nil {
		return "", err
	}

	return rh.RuntimeType, nil
}

// RuntimeTypeFromSnapshot resolves the runtime type and, for an empty
// handler, whether the default runtime of the snapshot is a kata runtime,
// all from a single runtime snapshot. Use it when the runtime type and
// the default runtime must describe the same configuration, like the
// kernel separation detection during sandbox creation, where two separate
// snapshot loads could observe different configurations during a reload.
func (r *Runtime) RuntimeTypeFromSnapshot(handler string) (string, bool, error) {
	snapshot := r.config.RuntimeSnapshot()

	var rh *config.RuntimeHandler
	if handler != "" {
		var ok bool
		rh, ok = snapshot.Runtimes[handler]
		if !ok {
			return "", false, fmt.Errorf(
				"failed to find runtime handler %s from runtime list %v",
				handler, snapshot.Runtimes,
			)
		}

		if rh.RuntimePath == "" {
			return "", false, fmt.Errorf(
				"empty runtime path for runtime handler %s", handler,
			)
		}
	} else {
		rh = snapshot.RuntimeHandler("")
		if rh == nil {
			return "", false, fmt.Errorf(
				"default runtime handler %q not found in runtime list %v",
				snapshot.DefaultRuntime, snapshot.Runtimes,
			)
		}
	}

	return rh.RuntimeType,
		strings.Contains(strings.ToLower(snapshot.DefaultRuntime), "kata"),
		nil
}

// Seccomp returns the seccomp config for the specified handler. Falls back to the runtime seccomp config if not exist.
func (r *Runtime) Seccomp(handler string) (*seccomp.Config, error) {
	rh, err := r.getRuntimeHandler(handler)
	if err != nil {
		return nil, err
	}

	if rh.RuntimeSeccomp() != nil {
		return rh.RuntimeSeccomp(), nil
	}

	return r.config.Seccomp(), nil
}

// Timezone returns the timezone configured inside the container.
func (r *Runtime) Timezone() string {
	return r.config.Timezone
}

// GetContainerMinMemory returns the minimum memory for a container
// for a given runtime handler.
func (r *Runtime) GetContainerMinMemory(runtimeHandler string) (int64, error) {
	rh, err := r.getRuntimeHandler(runtimeHandler)
	if err != nil {
		return int64(0), err
	}
	// We can skip error checking since the value was checked
	// at the time of initializing the runtime handlers features.
	value, _ := units.RAMInBytes( //nolint:errcheck // value validated at init
		rh.ContainerMinMemory,
	)

	return value, nil
}

// RuntimeSupportsIDMap returns whether the runtime of runtimeHandler supports the "runtime features"
// command, and that the output of that command advertises IDMapped mounts as an option.
func (r *Runtime) RuntimeSupportsIDMap(runtimeHandler string) bool {
	rh, err := r.getRuntimeHandler(runtimeHandler)
	if err != nil {
		return false
	}

	return rh.RuntimeSupportsIDMap()
}

// RuntimeSupportsRROMounts returns whether the runtime of runtimeHandler supports
// the "runtime features" command and that the output advertises support for the
// Recursive Read-only (RRO) mount as an option.
func (r *Runtime) RuntimeSupportsRROMounts(runtimeHandler string) bool {
	rh, err := r.getRuntimeHandler(runtimeHandler)
	if err != nil {
		return false
	}

	return rh.RuntimeSupportsRROMounts()
}

// RuntimeDefaultAnnotations returns the default annotations for this runtime handler.
func (r *Runtime) RuntimeDefaultAnnotations(runtimeHandler string) (map[string]string, error) {
	rh, err := r.getRuntimeHandler(runtimeHandler)
	if err != nil {
		return nil, err
	}

	return rh.RuntimeDefaultAnnotations(), nil
}

// RuntimeStreamWebsockets returns the configured websocket streaming option for this handler.
func (r *Runtime) RuntimeStreamWebsockets(runtimeHandler string) (bool, error) {
	rh, err := r.getRuntimeHandler(runtimeHandler)
	if err != nil {
		return false, err
	}

	return rh.RuntimeStreamWebsockets(), nil
}

// RuntimeStreamPortForward returns whether the container monitor of this
// handler serves port forwarding.
func (r *Runtime) RuntimeStreamPortForward(runtimeHandler string) (bool, error) {
	rh, err := r.getRuntimeHandler(runtimeHandler)
	if err != nil {
		return false, err
	}

	return rh.RuntimeStreamPortForward(), nil
}

// newRuntimeImpl creates the runtime implementation of the container. For the
// pod runtime type, a container other than the infra container uses
// sandboxImpl, the implementation of its sandbox. Callers read it with the
// lock held, see lookupRuntimeImpl. Without one, the container gets a
// runtimePodGone, which must not be stored in runtimeImplMap.
func (r *Runtime) newRuntimeImpl(c *Container, sandboxImpl RuntimeImpl) (RuntimeImpl, error) {
	rh, err := r.getRuntimeHandler(c.runtimeHandler)
	if err != nil {
		if !c.Spoofed() || c.runtimeHandler == "" {
			return nil, err
		}

		// The runtime handler of a dropped infra container may have been
		// removed from the configuration since the pod got created. Use the
		// default one, which served all of these pods before CRI-O recorded
		// their runtime handler, so that the pod can still get stopped and
		// removed.
		logrus.Warnf(
			"Using the default runtime handler for the dropped infra container %s: %v",
			c.ID(), err,
		)

		if rh, err = r.getRuntimeHandler(""); err != nil {
			return nil, err
		}
	}

	if rh.RuntimeType == config.RuntimeTypeVM {
		return newRuntimeVM(rh, r.config.ContainerExitsDir), nil
	}

	if rh.RuntimeType == config.RuntimeTypePod {
		return newRuntimePod(r, rh, c, sandboxImpl)
	}

	// If the runtime type is different from "vm", then let's fallback
	// onto the OCI implementation by default.
	return newRuntimeOCI(r, rh), nil
}

// RuntimeImpl returns the runtime implementation for a given container.
func (r *Runtime) RuntimeImpl(c *Container) (RuntimeImpl, error) {
	if impl, ok := r.lookupRuntimeImpl(c.ID()); ok {
		return impl, nil
	}

	r.runtimeImplMapMutex.Lock()
	defer r.runtimeImplMapMutex.Unlock()

	// Another request may have created it meanwhile, a second one would
	// leak its conmon-rs client.
	if impl, ok := r.runtimeImplMap[c.ID()]; ok {
		return impl, nil
	}

	impl, err := r.newRuntimeImpl(c, r.runtimeImplMap[c.Sandbox()])
	if err != nil {
		return nil, err
	}

	if _, gone := impl.(*runtimePodGone); !gone {
		r.runtimeImplMap[c.ID()] = impl
	}

	return impl, nil
}

// lookupRuntimeImpl returns the runtime implementation of the container or
// sandbox with the given ID without creating one. The map gets written
// concurrently, so it must not be read without the lock. It must not be
// called with runtimeImplMapMutex held.
func (r *Runtime) lookupRuntimeImpl(id string) (RuntimeImpl, bool) {
	r.runtimeImplMapMutex.RLock()
	defer r.runtimeImplMapMutex.RUnlock()

	impl, ok := r.runtimeImplMap[id]

	return impl, ok
}

// execRuntimeImpl returns the runtime implementation of the container for an
// exec. When there is none the container was removed while the CRI still had
// it, so it is not running anymore.
func (r *Runtime) execRuntimeImpl(c *Container) (RuntimeImpl, error) {
	impl, ok := r.lookupRuntimeImpl(c.ID())
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrContainerNotRunning, c.ID())
	}

	return impl, nil
}

// streamingRuntimeImpl returns the runtime implementation of the container
// for the exec, attach and port forward requests of the CRI without creating
// one. Creating one would start a conmon-rs server if the pod got removed
// after the request found its container, and nothing would stop that server.
// CRI-O creates the implementation when it creates or restores a container,
// so a missing one means that the container is gone or going away. It fails
// with errors.ErrUnsupported then, like a runtime which does not serve the
// request, and CRI-O's streaming server handles it.
func (r *Runtime) streamingRuntimeImpl(c *Container) (RuntimeImpl, error) {
	impl, ok := r.lookupRuntimeImpl(c.ID())
	if !ok {
		return nil, fmt.Errorf(
			"no runtime implementation for container %s: %w", c.ID(), errors.ErrUnsupported,
		)
	}

	return impl, nil
}

// CreateContainer creates a container.
func (r *Runtime) CreateContainer(
	ctx context.Context,
	c *Container,
	cgroupParent string,
	restore bool,
) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	sandboxImpl, _ := r.lookupRuntimeImpl(c.Sandbox())

	// Instantiate a new runtime implementation for this new container
	impl, err := r.newRuntimeImpl(c, sandboxImpl)
	if err != nil {
		return err
	}

	// Assign this runtime implementation to the current container
	impl, err = r.addRuntimeImpl(ctx, c, impl, sandboxImpl)
	if err != nil {
		return err
	}

	return impl.CreateContainer(ctx, c, cgroupParent, restore)
}

// addRuntimeImpl stores impl, which newRuntimeImpl created with sandboxImpl,
// as the runtime implementation of the new container c and returns the one
// to create the container with.
func (r *Runtime) addRuntimeImpl(
	ctx context.Context,
	c *Container,
	impl, sandboxImpl RuntimeImpl,
) (RuntimeImpl, error) {
	if _, gone := impl.(*runtimePodGone); gone {
		return nil, errPodGone(c)
	}

	r.runtimeImplMapMutex.Lock()
	defer r.runtimeImplMapMutex.Unlock()

	// The container shares the implementation of its pod, which got removed
	// after lookupRuntimeImpl read it, so its client may be closed.
	if sandboxImpl != nil && impl == sandboxImpl && r.runtimeImplMap[c.Sandbox()] != sandboxImpl {
		return nil, errPodGone(c)
	}

	// A concurrent lookup may have created one meanwhile, which other
	// requests may use already, so it stays. The new runtimePod of an infra
	// container has a client of its own, which only gets closed: the
	// conmon-rs server belongs to the pod. This assumes that both clients
	// connected to the same server, two concurrent conmonClient.New calls
	// for one pod may start two, but nothing looks up an infra container
	// while CreateContainer creates it.
	if existing, ok := r.runtimeImplMap[c.ID()]; ok {
		if pod, ok := impl.(*runtimePod); ok && c.IsInfra() {
			if err := pod.client.Close(); err != nil {
				log.Warnf(ctx, "Unable to close conmon-rs client: %v", err)
			}
		}

		return existing, nil
	}

	r.runtimeImplMap[c.ID()] = impl

	return impl, nil
}

// StartContainer starts a container.
func (r *Runtime) StartContainer(ctx context.Context, c *Container) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.StartContainer(ctx, c)
}

// ExecContainer prepares a streaming endpoint to execute a command in the container.
func (r *Runtime) ExecContainer(
	ctx context.Context,
	c *Container,
	cmd []string,
	stdin io.Reader,
	stdout, stderr io.WriteCloser,
	tty bool,
	resizeChan <-chan remotecommand.TerminalSize,
) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.execRuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.ExecContainer(ctx, c, cmd, stdin, stdout, stderr, tty, resizeChan)
}

// ExecSyncContainer execs a command in a container and returns it's stdout, stderr and return code.
func (r *Runtime) ExecSyncContainer(
	ctx context.Context,
	c *Container,
	command []string,
	timeout int64,
) (*types.ExecSyncResponse, error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.execRuntimeImpl(c)
	if err != nil {
		return nil, err
	}

	return impl.ExecSyncContainer(ctx, c, command, timeout)
}

// UpdateContainer updates container resources.
func (r *Runtime) UpdateContainer(
	ctx context.Context,
	c *Container,
	res *rspec.LinuxResources,
) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.UpdateContainer(ctx, c, res)
}

// StopContainer stops a container. Timeout is given in seconds.
func (r *Runtime) StopContainer(ctx context.Context, c *Container, timeout int64) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.StopContainer(ctx, c, timeout)
}

// DeleteContainer deletes a container.
func (r *Runtime) DeleteContainer(ctx context.Context, c *Container) (err error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, ok := r.lookupRuntimeImpl(c.ID())

	if !ok {
		sandboxImpl, _ := r.lookupRuntimeImpl(c.Sandbox())
		if impl, err = r.newRuntimeImpl(c, sandboxImpl); err != nil {
			return err
		}
	} else {
		defer func() {
			if err == nil {
				r.runtimeImplMapMutex.Lock()
				delete(r.runtimeImplMap, c.ID())
				r.runtimeImplMapMutex.Unlock()
			}
		}()
	}

	return impl.DeleteContainer(ctx, c)
}

// UpdateContainerStatus refreshes the status of the container.
func (r *Runtime) UpdateContainerStatus(ctx context.Context, c *Container) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.UpdateContainerStatus(ctx, c)
}

// PauseContainer pauses a container.
func (r *Runtime) PauseContainer(ctx context.Context, c *Container) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.PauseContainer(ctx, c)
}

// UnpauseContainer unpauses a container.
func (r *Runtime) UnpauseContainer(ctx context.Context, c *Container) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.UnpauseContainer(ctx, c)
}

// ContainerStats provides statistics of a container.
func (r *Runtime) ContainerStats(
	ctx context.Context,
	c *Container,
	cgroup string,
) (*stats.CgroupStats, error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return nil, err
	}

	cgroupStats, err := impl.CgroupStats(ctx, c, cgroup)
	if err != nil {
		return nil, err
	}

	if cgroupStats == nil {
		return nil, fmt.Errorf("no cgroup stats available for container %s", c.ID())
	}

	return cgroupStats, nil
}

// DiskStats provides disk statistics for a container.
func (r *Runtime) DiskStats(
	ctx context.Context,
	c *Container,
	cgroup string,
) (*stats.DiskStats, error) {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return nil, err
	}

	return impl.DiskStats(ctx, c, cgroup)
}

// AttachContainer attaches IO to a running container.
func (r *Runtime) AttachContainer(
	ctx context.Context,
	c *Container,
	inputStream io.Reader,
	outputStream, errorStream io.WriteCloser,
	tty bool,
	resizeChan <-chan remotecommand.TerminalSize,
) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.AttachContainer(ctx, c, inputStream, outputStream, errorStream, tty, resizeChan)
}

// PortForwardContainer forwards the specified port provides statistics of a container.
func (r *Runtime) PortForwardContainer(
	ctx context.Context,
	c *Container,
	netNsPath string,
	port int32,
	stream io.ReadWriteCloser,
) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.PortForwardContainer(ctx, c, netNsPath, port, stream)
}

// ReopenContainerLog reopens the log file of a container.
func (r *Runtime) ReopenContainerLog(ctx context.Context, c *Container) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.ReopenContainerLog(ctx, c)
}

// ExecSyncError wraps command's streams, exit code and error on ExecSync error.
type ExecSyncError struct {
	Stdout   bytes.Buffer
	Stderr   bytes.Buffer
	ExitCode int32
	Err      error
}

func (e *ExecSyncError) Error() string {
	return fmt.Sprintf(
		"command error: %+v, stdout: %s, stderr: %s, exit code %d",
		e.Err,
		e.Stdout.Bytes(),
		e.Stderr.Bytes(),
		e.ExitCode,
	)
}

// CheckpointContainer checkpoints a container.
func (r *Runtime) CheckpointContainer(
	ctx context.Context,
	c *Container,
	specgen *rspec.Spec,
	leaveRunning bool,
) error {
	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.CheckpointContainer(ctx, c, specgen, leaveRunning)
}

// RestoreContainer restores a container.
func (r *Runtime) RestoreContainer(
	ctx context.Context,
	c *Container,
	cgroupParent, mountLabel string,
) error {
	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.RestoreContainer(ctx, c, cgroupParent, mountLabel)
}

func (r *Runtime) IsContainerAlive(ctx context.Context, c *Container) (bool, error) {
	impl, ok := r.lookupRuntimeImpl(c.ID())
	if !ok {
		return false, fmt.Errorf("no runtime implementation for container %s", c.ID())
	}

	return impl.IsContainerAlive(ctx, c)
}

func (r *Runtime) ProbeMonitor(ctx context.Context, c *Container) error {
	impl, err := r.RuntimeImpl(c)
	if err != nil {
		return err
	}

	return impl.ProbeMonitor(ctx, c)
}

func (r *Runtime) ServeExecContainer(
	ctx context.Context,
	c *Container,
	cmd []string,
	tty, stdin, stdout, stderr bool,
) (string, error) {
	impl, err := r.streamingRuntimeImpl(c)
	if err != nil {
		return "", err
	}

	return impl.ServeExecContainer(ctx, c, cmd, tty, stdin, stdout, stderr)
}

func (r *Runtime) ServeAttachContainer(
	ctx context.Context,
	c *Container,
	stdin, stdout, stderr bool,
) (string, error) {
	impl, err := r.streamingRuntimeImpl(c)
	if err != nil {
		return "", err
	}

	return impl.ServeAttachContainer(ctx, c, stdin, stdout, stderr)
}

func (r *Runtime) ServePortForwardContainer(
	ctx context.Context,
	c *Container,
	netNsPath string,
) (string, error) {
	impl, err := r.streamingRuntimeImpl(c)
	if err != nil {
		return "", err
	}

	return impl.ServePortForwardContainer(ctx, c, netNsPath)
}

// maxTimeoutSeconds is the largest timeout in seconds which a duration holds,
// around 292 years.
const maxTimeoutSeconds = int64(math.MaxInt64 / time.Second)

// timeoutFromSeconds returns the duration of a timeout which a CRI request
// gives in seconds. A timeout beyond the largest duration gets that one
// instead of overflowing into a negative duration, which would end the wait
// right away. A negative timeout stays negative the same way, so that it
// cannot overflow into a valid one.
func timeoutFromSeconds(seconds int64) time.Duration {
	seconds = max(min(seconds, maxTimeoutSeconds), -maxTimeoutSeconds)

	return time.Duration(seconds) * time.Second
}
