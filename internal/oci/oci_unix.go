//go:build !windows

package oci

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/creack/pty"
	"github.com/sirupsen/logrus"
	"go.podman.io/storage/pkg/pools"
	"golang.org/x/sys/unix"
	"k8s.io/cri-streaming/pkg/streaming/remotecommand"

	"github.com/cri-o/cri-o/utils"
)

// ptyStarter wraps pty.Start to implement the ExecStarter interface.
// It stores the pty file descriptor for later use after Start() is called.
type ptyStarter struct {
	cmd *exec.Cmd
	pty *os.File
}

func (p *ptyStarter) Start() error {
	var err error

	p.pty, err = pty.Start(p.cmd)

	return err
}

func (p *ptyStarter) GetPid() int {
	return p.cmd.Process.Pid
}

func (p *ptyStarter) Pty() *os.File {
	return p.pty
}

func Kill(pid int) error {
	err := unix.Kill(pid, unix.SIGKILL)
	if err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("failed to kill process: %w", err)
	}

	return nil
}

func setSize(fd uintptr, size remotecommand.TerminalSize) error {
	winsize := &unix.Winsize{Row: size.Height, Col: size.Width}

	return unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, winsize)
}

func ttyCmd(
	execCmd *exec.Cmd,
	stdin io.Reader,
	stdout io.WriteCloser,
	resizeChan <-chan remotecommand.TerminalSize,
	c *Container,
) error {
	starter := &ptyStarter{cmd: execCmd}

	pid, err := c.StartExecCmd(starter, true)
	if err != nil {
		return err
	}

	p := starter.Pty()
	defer p.Close()
	// make sure to close the stdout stream
	defer stdout.Close()

	utils.HandleResizing(resizeChan, func(size remotecommand.TerminalSize) {
		if err := setSize(p.Fd(), size); err != nil {
			logrus.Warnf("Unable to set terminal size: %v", err)
		}
	})

	var stdinErr error

	stdoutErr := make(chan error, 1)

	if stdin != nil {
		go func() { _, stdinErr = pools.Copy(p, stdin) }()
	}

	if stdout != nil {
		go func() {
			_, err := pools.Copy(stdout, p)
			stdoutErr <- err
		}()
	} else {
		stdoutErr <- nil
	}

	err = execCmd.Wait()

	// The process is gone, so its PID must not be signaled anymore while waiting for the output.
	c.DeleteExecPID(pid)

	if stdinErr != nil {
		logrus.Warnf("Stdin copy error: %v", stdinErr)
	}

	// The last output of the command can still be in the pty or on its way to the client.
	select {
	case copyErr := <-stdoutErr:
		// Reading from a pty fails with EIO after the command has closed it.
		if copyErr != nil && !errors.Is(copyErr, unix.EIO) {
			logrus.Warnf("Stdout copy error: %v", copyErr)
		}
	case <-time.After(execCmd.WaitDelay):
		logrus.Warnf("Stdout was not copied completely within %s", execCmd.WaitDelay)
	}

	return err
}
