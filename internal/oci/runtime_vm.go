package oci

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/containerd/containerd/api/runtime/task/v2"
	containerdTypes "github.com/containerd/containerd/api/types"
	tasktypes "github.com/containerd/containerd/api/types/task"
	ctrio "github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/namespaces"
	cio "github.com/containerd/containerd/pkg/cri/io"
	cioutil "github.com/containerd/containerd/pkg/ioutil"
	runtimeoptions "github.com/containerd/containerd/pkg/runtimeoptions/v1"
	"github.com/containerd/containerd/protobuf"
	client "github.com/containerd/containerd/runtime/v2/shim"
	"github.com/containerd/fifo"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl"
	conmonconfig "github.com/containers/conmon/runner/config"
	katavolume "github.com/kata-containers/kata-containers/src/runtime/virtcontainers/types"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	anypb "google.golang.org/protobuf/types/known/anypb"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/cri-streaming/pkg/streaming/remotecommand"
	utilexec "k8s.io/utils/exec"

	"github.com/cri-o/cri-o/internal/annotations"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/pkg/config"
	"github.com/cri-o/cri-o/server/metrics"
	"github.com/cri-o/cri-o/utils"
	"github.com/cri-o/cri-o/utils/errdefs"
)

// runtimeVM is the Runtime interface implementation that is more appropriate
// for VM based container runtimes.
type runtimeVM struct {
	sync.Mutex

	path       string
	fifoDir    string
	configPath string
	exitsPath  string
	pullImage  bool
	ctx        context.Context
	client     *ttrpc.Client
	task       task.TaskService
	handler    *config.RuntimeHandler

	ctrs map[string]containerInfo

	// This runtime serves a single container, so only one shim cleanup can be
	// in flight and only this container can be deleted.
	shimCleanup     *shimCleanupAttempt
	shimUnreachable bool
	deleting        bool

	// statsInFlight is set while a stats RPC to the shim has not returned,
	// which can outlast its context if writing the request blocks.
	statsInFlight atomic.Bool
}

// shimCleanupAttempt tracks a cleanup after a dead shim, so that concurrent
// callers can wait for it and share its result.
type shimCleanupAttempt struct {
	done chan struct{}
	err  error
}

type containerInfo struct {
	cio *cio.ContainerIO
}

const (
	KataVirtualVolumeOptionName = "io.katacontainers.volume"
)

const (
	execError   = -1
	execTimeout = -2

	// vmLivenessTimeout bounds the shim liveness check before an exec.
	vmLivenessTimeout = 10 * time.Second

	// shimRPCTimeout bounds shim RPCs issued for a request, so that a shim
	// which is connected but does not answer cannot hold the request open.
	shimRPCTimeout = 30 * time.Second
)

// shimStatsTimeout bounds the stats RPC. The stats server lock is held during
// it, so a slow shim must only cost its own sample and not stall the stats
// collection of the whole node. It is a variable for the tests.
var shimStatsTimeout = 5 * time.Second

// errShimClosed reports that the connection to the runtime shim was closed.
// This can be deliberate (a deletion) or evidence that the shim is gone, so
// callers must check for a deletion before treating it as a dead shim.
var errShimClosed = errors.New("runtime shim connection closed")

// errShimNotConnected reports that there is no connection to the runtime shim
// yet.
var errShimNotConnected = errors.New("runtime shim is not connected")

// shimRPCError converts an error returned by a shim RPC. Cancellation and
// deadline errors keep their identity, which errdefs.FromGRPC would lose by
// mapping them to ErrUnknown: a timeout must not look like an unknown failure,
// and callers have to be able to tell it apart from a dead shim.
func shimRPCError(err error) error {
	if err == nil {
		return nil
	}

	// ttrpc returns the call context's error unchanged when it expires.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	// Errors coming back from the shim itself are gRPC statuses.
	switch grpcstatus.Code(err) {
	case codes.Canceled:
		return fmt.Errorf("%s: %w", grpcstatus.Convert(err).Message(), context.Canceled)
	case codes.DeadlineExceeded:
		return fmt.Errorf("%s: %w", grpcstatus.Convert(err).Message(), context.DeadlineExceeded)
	}

	return errdefs.FromGRPC(err)
}

// shimRPCContext bounds a shim RPC with a timeout. The namespace is kept,
// because the runtime's own context carries it.
func shimRPCContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(namespaces.WithNamespace(ctx, namespaces.Default), shimRPCTimeout)
}

// shimStatsContext bounds a shim stats RPC, like shimRPCContext but with the
// shorter shimStatsTimeout.
func shimStatsContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(namespaces.WithNamespace(ctx, namespaces.Default), shimStatsTimeout)
}

// taskService returns the client of the shim task service. It is written
// under the runtime lock, and not every caller holds the container's opLock,
// so read it under the runtime lock too. It is nil until the shim is
// connected, for example after a restart before the status update ran.
func (r *runtimeVM) taskService(ctrID string) (task.TaskService, error) {
	r.Lock()
	defer r.Unlock()

	if r.task == nil {
		return nil, fmt.Errorf("%w: container %s", errShimNotConnected, ctrID)
	}

	return r.task, nil
}

// shimCleanupContext bounds a shim operation which has to survive a failed
// request, so it is a shimRPCContext detached from the caller's cancellation.
func shimCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return shimRPCContext(context.WithoutCancel(ctx))
}

// newRuntimeVM creates a new runtimeVM instance.
func newRuntimeVM(handler *config.RuntimeHandler, exitsPath string) RuntimeImpl {
	logrus.Debug("oci.newRuntimeVM() start")
	defer logrus.Debug("oci.newRuntimeVM() end")

	// FIXME: We need to register those types for now, but this should be
	// defined as a specific package that would be shared both by CRI-O and
	// containerd. This would allow shim implementation to import a single
	// package to do the proper registration.
	const prefix = "types.containerd.io"
	// register TypeUrls for commonly marshaled external types
	major := strconv.Itoa(rspec.VersionMajor)
	typeurl.Register(&rspec.Spec{}, prefix, "opencontainers/runtime-spec", major, "Spec")
	typeurl.Register(&rspec.Process{}, prefix, "opencontainers/runtime-spec", major, "Process")
	typeurl.Register(
		&rspec.LinuxResources{},
		prefix,
		"opencontainers/runtime-spec",
		major,
		"LinuxResources",
	)
	typeurl.Register(
		&rspec.WindowsResources{},
		prefix,
		"opencontainers/runtime-spec",
		major,
		"WindowsResources",
	)

	return &runtimeVM{
		path:       handler.RuntimePath,
		configPath: handler.RuntimeConfigPath,
		exitsPath:  exitsPath,
		pullImage:  handler.RuntimePullImage,
		fifoDir:    filepath.Join(handler.RuntimeRoot, "crio", "fifo"),
		ctx:        context.Background(),
		handler:    handler,
		ctrs:       make(map[string]containerInfo),
	}
}

// getFIFOPath returns the FIFO path for the container.
func (r *runtimeVM) getFIFOPath() string {
	return filepath.Join(r.handler.RuntimeRoot, "crio", "fifo")
}

func addVolumeMountsToCreateRequest(
	ctx context.Context,
	request *task.CreateTaskRequest,
	c *Container,
) error {
	// To make the kata agent pull the image{"volume_type":"image_guest_pull","source":"quay.io/kata-containers/confidential-containers:unsigned","fs_type":"overlayfs","image_pull":{"metadata":{}}}
	someNameOfTheImageSource := c.Spec().Annotations[annotations.SomeNameOfTheImage]
	log.Infof(ctx, "Adding mount info to pull image %s", someNameOfTheImageSource)

	volume := &katavolume.KataVirtualVolume{
		VolumeType: katavolume.KataVirtualVolumeImageGuestPullType,
		Source:     someNameOfTheImageSource,
		FSType:     "overlay_fs",
		ImagePull:  &katavolume.ImagePullVolume{Metadata: c.Spec().Annotations},
	}
	if !volume.IsValid() {
		return fmt.Errorf("got invalid kata volume, %v", volume)
	}

	info, err := EncodeKataVirtualVolumeToBase64(ctx, volume)
	if err != nil {
		return fmt.Errorf("failed to encode Kata Volume info %v: %w", volume, err)
	}

	log.Infof(ctx, "CoCo : Mount volume information: %v (encoded: %v)", volume, info)

	opt := fmt.Sprintf("%s=%s", KataVirtualVolumeOptionName, info)

	request.Rootfs = append(request.Rootfs, &containerdTypes.Mount{
		// we don't actually use nydus, but this string is what makes the kata
		// shim check for the extended options and ignore the mount, passing the
		// information to the kata agent instead.
		Type:    "fuse.nydus-overlayfs",
		Options: []string{opt},
	})

	return nil
}

// CreateContainer creates a container.
func (r *runtimeVM) CreateContainer(
	ctx context.Context,
	c *Container,
	cgroupParent string,
	restore bool,
) (retErr error) {
	log.Debugf(ctx, "RuntimeVM.CreateContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.CreateContainer() end")

	// This runtime will not drop the infra container, so we don't expect
	// to run into this. But if the default runtimeHandler is kata, we might end
	// here for a spoofed container, which is always set with the default handler.
	// This test guards against it.
	if c.Spoofed() {
		return nil
	}

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	// Get the container create timeout for this runtime handler
	timeout := time.Duration(r.handler.ContainerCreateTimeout) * time.Second

	// Lets ensure we're able to properly get construct the Options
	// that we'll pass to the ContainerCreateTask, as admins can set
	// the runtime_config_path to an arbitrary location.  Also, lets
	// fail early if something goes wrong.
	var opts *anypb.Any = nil

	if r.handler.RuntimeConfigPath != "" {
		runtimeOptions := &runtimeoptions.Options{
			ConfigPath: r.handler.RuntimeConfigPath,
		}

		marshaledOtps, err := typeurl.MarshalAny(runtimeOptions)
		if err != nil {
			return err
		}

		opts = protobuf.FromAny(marshaledOtps)
	}

	// First thing, we need to start the runtime daemon
	if err := r.startRuntimeDaemon(ctx, c); err != nil {
		return err
	}

	containerIO, err := r.createContainerIO(
		ctx,
		c,
		cio.WithNewFIFOs(r.getFIFOPath(), c.terminal, c.stdin),
	)
	if err != nil {
		return err
	}

	defer func() {
		if retErr != nil {
			log.Warnf(ctx, "Cleaning up container %s: %v", c.ID(), retErr)

			if cleanupErr := r.deleteContainer(ctx, c, true); cleanupErr != nil {
				log.Infof(ctx, "DeleteContainer failed for container %s: %v", c.ID(), cleanupErr)
			}

			if err := os.Remove(c.logPath); err != nil {
				log.Warnf(
					ctx,
					"Failed to remove log path %s after failing to create container: %v",
					c.logPath,
					err,
				)
			}
		}
	}()

	// We can now create the container, interacting with the server
	request := &task.CreateTaskRequest{
		ID:       c.ID(),
		Bundle:   c.BundlePath(),
		Stdin:    containerIO.Config().Stdin,
		Stdout:   containerIO.Config().Stdout,
		Stderr:   containerIO.Config().Stderr,
		Terminal: containerIO.Config().Terminal,
		Options:  opts,
	}

	if r.handler.RuntimePullImage {
		err := addVolumeMountsToCreateRequest(ctx, request, c)
		if err != nil {
			log.Warnf(
				ctx,
				"Failed to add KataVirtualVolume information to CreateContainer: %v",
				err,
			)
		}
	}

	// Use buffered channel to allow goroutine to complete asynchronously without blocking
	createdCh := make(chan error, 1)

	taskService, err := r.taskService(c.ID())
	if err != nil {
		return err
	}

	// Create a context with timeout for the task creation
	taskCtx, taskCancel := context.WithTimeout(ctx, timeout)
	defer taskCancel()

	go func() {
		// Create the container
		if resp, err := taskService.Create(taskCtx, request); err != nil {
			createdCh <- errdefs.FromGRPC(err)
		} else if err := c.state.SetInitPid(int(resp.GetPid())); err != nil {
			createdCh <- err
		}

		close(createdCh)
	}()

	select {
	case err = <-createdCh:
		if err != nil {
			return fmt.Errorf("CreateContainer failed: %w", err)
		}
	case <-taskCtx.Done():
		// The cleanup has to survive the request which just timed out.
		cleanupCtx, cleanupCancel := shimCleanupContext(ctx)
		if err := r.remove(cleanupCtx, c.ID(), ""); err != nil {
			log.Warnf(
				ctx,
				"Failed to cleanup container %s after timeout (%v): %v",
				c.ID(),
				timeout,
				err,
			)
		}

		cleanupCancel()

		return fmt.Errorf("Container creation timeout (%v)", timeout)
	}

	return nil
}

// ParseShimAddress extracts the shim's ttrpc address from its "start" stdout
// output. It mirrors containerd's own parseStartResponse:
// https://github.com/containerd/containerd/blob/v1.7.31/runtime/v2/shim.go#L211
//
// Modern shims (the containerd v2 shim API, including gVisor's
// containerd-shim-runsc-v1) emit a JSON BootstrapParams object; legacy shims
// emit just the address string. If the output does not unmarshal into a
// versioned (>= 2) BootstrapParams object, it is treated as a raw address.
func ParseShimAddress(out []byte) (string, error) {
	var params client.BootstrapParams
	if err := json.Unmarshal(out, &params); err != nil || params.Version < 2 {
		// Legacy shim: the raw output is the ttrpc address.
		return strings.TrimSpace(string(out)), nil
	}

	if params.Version > 2 {
		return "", fmt.Errorf(
			"unsupported shim version (%d): %w",
			params.Version,
			errdefs.ErrNotImplemented,
		)
	}

	return params.Address, nil
}

func (r *runtimeVM) startRuntimeDaemon(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.startRuntimeDaemon() start")
	defer log.Debugf(ctx, "RuntimeVM.startRuntimeDaemon() end")

	// Prepare the command to run
	args := shimArgs(c.ID(), "start", logrus.IsLevelEnabled(logrus.DebugLevel))

	r.ctx = namespaces.WithNamespace(r.ctx, namespaces.Default)

	// Prepare the command to exec
	cmd, err := r.newShimCommand(r.ctx, c, args)
	if err != nil {
		return err
	}

	// Create the log file expected by shim-v2 API
	f, err := fifo.OpenFifo(r.ctx, filepath.Join(c.BundlePath(), "log"),
		unix.O_RDONLY|unix.O_CREAT|unix.O_NONBLOCK, 0o700)
	if err != nil {
		return err
	}

	// Open the log pipe and block until the writer is ready. This
	// helps with synchronization of the shim. Copy the shim's logs
	// to CRI-O's output.
	go func() {
		defer f.Close()

		if _, err := io.Copy(os.Stderr, f); err != nil {
			log.Errorf(ctx, "Copy shim log: %v", err)
		}
	}()

	// Capture stderr separately so that anything the shim writes
	// there cannot corrupt the BootstrapParams JSON (or raw address)
	// it emits on stdout, which we can parse below.
	var stderr bytes.Buffer

	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%s: %w", stderr.String(), err)
	}

	address, err := ParseShimAddress(out)
	if err != nil {
		return fmt.Errorf("parsing shim address: %w", err)
	}

	// Now the RPC server is running, let's connect to it
	conn, err := client.Connect(address, client.AnonDialer)
	if err != nil {
		return err
	}

	options := ttrpc.WithOnClose(func() { conn.Close() })
	cl := ttrpc.NewClient(conn, options)

	// Update the runtime structure. CgroupStats reads the task without
	// opLock, so write it under the runtime lock.
	r.Lock()
	r.client = cl
	r.task = task.NewTaskClient(cl)
	r.Unlock()

	return nil
}

// StartContainer starts a container.
func (r *runtimeVM) StartContainer(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.StartContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.StartContainer() end")

	if c.Spoofed() {
		return nil
	}

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	if err := r.start(c.ID(), ""); err != nil {
		return err
	}

	c.state.Started = time.Now()

	// Spawn a goroutine waiting for the container to terminate. Once it
	// happens, the container status is retrieved to be updated.
	go func() {
		resp, err := r.wait(c.ID(), "")
		// A closed connection means the shim is gone.
		shimGone := errors.Is(err, errShimClosed)
		if err != nil && !shimGone {
			log.Warnf(ctx, "Wait for %s returned: %v", c.ID(), err)

			return
		}

		// Check for deletion and publish the exit marker in the same critical
		// section, so that a deletion either finishes before the marker is
		// written or is seen here. Otherwise the marker outlives the container,
		// because handleExit ignores it when the container is already gone.
		c.opLock.Lock()
		if shimGone && r.isDeleting() {
			// The connection was closed by deletion, not by the shim.
			c.opLock.Unlock()

			return
		}

		if shimGone {
			// Nothing else will record the exit of a container whose shim died.
			r.markStoppedByDeadShim(c)
		} else {
			// The wait already confirmed the exit. Record it before the status
			// refresh below: the refresh can time out, for example while a
			// sibling create holds the shim's lock, and CRI must not keep
			// reporting the exited container as running.
			c.state.Status = ContainerStateStopped
			exitCode := int32(resp.GetExitStatus())
			c.state.ExitCode = &exitCode

			if exitedAt := resp.GetExitedAt(); exitedAt != nil {
				c.state.Finished = exitedAt.AsTime()
			} else {
				c.state.Finished = time.Now()
			}
		}

		// create a file on the exitsDir so that cri-o server can detect it
		path := filepath.Join(r.exitsPath+"/", c.ID())
		if fileErr := os.WriteFile(path, []byte("Exited"), 0o644); fileErr != nil {
			log.Warnf(ctx, "Unable to write exit file %v", fileErr)
		}
		c.opLock.Unlock()

		if shimGone {
			// Release what the dead shim left behind. Nothing retries it from
			// here, so a failure is only logged.
			if err := r.cleanupAfterDeadShim(ctx, c); err != nil {
				log.Warnf(ctx, "Clean up after dead shim for container %s: %v", c.ID(), err)
			}

			return
		}

		// The start request is over once the container runs, so its context must
		// not bound the status refresh which follows the exit.
		if err1 := r.updateContainerStatus(context.WithoutCancel(ctx), c); err1 != nil {
			log.Warnf(ctx, "Error updating container status %v", err1)
		}
	}()

	return nil
}

// ExecContainer prepares a streaming endpoint to execute a command in the container.
func (r *runtimeVM) ExecContainer(
	ctx context.Context,
	c *Container,
	cmd []string,
	stdin io.Reader,
	stdout, stderr io.WriteCloser,
	tty bool,
	resizeChan <-chan remotecommand.TerminalSize,
) error {
	log.Debugf(ctx, "RuntimeVM.ExecContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.ExecContainer() end")

	exitCode, err := r.execContainerCommon(ctx, c, cmd, 0, stdin, stdout, stderr, tty, resizeChan)
	if err != nil {
		return err
	}

	if exitCode != 0 {
		return &utilexec.CodeExitError{
			Err:  fmt.Errorf("executing command %v, exit code %d", cmd, exitCode),
			Code: int(exitCode),
		}
	}

	return nil
}

// writeCloserWrapper represents a WriteCloser whose closer operation is noop.
type writeCloserWrapper struct {
	Writer io.Writer
}

func (w *writeCloserWrapper) Write(buf []byte) (int, error) {
	return w.Writer.Write(buf)
}

func (w *writeCloserWrapper) Close() error {
	return nil
}

// ExecSyncContainer execs a command in a container and returns it's stdout, stderr and return code.
func (r *runtimeVM) ExecSyncContainer(
	ctx context.Context,
	c *Container,
	command []string,
	timeout int64,
) (*types.ExecSyncResponse, error) {
	log.Debugf(ctx, "RuntimeVM.ExecSyncContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.ExecSyncContainer() end")

	var stdoutBuf, stderrBuf bytes.Buffer

	stdout := &writeCloserWrapper{limitWriter(&stdoutBuf, maxExecSyncSize)}
	stderr := &writeCloserWrapper{limitWriter(&stderrBuf, maxExecSyncSize)}

	exitCode, err := r.execContainerCommon(
		ctx,
		c,
		command,
		timeout,
		nil,
		stdout,
		stderr,
		c.terminal,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("ExecSyncContainer failed: %w", err)
	}

	// if the execution stopped because of the timeout, report it as such
	if exitCode == execTimeout {
		return &types.ExecSyncResponse{
			Stderr:   []byte(conmonconfig.TimedOutMessage),
			ExitCode: -1,
		}, nil
	}

	return &types.ExecSyncResponse{
		Stdout:   stdoutBuf.Bytes(),
		Stderr:   stderrBuf.Bytes(),
		ExitCode: exitCode,
	}, nil
}

// limitWriter is a copy of the standard library ioutils.LimitReader,
// applied to the writer interface.
// limitWriter returns a Writer that writes to w
// but stops with EOF after n bytes.
// The underlying implementation is a *LimitedWriter.
func limitWriter(w io.Writer, n int64) io.Writer { return &limitedWriter{w, n} }

// A limitedWriter writes to W but limits the amount of
// data returned to just N bytes. Each call to Write
// updates N to reflect the new amount remaining.
// Write returns EOF when N <= 0 or when the underlying W returns EOF.
type limitedWriter struct {
	W io.Writer // underlying writer
	N int64     // max bytes remaining
}

func (l *limitedWriter) Write(p []byte) (n int, err error) {
	if l.N <= 0 {
		return 0, io.ErrShortWrite
	}

	truncated := false

	if int64(len(p)) > l.N {
		p = p[0:l.N]
		truncated = true
	}

	n, err = l.W.Write(p)
	l.N -= int64(n)

	if err == nil && truncated {
		err = io.ErrShortWrite
	}

	return n, err
}

func (r *runtimeVM) execContainerCommon(
	ctx context.Context,
	c *Container,
	cmd []string,
	timeout int64,
	stdin io.Reader,
	stdout, stderr io.WriteCloser,
	tty bool,
	resizeChan <-chan remotecommand.TerminalSize,
) (exitCode int32, retErr error) {
	log.Debugf(ctx, "RuntimeVM.execContainerCommon() start")
	defer log.Debugf(ctx, "RuntimeVM.execContainerCommon() end")

	alive, err := r.IsContainerAlive(ctx, c)
	if err != nil {
		return execError, &ErrContainerStateUnknown{Err: err}
	}

	if !alive {
		return execError, fmt.Errorf("%w: %s", ErrContainerNotRunning, c.ID())
	}

	// Cancel the context before returning to ensure goroutines are stopped.
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()

	// Generate a unique execID
	execID, err := utils.GenerateID()
	if err != nil {
		return execError, fmt.Errorf("exec container: %w", err)
	}

	// Create IO fifos
	execIO, err := cio.NewExecIO(c.ID(), r.getFIFOPath(), tty, stdin != nil)
	if err != nil {
		return execError, errdefs.FromGRPC(err)
	}
	defer execIO.Close()

	// chan to notify that can call runtime's CloseIO API
	closeIOChan := make(chan bool)

	defer func() {
		if closeIOChan != nil {
			close(closeIOChan)
		}
	}()

	execIO.Attach(cio.AttachOptions{
		Stdin:     stdin,
		Stdout:    stdout,
		Stderr:    stderr,
		Tty:       tty,
		StdinOnce: true,
		CloseStdin: func() error {
			if closeIOChan != nil {
				<-closeIOChan
			}

			return r.closeIO(c.ID(), execID)
		},
	})

	// It's important to make a spec copy here to not overwrite the initial
	// process spec
	pSpec := *c.Spec().Process
	pSpec.Args = cmd

	anyType, err := typeurl.MarshalAny(&pSpec)
	if err != nil {
		return execError, errdefs.FromGRPC(err)
	}

	request := &task.ExecProcessRequest{
		ID:       c.ID(),
		ExecID:   execID,
		Stdin:    execIO.Config().Stdin,
		Stdout:   execIO.Config().Stdout,
		Stderr:   execIO.Config().Stderr,
		Terminal: execIO.Config().Terminal,
		Spec:     protobuf.FromAny(anyType),
	}

	taskService, err := r.taskService(c.ID())
	if err != nil {
		return execError, err
	}

	// Create the "exec" process
	if _, err = taskService.Exec(r.ctx, request); err != nil {
		return execError, errdefs.FromGRPC(err)
	}

	defer func() {
		if retErr != nil {
			// The cleanup has to survive the failed request.
			cleanupCtx, cleanupCancel := shimCleanupContext(ctx)
			if err := r.remove(cleanupCtx, c.ID(), execID); err != nil {
				log.Debugf(ctx, "Unable to remove container %s: %v", c.ID(), err)
			}

			cleanupCancel()
		}
	}()

	// Start the process
	if err := r.start(c.ID(), execID); err != nil {
		return execError, err
	}

	// close closeIOChan to notify execIO exec has started.
	close(closeIOChan)
	closeIOChan = nil

	// Initialize terminal resizing if necessary
	if resizeChan != nil {
		utils.HandleResizing(resizeChan, func(size remotecommand.TerminalSize) {
			log.Debugf(ctx, "Got a resize event: %+v", size)

			if err := r.resizePty(c.ID(), execID, size); err != nil {
				log.Warnf(ctx, "Failed to resize terminal: %v", err)
			}
		})
	}

	timeoutDuration := timeoutFromSeconds(timeout)

	var timeoutCh <-chan time.Time
	if timeoutDuration == 0 {
		// Do not set timeout if it's 0
		timeoutCh = make(chan time.Time)
	} else {
		timeoutCh = time.After(timeoutDuration)
	}

	execCh := make(chan error)

	go func() {
		// Wait for the process to terminate
		resp, waitErr := r.wait(c.ID(), execID)
		if waitErr != nil {
			execCh <- waitErr

			close(execCh)

			return
		}

		exitCode = int32(resp.GetExitStatus())

		close(execCh)
	}()

	select {
	case err = <-execCh:
		if err != nil {
			if killErr := r.kill(ctx, c.ID(), execID, syscall.SIGKILL); killErr != nil {
				return execError, killErr
			}

			return execError, err
		}
	case <-timeoutCh:
		if killErr := r.kill(ctx, c.ID(), execID, syscall.SIGKILL); killErr != nil {
			return execError, killErr
		}

		if execErr := <-execCh; execErr != nil {
			log.Debugf(
				ctx,
				"Unable to wait for exec process %s in container %s after timeout: %v",
				execID,
				c.ID(),
				execErr,
			)
		}

		// do not make an error for timeout: report it with a specific error code
		return execTimeout, nil
	}

	if err == nil {
		// Delete the process. The cleanup has to survive a canceled request.
		cleanupCtx, cleanupCancel := shimCleanupContext(ctx)
		if err := r.remove(cleanupCtx, c.ID(), execID); err != nil {
			log.Debugf(ctx, "Unable to remove container %s: %v", c.ID(), err)
		}

		cleanupCancel()
	}

	return exitCode, err
}

// UpdateContainer updates container resources.
func (r *runtimeVM) UpdateContainer(
	ctx context.Context,
	c *Container,
	res *rspec.LinuxResources,
) error {
	log.Debugf(ctx, "RuntimeVM.UpdateContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.UpdateContainer() end")

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	taskService, err := r.taskService(c.ID())
	if err != nil {
		return err
	}

	// Convert resources into protobuf Any type
	anyType, err := typeurl.MarshalAny(res)
	if err != nil {
		return err
	}

	if _, err := taskService.Update(r.ctx, &task.UpdateTaskRequest{
		ID:        c.ID(),
		Resources: protobuf.FromAny(anyType),
	}); err != nil {
		return errdefs.FromGRPC(err)
	}

	return nil
}

// StopContainer stops a container. Timeout is given in seconds.
func (r *runtimeVM) StopContainer(ctx context.Context, c *Container, timeout int64) error {
	log.Debugf(ctx, "RuntimeVM.StopContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.StopContainer() end")

	if c.Spoofed() {
		c.state.Status = ContainerStateStopped
		c.state.Finished = time.Now()

		return nil
	}

	if err := r.shouldBeStopped(ctx, c); err != nil {
		if errors.Is(err, ErrContainerStopped) {
			err = nil
		}

		return err
	}

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	// Cancel the context before returning to ensure goroutines are stopped.
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()

	// Buffered, so that the waiter does not block forever on a failed wait
	// when the stop returns early without reading it.
	stopCh := make(chan error, 1)

	go func() {
		// A closed connection is expected when stopping the container, with the
		// agent and the VM going off. In such case, let's just ignore the error.
		if _, err := r.wait(c.ID(), ""); err != nil &&
			!errors.Is(err, errdefs.ErrNotFound) && !errors.Is(err, errShimClosed) {
			stopCh <- errdefs.FromGRPC(err)
		}

		close(stopCh)
	}()

	var sig syscall.Signal

	if timeout > 0 {
		sig = c.StopSignal()
		// Send a stopping signal to the container
		if err := r.kill(ctx, c.ID(), "", sig); err != nil {
			return err
		}

		timeoutDuration := timeoutFromSeconds(timeout)

		err := r.waitCtrTerminate(sig, stopCh, timeoutDuration)
		if err == nil {
			c.state.Finished = time.Now()
			c.state.Status = ContainerStateStopped

			return nil
		}

		log.Warnf(ctx, "%v", err)
	}

	sig = syscall.SIGKILL
	// Send a SIGKILL signal to the container
	if err := r.kill(ctx, c.ID(), "", sig); err != nil {
		return err
	}

	if err := r.waitCtrTerminate(sig, stopCh, killContainerTimeout); err != nil {
		log.Errorf(ctx, "%v", err)

		return err
	}

	c.state.Finished = time.Now()
	c.state.Status = ContainerStateStopped

	return nil
}

// shouldBeStopped checks whether the container's state permits
// stopping. It determines if stopping the container makes sense
// based on its current state. A container cannot be stopped if
// it is already stopped or paused. If the container is paused,
// the function attempts to unpause it and update its status.
func (r *runtimeVM) shouldBeStopped(ctx context.Context, c *Container) error {
	switch c.State().Status {
	case ContainerStateStopped:
		return ErrContainerStopped
	case ContainerStatePaused:
		log.Warnf(ctx, "Cannot stop paused container %s", c.ID())

		if err := r.UnpauseContainer(ctx, c); err != nil {
			return fmt.Errorf("failed to stop container %s: %w", c.Name(), err)
		}

		if err := r.UpdateContainerStatus(ctx, c); err != nil {
			return fmt.Errorf("failed to update container status %s: %w", c.Name(), err)
		}
	}

	return nil
}

func (r *runtimeVM) waitCtrTerminate(
	sig syscall.Signal,
	stopCh chan error,
	timeout time.Duration,
) error {
	select {
	case err := <-stopCh:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("StopContainer with signal %v timed out after (%v)", sig, timeout)
	}
}

// DeleteContainer deletes a container.
func (r *runtimeVM) DeleteContainer(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.DeleteContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.DeleteContainer() end")

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	if c.Spoofed() {
		return nil
	}

	if c.state.OOMKilled {
		// Collect metric by container name
		metrics.Instance().MetricContainersOOMCountTotalDelete(c.Name())
	}

	return r.deleteContainer(ctx, c, false)
}

// deleteContainer performs all the operations needed to delete a container.
// force must only be used on clean-up cases.
// It does **not** Lock the container, thus it's the caller responsibility to do so, when needed.
func (r *runtimeVM) deleteContainer(ctx context.Context, c *Container, force bool) error {
	r.Lock()
	cInfo, ok := r.ctrs[c.ID()]
	r.Unlock()

	if !ok {
		if c.state.Status == ContainerStateStopped {
			// Already stopped and unknown to this runtime: either a previous
			// deletion removed the runtime state, or the container comes from a
			// restored state. Nothing else will release what a dead shim left
			// behind, so let the liveness check decide whether the shim delete
			// command still has to run.
			if err := r.cleanupAfterDeadShim(ctx, c); err != nil {
				log.Warnf(ctx, "Clean up after dead shim for container %s: %v", c.ID(), err)
			}

			return nil
		}

		if !force {
			return errors.New("could not retrieve container information")
		}
	}

	if cInfo.cio != nil {
		if err := cInfo.cio.Close(); err != nil && !force {
			return err
		}
	}

	shimUnreachable := r.isShimUnreachable()

	// There is nothing to delete through an unreachable or unconnected shim.
	taskService, taskErr := r.taskService(c.ID())
	if !shimUnreachable && taskErr == nil {
		// An ordinary deletion follows the request's cancellation, while a forced
		// cleanup has to survive it. Both are bounded, so that a shim which is
		// connected but does not answer cannot hold the deletion open.
		newShimContext := shimRPCContext
		if force {
			newShimContext = shimCleanupContext
		}

		shimCtx, shimCancel := newShimContext(ctx)
		removeErr := r.remove(shimCtx, c.ID(), "")

		shimCancel()

		if removeErr != nil && !force {
			return removeErr
		}

		// A forced cleanup must still ask the shim to exit when Delete failed,
		// for example because the task was never created. Use a fresh context, so
		// a timeout on Delete does not leave the shutdown with an expired one.
		shutdownCtx, shutdownCancel := newShimContext(ctx)
		_, shutdownErr := taskService.Shutdown(shutdownCtx, &task.ShutdownRequest{ID: c.ID()})

		shutdownCancel()

		if shutdownErr != nil && !errors.Is(shutdownErr, ttrpc.ErrClosed) && !force {
			return shimRPCError(shutdownErr)
		}
	}

	r.Lock()
	delete(r.ctrs, c.ID())
	r.Unlock()

	// The connection is closed on purpose from here on.
	r.closeForDeletion()

	if shimUnreachable {
		// Release what the dead shim left behind. The wait or the status update
		// may have tried already, so this is a retry. The removal must not fail
		// because of it: the command fails when the shim cleaned up before it
		// died, and a container which cannot be removed would stay forever.
		if err := r.cleanupAfterDeadShim(ctx, c); err != nil {
			log.Warnf(ctx, "Clean up after dead shim for container %s: %v", c.ID(), err)
		}
	}

	return nil
}

// closeForDeletion records that the connection is closed on purpose, then
// releases it. The task reference is kept, so operations racing with deletion
// get a closed-connection error instead of dereferencing a nil task.
func (r *runtimeVM) closeForDeletion() {
	r.Lock()
	r.deleting = true
	cl := r.client
	r.client = nil
	r.Unlock()

	if cl != nil {
		_ = cl.Close()
	}
}

// isDeleting reports whether the container is being deleted.
func (r *runtimeVM) isDeleting() bool {
	r.Lock()
	defer r.Unlock()

	return r.deleting
}

// markStoppedByDeadShim records the exit of a container whose shim died and
// reports the shim as dead, so that deleting the container releases what the
// shim left behind.
func (r *runtimeVM) markStoppedByDeadShim(c *Container) {
	// A finish time is only meaningful for a stopped container, so replace a
	// stale one when the container was still running (for example the Unix epoch
	// cached from a running task response).
	if c.state.Status != ContainerStateStopped || c.state.Finished.IsZero() {
		c.state.Finished = time.Now()
	}

	// Only fall back to 255 when no exit code is known, so that the one reported
	// by the wait or by the task state is kept.
	if c.state.ExitCode == nil {
		exitCode := int32(255)
		c.state.ExitCode = &exitCode
	}

	c.state.Status = ContainerStateStopped

	r.markShimUnreachable()
}

// markShimUnreachable records that the shim connection is gone, so deletion
// does not try to use it.
func (r *runtimeVM) markShimUnreachable() {
	r.Lock()
	defer r.Unlock()

	r.shimUnreachable = true
}

// isShimUnreachable reports whether the shim connection is gone.
func (r *runtimeVM) isShimUnreachable() bool {
	r.Lock()
	defer r.Unlock()

	return r.shimUnreachable
}

// shimState is the result of checking the shim process which serves a
// container.
type shimState int

const (
	// shimGone means the shim which served the container is not running.
	shimGone shimState = iota
	// shimRunning means the shim which served the container is still running.
	shimRunning
	// shimUnknown means the shim's state cannot be determined.
	shimUnknown
)

// shimOwner returns the id and bundle of the container whose shim serves c.
// A workload container in a kata pod reuses its sandbox's shim: kata's
// StartShim returns the existing sandbox address before writing a pid file, so
// only the sandbox bundle has one, and the shim runs with the sandbox id. The
// bundles are siblings under the container run directory
// (<runroot>/overlay-containers/<id>/userdata).
func shimOwner(c *Container) (ownerID, bundlePath string) {
	ownerID = c.ID()
	bundlePath = c.BundlePath()

	if sandboxID := c.Sandbox(); sandboxID != "" && sandboxID != ownerID {
		ownerID = sandboxID
		bundlePath = filepath.Join(
			filepath.Dir(filepath.Dir(bundlePath)),
			sandboxID,
			filepath.Base(bundlePath),
		)
	}

	return ownerID, bundlePath
}

// shimProcessState reports whether the shim serving the container is running.
// A running shim performs its own cleanup, and starting the delete command
// while it holds the bundle blocks until the command times out. The pid file
// is written once by kata's StartShim (containerd-shim-kata-v2/service.go) for
// the daemon it forks, and is not removed when the shim exits.
func shimProcessState(c *Container) (shimState, error) {
	ownerID, bundlePath := shimOwner(c)

	data, err := os.ReadFile(filepath.Join(bundlePath, "shim.pid"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// No pid file is not evidence that the shim died: a workload
			// container never has one of its own, and the sandbox bundle may
			// be gone already.
			return shimUnknown, nil
		}

		return shimUnknown, err
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return shimUnknown, fmt.Errorf("invalid shim pid %q", strings.TrimSpace(string(data)))
	}

	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		if errors.Is(err, syscall.ESRCH) {
			return shimGone, nil
		}

		return shimUnknown, err
	}

	// The pid alone is not enough: it can be reused by another process, and it
	// stays valid for a zombie. Require the owner's id in the arguments, which
	// are absent for a zombie.
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return shimGone, nil
		}

		return shimUnknown, err
	}

	if cmdlineHasContainerID(cmdline, ownerID) {
		return shimRunning, nil
	}

	return shimGone, nil
}

// cmdlineHasContainerID reports whether the NUL separated arguments contain
// the shim's "-id <containerID>" pair.
func cmdlineHasContainerID(cmdline []byte, ctrID string) bool {
	args := strings.Split(string(cmdline), "\x00")

	for i := 0; i+1 < len(args); i++ {
		if (args[i] == "-id" || args[i] == "--id") && args[i+1] == ctrID {
			return true
		}
	}

	return false
}

// shimArgs returns the arguments of a shim binary command.
// client.Command prepends the namespace, address and publish binary.
func shimArgs(id, action string, debug bool, extra ...string) []string {
	args := []string{"-id", id}
	args = append(args, extra...)

	if debug {
		args = append(args, "-debug")
	}

	return append(args, action)
}

// newShimCommand returns the command which runs the shim binary from the
// container's bundle.
func (r *runtimeVM) newShimCommand(
	ctx context.Context,
	c *Container,
	args []string,
) (*exec.Cmd, error) {
	return client.Command(ctx, &client.CommandConfig{
		Runtime: r.handler.RuntimePath,
		Path:    c.BundlePath(),
		Args:    args,
	})
}

// cleanupAfterDeadShim runs the shim binary's delete command to release what a
// dead shim left behind. Concurrent callers share the same attempt, and a
// failed attempt is retried by the next caller. A waiter keeps waiting even
// when its own context ends: the attempt is bounded by shimRPCTimeout, and
// letting a caller proceed before the cleanup finished would remove the bundle
// the command runs from.
func (r *runtimeVM) cleanupAfterDeadShim(ctx context.Context, c *Container) error {
	r.Lock()
	if r.shimCleanup != nil {
		attempt := r.shimCleanup
		r.Unlock()

		<-attempt.done

		return attempt.err
	}

	attempt := &shimCleanupAttempt{done: make(chan struct{})}
	r.shimCleanup = attempt
	r.Unlock()

	err := r.runShimDelete(ctx, c)

	r.Lock()

	attempt.err = err
	if err != nil {
		// Let the next caller retry.
		r.shimCleanup = nil
	}
	r.Unlock()

	close(attempt.done)

	return err
}

func (r *runtimeVM) runShimDelete(ctx context.Context, c *Container) error {
	if r.handler == nil || r.handler.RuntimePath == "" {
		log.Debugf(ctx, "No runtime path for container %s, skipping shim cleanup", c.ID())

		return nil
	}

	// The command runs from the bundle, so it cannot start without it, and a
	// retry cannot recreate it. Let the removal proceed instead of failing it
	// forever, and report that the runtime state may still exist.
	if _, err := os.Stat(c.BundlePath()); errors.Is(err, os.ErrNotExist) {
		log.Warnf(ctx, "Bundle of container %s is gone, skipping shim cleanup", c.ID())

		return nil
	}

	// Without its root the runtime has no state left, so there is nothing to
	// clean up. This is the case after an unclean reboot.
	if root := r.handler.RuntimeRoot; root != "" {
		if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
			log.Debugf(ctx,
				"Runtime root %q is gone for container %s, skipping shim cleanup",
				root, c.ID())

			return nil
		}
	}

	// Only run the delete command when the shim is known to be gone. A running
	// shim cleans up after itself, and the command would block on the bundle
	// until it times out. When the state cannot be determined, skipping keeps
	// the removal from blocking the CRI call; the cleanup is best effort.
	state, err := shimProcessState(c)
	if err != nil {
		log.Warnf(
			ctx,
			"Cannot determine whether the shim for container %s is running, skipping shim cleanup: %v",
			c.ID(),
			err,
		)

		return nil
	}

	switch state {
	case shimRunning:
		log.Debugf(ctx, "Shim for container %s is still running, skipping shim cleanup", c.ID())

		return nil
	case shimUnknown:
		log.Debugf(
			ctx,
			"Cannot determine the shim state for container %s, skipping shim cleanup",
			c.ID(),
		)

		return nil
	}

	// Detach from the caller's cancellation: the command may outlive the request.
	ctx, cancel := shimCleanupContext(ctx)
	defer cancel()

	cmd, err := r.newShimCommand(ctx, c, shimArgs(
		c.ID(), "delete", logrus.IsLevelEnabled(logrus.DebugLevel),
		"-bundle", c.BundlePath(),
	))
	if err != nil {
		return fmt.Errorf("build the shim delete command: %w", err)
	}

	// The context only kills the command: a descendant which inherited stderr
	// can still keep CombinedOutput waiting for EOF. Bound that wait as well.
	cmd.WaitDelay = shimRPCTimeout

	out, err := cmd.CombinedOutput()
	if err != nil {
		// Keep the context error when the command was killed by the timeout:
		// wrapping only the exit status would hide that it timed out.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w: %s", ctxErr, strings.TrimSpace(string(out)))
		}

		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}

	log.Infof(ctx, "Shim delete for container %s completed", c.ID())

	return nil
}

// UpdateContainerStatus refreshes the status of the container.
func (r *runtimeVM) UpdateContainerStatus(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.UpdateContainerStatus() start")
	defer log.Debugf(ctx, "RuntimeVM.UpdateContainerStatus() end")

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	return r.updateContainerStatus(ctx, c)
}

// containerStateFromTaskStatus maps the status the shim reports to the state
// CRI-O tracks for the container. The second return value is false for the
// statuses CRI-O does not map.
func containerStateFromTaskStatus(status tasktypes.Status) (rspec.ContainerState, bool) {
	switch status {
	case tasktypes.Status_CREATED:
		return ContainerStateCreated, true
	case tasktypes.Status_RUNNING:
		return ContainerStateRunning, true
	case tasktypes.Status_STOPPED:
		return ContainerStateStopped, true
	case tasktypes.Status_PAUSED:
		return ContainerStatePaused, true
	}

	return "", false
}

// updateContainerStatus is a UpdateContainerStatus helper, which actually does the container's
// status refresh.
// It does **not** Lock the container, thus it's the caller responsibility to do so, when needed.
func (r *runtimeVM) updateContainerStatus(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.updateContainerStatus() start")
	defer log.Debugf(ctx, "RuntimeVM.updateContainerStatus() end")

	// A deletion closes the connection on purpose. Reconnecting here would talk
	// to a shim for a container which is going away, and the closed connection
	// is not evidence that the shim died.
	if r.isDeleting() {
		log.Debugf(ctx, "Skipping status update for container %s: deletion in progress", c.ID())

		return nil
	}

	// This can happen on restore. We need to read shim address from the bundle path.
	// And then connect to the existing gRPC server with this address.
	r.Lock()
	needsClient := r.task == nil || r.client == nil
	r.Unlock()

	if needsClient {
		addressPath := filepath.Join(c.BundlePath(), "address")

		data, err := os.ReadFile(addressPath)
		if err != nil {
			// If the container is actually removed, this error is expected and should be ignored.
			// In this case, the container's status should be "Stopped".
			if c.state.Status == ContainerStateStopped {
				log.Debugf(ctx, "Skipping status update for: %+v", c.state)

				return nil
			}

			if errors.Is(err, os.ErrNotExist) {
				log.Warnf(ctx,
					"Shim address file missing for %s, marking container stopped", c.ID())
				r.markStoppedByDeadShim(c)

				return nil
			}

			log.Warnf(ctx, "Failed to read shim address: %v", err)

			return errors.New("runtime not correctly setup")
		}

		address := strings.TrimSpace(string(data))

		conn, err := client.Connect(address, client.AnonDialer)
		if err != nil {
			log.Warnf(ctx,
				"Failed to reconnect to shim for %s, marking container stopped: %v",
				c.ID(), err)

			r.markStoppedByDeadShim(c)

			return nil
		}

		options := ttrpc.WithOnClose(func() { conn.Close() })
		cl := ttrpc.NewClient(conn, options)

		// The deletion can start while the connection is being established.
		r.Lock()

		deleting := r.deleting
		if !deleting {
			r.client = cl
			r.task = task.NewTaskClient(cl)
		}
		r.Unlock()

		if deleting {
			_ = cl.Close()

			return nil
		}
	}

	taskService, err := r.taskService(c.ID())
	if err != nil {
		return err
	}

	stateCtx, stateCancel := shimRPCContext(ctx)
	defer stateCancel()

	response, err := taskService.State(stateCtx, &task.StateRequest{
		ID: c.ID(),
	})
	if err != nil {
		if !errors.Is(err, ttrpc.ErrClosed) {
			return shimRPCError(err)
		}

		if r.isDeleting() {
			// The deletion closed the connection, not the shim dying.
			return nil
		}

		// The shim is gone, so the container cannot be running anymore.
		log.Warnf(ctx, "Shim for container %s is unreachable, marking it stopped", c.ID())
		r.markStoppedByDeadShim(c)

		return nil
	}

	if err = r.restoreContainerIO(ctx, c, response); err != nil {
		return fmt.Errorf("failed to restore container io: %w", err)
	}

	status := c.state.Status

	if state, ok := containerStateFromTaskStatus(response.GetStatus()); ok {
		status = state
	}

	c.state.Status = status

	// A running task reports a zero exit status and no exit time, which must not
	// be cached: if the shim then dies, markStoppedByDeadShim would report them
	// as the container's own result instead of 255 and the time of detection.
	exitCode := int32(response.GetExitStatus())
	if response.GetStatus() == tasktypes.Status_STOPPED {
		c.state.ExitCode = &exitCode

		if exitedAt := response.GetExitedAt(); exitedAt != nil {
			c.state.Finished = exitedAt.AsTime()
		}
	}

	c.state.Pid = int(response.GetPid())

	if exitCode != 0 {
		oomFilePath := filepath.Join(c.bundlePath, "oom")
		if _, err = os.Stat(oomFilePath); err == nil {
			c.state.OOMKilled = true

			// Collect total metric
			metrics.Instance().MetricContainersOOMTotalInc()

			// Collect metric by container name
			metrics.Instance().MetricContainersOOMCountTotalInc(c.Name())
		}
	}

	return nil
}

func (r *runtimeVM) restoreContainerIO(
	ctx context.Context,
	c *Container,
	state *task.StateResponse,
) error {
	r.Lock()

	_, ok := r.ctrs[c.ID()]
	if ok {
		r.Unlock()

		return nil
	}

	r.Unlock()

	cioCfg := ctrio.Config{
		Terminal: state.GetTerminal(),
		Stdin:    state.GetStdin(),
		Stdout:   state.GetStdout(),
		Stderr:   state.GetStderr(),
	}
	// The existing fifos is created by NewFIFOSetInDir. stdin, stdout, stderr should exist
	// in a same temporary directory under the fifo directory. crio is responsible for removing these
	// files after container io is closed.
	var iofiles []string
	if cioCfg.Stdin != "" {
		iofiles = append(iofiles, cioCfg.Stdin)
	}

	if cioCfg.Stdout != "" {
		iofiles = append(iofiles, cioCfg.Stdout)
	}

	if cioCfg.Stderr != "" {
		iofiles = append(iofiles, cioCfg.Stderr)
	}

	closer := func() error {
		for _, f := range iofiles {
			if err := os.Remove(f); err != nil {
				return err
			}
		}
		// Also try to remove the parent dir if it is empty.
		for _, f := range iofiles {
			_ = os.Remove(filepath.Dir(f))
		}

		return nil
	}
	_, err := r.createContainerIO(ctx, c, cio.WithFIFOs(ctrio.NewFIFOSet(cioCfg, closer)))

	return err
}

func (r *runtimeVM) createContainerIO(
	ctx context.Context,
	c *Container,
	cioOpts ...cio.ContainerIOOpts,
) (_ *cio.ContainerIO, retErr error) {
	// Create IO fifos
	containerIO, err := cio.NewContainerIO(c.ID(), cioOpts...)
	if err != nil {
		return nil, err
	}

	defer func() {
		if retErr != nil {
			containerIO.Close()
		}
	}()

	stdout, stderr, err := r.createContainerLoggers(ctx, c.LogPath())
	if err != nil {
		return nil, err
	}

	containerIO.AddOutput(c.LogPath(), stdout, stderr)
	containerIO.Pipe()

	r.Lock()
	r.ctrs[c.ID()] = containerInfo{
		cio: containerIO,
	}
	r.Unlock()

	return containerIO, nil
}

// createContainerLoggers creates container loggers and return write closer for stdout and stderr.
func (r *runtimeVM) createContainerLoggers(
	ctx context.Context,
	logPath string,
) (stdout, stderr io.WriteCloser, err error) {
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, err
	}

	var stdoutCh, stderrCh <-chan struct{}

	wc := cioutil.NewSerialWriteCloser(f)
	stdout, stdoutCh = cio.NewCRILogger(logPath, wc, cio.Stdout, -1)
	stderr, stderrCh = cio.NewCRILogger(logPath, wc, cio.Stderr, -1)

	go func() {
		if stdoutCh != nil {
			<-stdoutCh
		}

		if stderrCh != nil {
			<-stderrCh
		}

		log.Debugf(ctx, "Finish redirecting log file %q, closing it", logPath)
		f.Close()
	}()

	return stdout, stderr, nil
}

// PauseContainer pauses a container.
func (r *runtimeVM) PauseContainer(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.PauseContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.PauseContainer() end")

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	taskService, err := r.taskService(c.ID())
	if err != nil {
		return err
	}

	if _, err := taskService.Pause(r.ctx, &task.PauseRequest{
		ID: c.ID(),
	}); err != nil {
		return errdefs.FromGRPC(err)
	}

	return nil
}

// UnpauseContainer unpauses a container.
func (r *runtimeVM) UnpauseContainer(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.UnpauseContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.UnpauseContainer() end")

	// Lock the container
	c.opLock.Lock()
	defer c.opLock.Unlock()

	taskService, err := r.taskService(c.ID())
	if err != nil {
		return err
	}

	if _, err := taskService.Resume(r.ctx, &task.ResumeRequest{
		ID: c.ID(),
	}); err != nil {
		return errdefs.FromGRPC(err)
	}

	return nil
}

// AttachContainer attaches IO to a running container.
func (r *runtimeVM) AttachContainer(
	ctx context.Context,
	c *Container,
	inputStream io.Reader,
	outputStream, errorStream io.WriteCloser,
	tty bool,
	resizeChan <-chan remotecommand.TerminalSize,
) error {
	log.Debugf(ctx, "RuntimeVM.AttachContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.AttachContainer() end")

	// Initialize terminal resizing
	utils.HandleResizing(resizeChan, func(size remotecommand.TerminalSize) {
		log.Debugf(ctx, "Got a resize event: %+v", size)

		if err := r.resizePty(c.ID(), "", size); err != nil {
			log.Warnf(ctx, "Failed to resize terminal: %v", err)
		}
	})

	r.Lock()
	cInfo, ok := r.ctrs[c.ID()]
	r.Unlock()

	if !ok {
		return errors.New("could not retrieve container information")
	}

	opts := cio.AttachOptions{
		Stdin:     inputStream,
		Stdout:    outputStream,
		Stderr:    errorStream,
		Tty:       tty,
		StdinOnce: c.stdinOnce,
		CloseStdin: func() error {
			return r.closeIO(c.ID(), "")
		},
	}

	cInfo.cio.Attach(ctx, opts)

	return nil
}

// PortForwardContainer forwards the specified port provides statistics of a container.
func (r *runtimeVM) PortForwardContainer(
	ctx context.Context,
	c *Container,
	netNsPath string,
	port int32,
	stream io.ReadWriteCloser,
) error {
	log.Debugf(ctx, "RuntimeVM.PortForwardContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.PortForwardContainer() end")

	return nil
}

// ReopenContainerLog reopens the log file of a container.
func (r *runtimeVM) ReopenContainerLog(ctx context.Context, c *Container) error {
	log.Debugf(ctx, "RuntimeVM.ReopenContainerLog() start")
	defer log.Debugf(ctx, "RuntimeVM.ReopenContainerLog() end")

	r.Lock()
	cInfo, ok := r.ctrs[c.ID()]
	r.Unlock()

	if !ok {
		return errors.New("could not retrieve container information")
	}

	// Create new container logger and replace the existing ones.
	stdoutWC, stderrWC, err := r.createContainerLoggers(ctx, c.LogPath())
	if err != nil {
		return err
	}

	oldStdoutWC, oldStderrWC := cInfo.cio.AddOutput(c.LogPath(), stdoutWC, stderrWC)
	if oldStdoutWC != nil {
		oldStdoutWC.Close()
	}

	if oldStderrWC != nil {
		oldStderrWC.Close()
	}

	return nil
}

func (r *runtimeVM) start(ctrID, execID string) error {
	taskService, err := r.taskService(ctrID)
	if err != nil {
		return err
	}

	if _, err := taskService.Start(r.ctx, &task.StartRequest{
		ID:     ctrID,
		ExecID: execID,
	}); err != nil {
		return errdefs.FromGRPC(err)
	}

	return nil
}

func (r *runtimeVM) wait(ctrID, execID string) (*task.WaitResponse, error) {
	taskService, err := r.taskService(ctrID)
	if err != nil {
		return nil, err
	}

	resp, err := taskService.Wait(r.ctx, &task.WaitRequest{
		ID:     ctrID,
		ExecID: execID,
	})
	if err != nil {
		if !errors.Is(err, ttrpc.ErrClosed) {
			return nil, shimRPCError(err)
		}

		// Keep both the sentinel and the original cause. A closed connection can
		// also come from a deliberate deletion, so it does not by itself prove
		// that the shim is gone.
		return nil, fmt.Errorf("%w: %w", errShimClosed, err)
	}

	return resp, nil
}

func (r *runtimeVM) kill(ctx context.Context, ctrID, execID string, signal syscall.Signal) error {
	taskService, err := r.taskService(ctrID)
	if err != nil {
		return err
	}

	if _, err := taskService.Kill(ctx, &task.KillRequest{
		ID:     ctrID,
		ExecID: execID,
		Signal: uint32(signal),
		All:    false,
	}); err != nil {
		// A dead shim means the container is gone, which is not an error.
		if errors.Is(err, ttrpc.ErrClosed) {
			return nil
		}

		return shimRPCError(err)
	}

	return nil
}

func (r *runtimeVM) remove(ctx context.Context, ctrID, execID string) error {
	taskService, err := r.taskService(ctrID)
	if err != nil {
		return err
	}

	if _, err := taskService.Delete(ctx, &task.DeleteRequest{
		ID:     ctrID,
		ExecID: execID,
	}); err != nil && !errors.Is(err, ttrpc.ErrClosed) {
		err = shimRPCError(err)

		// Deleting an already removed task is not an error: the task can be gone
		// because it was never created or because a previous cleanup removed it.
		// The OCI runtime treats a missing container on delete the same way.
		if errdefs.IsNotFound(err) {
			return nil
		}

		return err
	}

	return nil
}

func (r *runtimeVM) resizePty(ctrID, execID string, size remotecommand.TerminalSize) error {
	taskService, err := r.taskService(ctrID)
	if err != nil {
		return err
	}

	_, err = taskService.ResizePty(r.ctx, &task.ResizePtyRequest{
		ID:     ctrID,
		ExecID: execID,
		Width:  uint32(size.Width),
		Height: uint32(size.Height),
	})
	if err != nil {
		return errdefs.FromGRPC(err)
	}

	return nil
}

func (r *runtimeVM) closeIO(ctrID, execID string) error {
	taskService, err := r.taskService(ctrID)
	if err != nil {
		return err
	}

	_, err = taskService.CloseIO(r.ctx, &task.CloseIORequest{
		ID:     ctrID,
		ExecID: execID,
		Stdin:  true,
	})
	if err != nil {
		return errdefs.FromGRPC(err)
	}

	return nil
}

// CheckpointContainer not implemented for runtimeVM.
func (r *runtimeVM) CheckpointContainer(
	ctx context.Context,
	c *Container,
	specgen *rspec.Spec,
	leaveRunning bool,
) error {
	log.Debugf(ctx, "RuntimeVM.CheckpointContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.CheckpointContainer() end")

	return errors.New("checkpointing not implemented for runtimeVM")
}

// RestoreContainer not implemented for runtimeVM.
func (r *runtimeVM) RestoreContainer(
	ctx context.Context,
	c *Container,
	cgroupParent, mountLabel string,
) error {
	log.Debugf(ctx, "RuntimeVM.RestoreContainer() start")
	defer log.Debugf(ctx, "RuntimeVM.RestoreContainer() end")

	return errors.New("restoring not implemented for runtimeVM")
}

func EncodeKataVirtualVolumeToBase64(
	ctx context.Context,
	volume *katavolume.KataVirtualVolume,
) (string, error) {
	validKataVirtualVolumeJSON, err := json.Marshal(volume)
	if err != nil {
		return "", fmt.Errorf("marshal KataVirtualVolume object; error=%w", err)
	}

	log.Infof(ctx, "Encode kata volume %v", validKataVirtualVolumeJSON)
	option := base64.StdEncoding.EncodeToString(validKataVirtualVolumeJSON)

	return option, nil
}

// IsContainerAlive asks the shim for the status of the container. It uses
// State rather than Kill with signal 0: kata signals the whole container on a
// Kill with an empty exec ID, freezing the cgroup and thawing it again, which
// would resume a paused container and stop the workload on every check.
func (r *runtimeVM) IsContainerAlive(ctx context.Context, c *Container) (bool, error) {
	// The shim connection is established when the container status is refreshed,
	// which can be the first thing that happens after a CRI-O restart. Without it
	// there is nothing to ask, but a container CRI-O already recorded as stopped
	// is not alive.
	taskService, err := r.taskService(c.ID())
	if err != nil {
		if c.State().Status == ContainerStateStopped {
			return false, nil
		}

		return false, err
	}

	aliveCtx, cancel := context.WithTimeout(ctx, vmLivenessTimeout)
	defer cancel()

	response, err := taskService.State(aliveCtx, &task.StateRequest{ID: c.ID()})
	if err != nil {
		// The container is gone: the shim connection is closed or the shim
		// does not have the container anymore.
		if errors.Is(err, ttrpc.ErrClosed) || errdefs.IsNotFound(errdefs.FromGRPC(err)) {
			return false, nil
		}

		return false, fmt.Errorf("check whether container %s is alive: %w", c.ID(), err)
	}

	state, known := containerStateFromTaskStatus(response.GetStatus())

	// A created container can already take a process, like the init pid check
	// it replaces allowed, so only a stopped container is not alive.
	return known && state != ContainerStateStopped, nil
}

func (r *runtimeVM) ProbeMonitor(ctx context.Context, c *Container) error {
	// Not implemented
	return nil
}

func (r *runtimeVM) ServeExecContainer(
	context.Context,
	*Container,
	[]string,
	bool,
	bool,
	bool,
	bool,
) (string, error) {
	return "", fmt.Errorf("serve exec: %w", errors.ErrUnsupported)
}

func (r *runtimeVM) ServeAttachContainer(
	context.Context,
	*Container,
	bool,
	bool,
	bool,
) (string, error) {
	return "", fmt.Errorf("serve attach: %w", errors.ErrUnsupported)
}

func (r *runtimeVM) ServePortForwardContainer(
	context.Context,
	*Container,
	string,
) (string, error) {
	return "", fmt.Errorf("serve port forward: %w", errors.ErrUnsupported)
}
