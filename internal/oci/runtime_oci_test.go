package oci_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing/iotest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	kwait "k8s.io/apimachinery/pkg/util/wait"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
	kclock "k8s.io/utils/clock"
	utilexec "k8s.io/utils/exec"

	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/internal/storage/references"
	libconfig "github.com/cri-o/cri-o/pkg/config"
	runnerMock "github.com/cri-o/cri-o/test/mocks/cmdrunner"
	"github.com/cri-o/cri-o/utils/cmdrunner"
)

const (
	shortTimeout  int64 = 1
	mediumTimeout int64 = 5
	longTimeout   int64 = 15
)

// The actual test suite.
var _ = t.Describe("Oci", func() {
	Context("StopContainer", func() {
		var (
			sut          *oci.Container
			sleepProcess *exec.Cmd
			runner       *runnerMock.MockCommandRunner
			runtime      oci.RuntimeOCI
			bm           kwait.BackoffManager
		)

		BeforeEach(func() {
			sleepProcess = exec.Command("sleep", "100000")
			Expect(sleepProcess.Start()).To(Succeed())

			Expect(sleepProcess.Process.Pid).NotTo(Equal(0))

			sut = getTestContainer()
			state := &oci.ContainerState{}
			state.Pid = sleepProcess.Process.Pid
			Expect(state.SetInitPid(sleepProcess.Process.Pid)).To(Succeed())
			sut.SetState(state)

			runner = runnerMock.NewMockCommandRunner(mockCtrl)
			cmdrunner.SetMocked(runner)

			cfg, err := libconfig.DefaultConfig()
			Expect(err).ToNot(HaveOccurred())

			cfg.ContainerAttachSocketDir = t.MustTempDir("attach-socket")
			r, err := oci.New(cfg)
			Expect(err).ToNot(HaveOccurred())

			runtime = oci.NewRuntimeOCI(r, &libconfig.RuntimeHandler{})
			bm = kwait.NewExponentialBackoffManager( //nolint:staticcheck // deprecated but still functional
				1,   // Initial backoff (1 ns — intentionally tiny for test speed).
				10,  // Maximum backoff (10 ns).
				10,  // Reset duration (10 ns).
				2.0, // Backoff factor.
				0.0, // Backoff jitter.
				&kclock.RealClock{},
			)
		})
		AfterEach(func() {
			//nolint:errcheck // best-effort cleanup in test teardown
			oci.Kill(sleepProcess.Process.Pid)
			// make sure the entry in the process table is cleaned up
			//nolint:errcheck // best-effort cleanup in test teardown
			sleepProcess.Wait()
			cmdrunner.ResetPrependedCmd()
		})

		It("should return early if runtime command fails and process stopped", func() {
			// Given
			gomock.InOrder(
				runner.EXPECT().Command(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ string, _ ...string) any {
						Expect(oci.Kill(sleepProcess.Process.Pid)).To(Succeed())
						waitForKillToComplete(sleepProcess)

						return exec.Command("/bin/false")
					},
				),
			)

			// When
			sut.SetAsStopping()

			go runtime.StopLoopForContainer(context.Background(), sut, bm)

			stoppedChan := stopTimeoutWithChannel(context.Background(), sut, shortTimeout)
			Expect(<-stoppedChan).To(Succeed())

			// Then
			Expect(sut.State().Finished).NotTo(BeZero())
			verifyContainerStopped(sut, sleepProcess)
		})
		It("should stop container before timeout", func() {
			// Given
			gomock.InOrder(
				runner.EXPECT().Command(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ string, _ ...string) any {
						Expect(oci.Kill(sleepProcess.Process.Pid)).To(Succeed())
						waitForKillToComplete(sleepProcess)

						return exec.Command("/bin/true")
					},
				),
			)
			sut.SetAsStopping()

			go runtime.StopLoopForContainer(context.Background(), sut, bm)

			// Then
			waitOnContainerTimeout(sut, shortTimeout, mediumTimeout, sleepProcess)
		})
		It("should fall back to KILL after timeout", func() {
			// Given
			containerIgnoreSignalCmdrunnerMock(sleepProcess, runner)
			sut.SetAsStopping()

			go runtime.StopLoopForContainer(context.Background(), sut, bm)

			// Then
			waitOnContainerTimeout(sut, shortTimeout, mediumTimeout, sleepProcess)
		})
		It("should interrupt longer stop timeout", func() {
			// Given
			containerIgnoreSignalCmdrunnerMock(sleepProcess, runner)
			sut.SetAsStopping()

			go runtime.StopLoopForContainer(context.Background(), sut, bm)

			longStopChan := stopTimeoutWithChannel(context.Background(), sut, longTimeout)

			// Then
			waitOnContainerTimeout(sut, shortTimeout, mediumTimeout, sleepProcess)
			Expect(<-longStopChan).To(Succeed())
		})

		It("should not update time if chronologically after", func() {
			// Given
			containerIgnoreSignalCmdrunnerMock(sleepProcess, runner)
			sut.SetAsStopping()

			go runtime.StopLoopForContainer(context.Background(), sut, bm)

			// When
			shortStopChan := stopTimeoutWithChannel(context.Background(), sut, shortTimeout)

			// Then
			waitOnContainerTimeout(sut, mediumTimeout, longTimeout, sleepProcess)
			Expect(<-shortStopChan).To(Succeed())
		})
		It("should handle many updates", func() {
			// Given
			containerIgnoreSignalCmdrunnerMock(sleepProcess, runner)
			sut.SetAsStopping()

			go runtime.StopLoopForContainer(context.Background(), sut, bm)
			// very long timeout
			stoppedChan := stopTimeoutWithChannel(context.Background(), sut, longTimeout*10)

			// When
			updates := make([]chan error, 0, 10)
			for range 10 {
				updates = append(
					updates,
					stopTimeoutWithChannel(context.Background(), sut, int64(rand.Intn(100)+20)),
				)

				time.Sleep(time.Second)
			}

			Expect(sut.WaitOnStopTimeout(context.Background(), mediumTimeout)).To(Succeed())

			// Then
			Expect(<-stoppedChan).To(Succeed())

			for _, update := range updates {
				Expect(<-update).To(Succeed())
			}

			verifyContainerStopped(sut, sleepProcess)
		})
		It("should handle context timeout", func() {
			// Given
			ctx, cancel := context.WithCancel(context.Background())

			sut.SetAsStopping()
			stoppedChan := stopTimeoutWithChannel(ctx, sut, shortTimeout)

			// When
			cancel()

			// Then
			// unconditionally expect the container was not stopped
			Expect(<-stoppedChan).To(MatchError(context.Canceled))
			verifyContainerNotStopped(sut)
		})

		DescribeTable("should not report an interrupted stop as successful", func(deadline bool) {
			// Model a retry while an earlier stop is still waiting for the
			// container to exit. No second stop loop should be started.
			sut.SetAsStopping()

			var (
				ctx    context.Context
				cancel context.CancelFunc
			)
			if deadline {
				ctx, cancel = context.WithDeadline(
					context.Background(),
					time.Now().Add(-time.Second),
				)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
				cancel()
			}
			defer cancel()

			err := runtime.StopContainer(ctx, sut, shortTimeout)

			verifyContainerNotStopped(sut)
			Expect(err).To(MatchError(ctx.Err()))
		},
			Entry("when canceled", false),
			Entry("when the deadline expires", true),
		)
	})
	Context("TruncateAndReadFile", func() {
		tests := []struct {
			title    string
			contents []byte
			expected []byte
			fail     bool
			size     int64
		}{
			{
				title:    "should read file if size is smaller than limit",
				contents: []byte("abcd"),
				expected: []byte("abcd"),
				size:     5,
			},
			{
				title:    "should read only size if size is same as limit",
				contents: []byte("abcd"),
				expected: []byte("abcd"),
				size:     4,
			},
			{
				title:    "should read only size if size is larger than limit",
				contents: []byte("abcd"),
				expected: []byte("abc"),
				size:     3,
			},
		}
		for _, test := range tests {
			It(test.title, func() {
				fileName := t.MustTempFile("to-read")
				Expect(os.WriteFile(fileName, test.contents, 0o644)).To(Succeed())
				found, err := oci.TruncateAndReadFile(context.Background(), fileName, test.size)
				Expect(err).ToNot(HaveOccurred())
				Expect(found).To(Equal(test.expected))
			})
		}
	})
})

// warningHook is a logrus hook that sends the logged warnings to a channel.
type warningHook chan string

func (h warningHook) Levels() []logrus.Level { return []logrus.Level{logrus.WarnLevel} }

func (h warningHook) Fire(entry *logrus.Entry) error {
	h <- entry.Message

	return nil
}

var _ = t.Describe("ExecContainer", func() {
	fakeRuntime := func(script string) string {
		runtimePath := filepath.Join(t.MustTempDir("runtime"), "runtime")
		Expect(os.WriteFile(
			runtimePath, []byte("#!/bin/sh\n"+script+"\n"), 0o755,
		)).To(Succeed())

		return runtimePath
	}

	execContainer := func(runtimePath string, stdin io.Reader, stdout io.WriteCloser, tty bool) error {
		sut := getTestContainer()
		state := &oci.ContainerState{}
		state.Pid = os.Getpid()
		Expect(state.SetInitPid(state.Pid)).To(Succeed())
		sut.SetState(state)
		sut.SetSpec(&rspec.Spec{Process: &rspec.Process{
			User: rspec.User{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())},
		}})

		cfg, err := libconfig.DefaultConfig()
		Expect(err).NotTo(HaveOccurred())

		cfg.ContainerAttachSocketDir = t.MustTempDir("attach-socket")
		r, err := oci.New(cfg)
		Expect(err).NotTo(HaveOccurred())

		runtime := oci.NewRuntimeOCI(r, &libconfig.RuntimeHandler{RuntimePath: runtimePath})

		return runtime.ExecContainer(
			context.Background(), sut, []string{"cmd"}, stdin, stdout, nil, tty, nil,
		)
	}

	execWithStdin := func(runtimePath string, stdin io.Reader) error {
		return execContainer(runtimePath, stdin, nil, false)
	}

	It("should return the command result if it exits without reading all of stdin", func() {
		// The input has to be larger than the pipe buffer.
		input := make([]byte, 1024*1024)

		// Close stdin first to have the copy fail before the command exits.
		err := execWithStdin(fakeRuntime("exec <&-; sleep 0.5"), bytes.NewReader(input))
		Expect(err).NotTo(HaveOccurred())

		err = execWithStdin(fakeRuntime("exec <&-; sleep 0.5; exit 3"), bytes.NewReader(input))

		var exitErr utilexec.ExitError
		Expect(errors.As(err, &exitErr)).To(BeTrue(), "unexpected error: %v", err)
		Expect(exitErr.ExitStatus()).To(Equal(3))
	})

	It("should return the command result if it fails and stdin cannot be read completely", func() {
		stdin := iotest.ErrReader(errors.New("read failed"))

		err := execWithStdin(fakeRuntime("cat >/dev/null; exit 3"), stdin)

		var exitErr utilexec.ExitError
		Expect(errors.As(err, &exitErr)).To(BeTrue(), "unexpected error: %v", err)
		Expect(exitErr.ExitStatus()).To(Equal(3))
	})

	It("should not read stdin if the command cannot be started", func() {
		stdin := bytes.NewReader([]byte("input"))

		Expect(execWithStdin("/does/not/exist", stdin)).NotTo(Succeed())
		Expect(stdin.Len()).To(Equal(5))
	})

	It("should fail if stdin cannot be read completely", func() {
		errRead := errors.New("read failed")
		stdin := io.MultiReader(bytes.NewReader([]byte("input")), iotest.ErrReader(errRead))

		Expect(execWithStdin(fakeRuntime("cat >/dev/null"), stdin)).To(MatchError(errRead))
	})

	It("should log a copy error after a command with a TTY has exited", func() {
		warnings := make(warningHook, 10)
		oldHooks := logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
		DeferCleanup(logrus.StandardLogger().ReplaceHooks, oldHooks)
		logrus.AddHook(warnings)

		stdin, stdinWriter := io.Pipe()
		_, stdout := io.Pipe()

		Expect(execContainer(fakeRuntime("exit 0"), stdin, stdout, true)).To(Succeed())
		// The end of the command itself is not an error.
		Consistently(warnings, "200ms").ShouldNot(Receive(ContainSubstring("copy error")))

		Expect(stdinWriter.CloseWithError(errors.New("read failed"))).To(Succeed())
		Eventually(warnings).Should(Receive(Equal("Stdin copy error: read failed")))
	})
})

var _ = t.Describe("UpdateContainerStatus", func() {
	It("should wait for exit file when runtime state fails for fast-exiting container", func() {
		// Set up a container with a temp directory for exit file.
		containerDir := t.MustTempDir("container-dir")

		imageName, err := references.ParseRegistryImageReferenceFromOutOfProcessData(
			"docker.io/library/image-name:latest",
		)
		Expect(err).ToNot(HaveOccurred())
		imageID, err := storage.ParseStorageImageIDFromOutOfProcessData(
			"2a03a6059f21e150ae84b0973863609494aad70f0a80eaeb64bddd8d92465812",
		)
		Expect(err).ToNot(HaveOccurred())
		sut, err := oci.NewContainer("test-fast-exit", "name", "bundlePath", "logPath",
			map[string]string{}, map[string]string{}, map[string]string{},
			"image", &imageName, &imageID, "", &types.ContainerMetadata{}, "sandbox",
			false, false, false, "", containerDir, time.Now(), "")
		Expect(err).ToNot(HaveOccurred())

		state := &oci.ContainerState{}
		state.Pid = 1
		Expect(state.SetInitPid(1)).To(Succeed())
		sut.SetState(state)

		// Mock the runtime command to always fail (simulating container
		// already cleaned up by the OCI runtime).
		runner := runnerMock.NewMockCommandRunner(mockCtrl)
		cmdrunner.SetMocked(runner)

		defer cmdrunner.ResetPrependedCmd()

		runner.EXPECT().Command(gomock.Any(), gomock.Any()).Return(
			exec.Command("/bin/false"),
		).AnyTimes()

		// Set up the runtime.
		cfg, err := libconfig.DefaultConfig()
		Expect(err).ToNot(HaveOccurred())

		cfg.ContainerAttachSocketDir = t.MustTempDir("attach-socket")
		r, err := oci.New(cfg)
		Expect(err).ToNot(HaveOccurred())

		runtime := oci.NewRuntimeOCI(r, &libconfig.RuntimeHandler{})

		// Write the exit file after a short delay, simulating conmon
		// writing it after the first read attempt fails.
		go func() {
			time.Sleep(800 * time.Millisecond)
			Expect(os.WriteFile(
				containerDir+"/exit", []byte("0"), 0o644,
			)).To(Succeed())
		}()

		// Call UpdateContainerStatus — without the fix this would
		// default to exit code 255 immediately; with the fix it waits
		// for the exit file and reads exit code 0.
		Expect(runtime.UpdateContainerStatus(
			context.Background(), sut,
		)).To(Succeed())

		Expect(sut.State().ExitCode).NotTo(BeNil())
		Expect(*sut.State().ExitCode).To(Equal(int32(0)))
		Expect(string(sut.State().Status)).To(Equal(oci.ContainerStateStopped))
	})

	It("should default to exit code 255 when exit file never appears", func() {
		// Set up a container with a temp directory — no exit file will be created.
		containerDir := t.MustTempDir("container-dir-no-exit")

		imageName, err := references.ParseRegistryImageReferenceFromOutOfProcessData(
			"docker.io/library/image-name:latest",
		)
		Expect(err).ToNot(HaveOccurred())
		imageID, err := storage.ParseStorageImageIDFromOutOfProcessData(
			"2a03a6059f21e150ae84b0973863609494aad70f0a80eaeb64bddd8d92465812",
		)
		Expect(err).ToNot(HaveOccurred())
		sut, err := oci.NewContainer("test-no-exit", "name", "bundlePath", "logPath",
			map[string]string{}, map[string]string{}, map[string]string{},
			"image", &imageName, &imageID, "", &types.ContainerMetadata{}, "sandbox",
			false, false, false, "", containerDir, time.Now(), "")
		Expect(err).ToNot(HaveOccurred())

		state := &oci.ContainerState{}
		state.Pid = 1
		Expect(state.SetInitPid(1)).To(Succeed())
		sut.SetState(state)

		// Mock the runtime command to always fail.
		runner := runnerMock.NewMockCommandRunner(mockCtrl)
		cmdrunner.SetMocked(runner)

		defer cmdrunner.ResetPrependedCmd()

		runner.EXPECT().Command(gomock.Any(), gomock.Any()).Return(
			exec.Command("/bin/false"),
		).AnyTimes()

		// Set up the runtime.
		cfg, err := libconfig.DefaultConfig()
		Expect(err).ToNot(HaveOccurred())

		cfg.ContainerAttachSocketDir = t.MustTempDir("attach-socket-2")
		r, err := oci.New(cfg)
		Expect(err).ToNot(HaveOccurred())

		runtime := oci.NewRuntimeOCI(r, &libconfig.RuntimeHandler{})

		// Call UpdateContainerStatus — exit file never appears, should
		// fall back to 255 after exhausting retries.
		Expect(runtime.UpdateContainerStatus(
			context.Background(), sut,
		)).To(Succeed())

		Expect(sut.State().ExitCode).NotTo(BeNil())
		Expect(*sut.State().ExitCode).To(Equal(int32(255)))
	})
})

func containerIgnoreSignalCmdrunnerMock(
	sleepProcess *exec.Cmd,
	runner *runnerMock.MockCommandRunner,
) {
	gomock.InOrder(
		runner.EXPECT().Command(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ string, _ ...string) any {
				return exec.Command("/bin/true")
			},
		),
		runner.EXPECT().Command(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ string, _ ...string) any {
				Expect(oci.Kill(sleepProcess.Process.Pid)).To(Succeed())
				waitForKillToComplete(sleepProcess)

				return exec.Command("/bin/true")
			},
		),
	)
}

func waitOnContainerTimeout(
	sut *oci.Container,
	stopTimeout, waitTimeout int64,
	sleepProcess *exec.Cmd,
) {
	stoppedChan := stopTimeoutWithChannel(context.Background(), sut, stopTimeout)

	select {
	case err := <-stoppedChan:
		Expect(err).To(Succeed())
	case <-time.After(time.Second * time.Duration(waitTimeout)):
		Fail("did not timeout quickly enough")
	}

	verifyContainerStopped(sut, sleepProcess)
}

func stopTimeoutWithChannel(ctx context.Context, sut *oci.Container, timeout int64) chan error {
	stoppedChan := make(chan error, 1)

	go func() {
		stoppedChan <- sut.WaitOnStopTimeout(ctx, timeout)

		close(stoppedChan)
	}()

	return stoppedChan
}

func verifyContainerStopped(sut *oci.Container, sleepProcess *exec.Cmd) {
	waitForKillToComplete(sleepProcess)

	pid, err := sut.Pid()
	Expect(pid).To(Equal(0))
	Expect(err).To(HaveOccurred())
}

func waitForKillToComplete(sleepProcess *exec.Cmd) {
	Expect(sleepProcess.Wait()).NotTo(Succeed())
	// this fixes a race with the kernel cleaning up the /proc entry
	// even adding a Kill() in the call to Pid() doesn't fix
	time.Sleep(inSeconds(shortTimeout))
}

func verifyContainerNotStopped(sut *oci.Container) {
	pid, err := sut.Pid()
	Expect(pid).NotTo(Equal(0))
	Expect(err).ToNot(HaveOccurred())
}

func inSeconds(d int64) time.Duration {
	return time.Duration(d) * time.Second
}
