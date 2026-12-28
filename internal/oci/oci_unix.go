//go:build !windows

package oci

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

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
	defer c.DeleteExecPID(pid)

	p := starter.Pty()
	defer p.Close()
	// make sure to close the stdout stream
	defer stdout.Close()

	utils.HandleResizing(resizeChan, func(size remotecommand.TerminalSize) {
		if err := setSize(p.Fd(), size); err != nil {
			logrus.Warnf("Unable to set terminal size: %v", err)
		}
	})

	// Do not wait for the copies, they can still be blocked on reading.
	if stdin != nil {
		go func() {
			_, err := pools.Copy(p, stdin)
			logPtyCopyError("Stdin", err)
		}()
	}

	if stdout != nil {
		go func() {
			_, err := pools.Copy(stdout, p)
			logPtyCopyError("Stdout", err)
		}()
	}

	return execCmd.Wait()
}

// logPtyCopyError logs an error of copying from or to a pty. It ignores the
// errors that are expected at the end of an exec: reading from the pty fails
// with EIO after the command has exited, and the pty is closed after that.
func logPtyCopyError(stream string, err error) {
	if err == nil || errors.Is(err, unix.EIO) || errors.Is(err, os.ErrClosed) {
		return
	}

	logrus.Warnf("%s copy error: %v", stream, err)
}
