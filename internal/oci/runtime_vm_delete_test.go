package oci_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/ttrpc"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cri-o/cri-o/internal/oci"
	crioconfig "github.com/cri-o/cri-o/pkg/config"
)

// shQuote quotes a path for use inside a POSIX shell script, so that paths
// containing spaces or quotes are kept as one word.
func shQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

var _ = t.Describe("RuntimeVM shim delete args", func() {
	It("should return the delete arguments", func() {
		Expect(oci.ShimDeleteArgs("abc123", "/bundle", false)).To(Equal(
			[]string{"-id", "abc123", "-bundle", "/bundle", "delete"},
		))
	})

	It("should append debug when enabled", func() {
		Expect(oci.ShimDeleteArgs("abc123", "/bundle", true)).To(Equal(
			[]string{"-id", "abc123", "-bundle", "/bundle", "-debug", "delete"},
		))
	})
})

// writeFakeShim writes a runtime binary which runs the preamble and then stores
// its arguments in argsFile.
func writeFakeShim(dir, argsFile string, preamble ...string) string {
	script := "#!/bin/sh\n"
	if len(preamble) > 0 {
		script += strings.Join(preamble, "\n") + "\n"
	}

	script += "echo \"$@\" > " + shQuote(argsFile) + "\n"

	runtimePath := filepath.Join(dir, "shim")
	Expect(os.WriteFile(runtimePath, []byte(script), 0o755)).To(Succeed())

	return runtimePath
}

// waitForShimArgs waits until the shim's background delete command stored its
// arguments and returns them.
func waitForShimArgs(argsFile string) string {
	var args string

	Eventually(func() string {
		data, err := os.ReadFile(argsFile)
		if err != nil {
			return ""
		}

		args = string(data)

		return args
	}).WithTimeout(5 * time.Second).ShouldNot(BeEmpty())

	return args
}

var _ = t.Describe("RuntimeVM DeleteContainer shim cleanup", func() {
	It("should not run the shim delete for a stopped container without runtime state", func() {
		// A restored container may still have a running shim, and deleting
		// through it can block, so the removal must not spawn a shim delete.
		c := newTestContainerWithState(&oci.ContainerState{
			Status:   oci.ContainerStateStopped,
			Finished: time.Now(),
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		r := oci.NewRuntimeVMWithHandler(&crioconfig.RuntimeHandler{
			RuntimePath: writeFakeShim(dir, argsFile),
		})

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
		Expect(argsFile).NotTo(BeAnExistingFile())
	})

	It("should clean up a restored container whose shim is already dead", func() {
		// A failed reconnection while restoring marks the container stopped and
		// the shim dead. No wait goroutine watches a restored container, so the
		// removal is the last chance to release what the dead shim left behind.
		c := newTestContainerWithState(&oci.ContainerState{
			Status:   oci.ContainerStateStopped,
			Finished: time.Now(),
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		r := oci.NewRuntimeVMWithHandler(&crioconfig.RuntimeHandler{
			RuntimePath: writeFakeShim(dir, argsFile),
		})
		r.MarkShimDead()

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
		Expect(waitForShimArgs(argsFile)).To(ContainSubstring("-id " + c.ID()))
	})

	It("should finish the shim delete before returning", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{Status: oci.ContainerStateRunning})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{RuntimePath: writeFakeShim(dir, argsFile, "sleep 0.2")},
			c.ID(), &fakeTaskService{},
		)
		r.MarkShimDead()

		// The caller deletes the container storage, and with it the bundle the
		// shim delete command runs from, as soon as this returns.
		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())

		args, err := os.ReadFile(argsFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(args)).To(ContainSubstring("-bundle " + bundleDir))
	})

	It("should not run the shim delete when the shim closes during shutdown", func() {
		// A connection which closes while shutting down is expected, for example
		// when the sandbox the shim served is already stopped. The shim cleaned up
		// after itself, so its delete command would fail and must not run.
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{RuntimePath: writeFakeShim(dir, argsFile)},
			c.ID(), &fakeTaskService{shutdownErr: ttrpc.ErrClosed},
		)

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
		Expect(argsFile).NotTo(BeAnExistingFile())
	})

	It("should clean up when the shim was observed dead", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{RuntimePath: writeFakeShim(dir, argsFile)},
			c.ID(), &fakeTaskService{shutdownErr: ttrpc.ErrClosed},
		)
		r.MarkShimDead()

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
		Expect(waitForShimArgs(argsFile)).To(ContainSubstring("-id " + c.ID()))
	})

	It("should return the shutdown error and skip cleanup for other errors", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{RuntimePath: writeFakeShim(dir, argsFile)},
			c.ID(), &fakeTaskService{shutdownErr: context.DeadlineExceeded},
		)

		Expect(r.DeleteContainer(context.Background(), c)).To(HaveOccurred())
		Expect(argsFile).NotTo(BeAnExistingFile())
	})

	It("should not mark the container as deleting when the deletion fails", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")

		svc := &fakeTaskService{deleteErr: context.DeadlineExceeded}

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{RuntimePath: writeFakeShim(dir, argsFile)},
			c.ID(), svc,
		)

		Expect(r.DeleteContainer(context.Background(), c)).To(HaveOccurred())
		// Otherwise a shim dying later is mistaken for the deletion itself and
		// its cleanup is skipped.
		Expect(r.IsDeleting()).To(BeFalse())
		// An ordinary deletion stops at the failure, unlike a forced cleanup.
		Expect(svc.shutdownCalls).To(BeZero())
	})

	It("should retry a failed shim delete on the next attempt", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status:   oci.ContainerStateStopped,
			Finished: time.Now(),
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		marker := filepath.Join(dir, "attempted")

		runtimePath := writeFakeShim(dir, argsFile,
			"if [ ! -f "+shQuote(marker)+" ]; then",
			"\ttouch "+shQuote(marker),
			"\texit 1",
			"fi",
		)

		r := oci.NewRuntimeVMWithHandler(&crioconfig.RuntimeHandler{RuntimePath: runtimePath})

		Expect(r.CleanupAfterDeadShim(context.Background(), c)).To(HaveOccurred())
		Expect(marker).To(BeAnExistingFile())

		Expect(r.CleanupAfterDeadShim(context.Background(), c)).To(Succeed())
		Expect(argsFile).To(BeAnExistingFile())
	})

	It("should remove the container even when the shim delete fails", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		marker := filepath.Join(dir, "attempted")

		// The shim cleanup fails, for example because the shim cleaned up before
		// it died. Keeping the container would make every retry fail again.
		runtimePath := writeFakeShim(dir, argsFile, "touch "+shQuote(marker), "exit 1")

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{RuntimePath: runtimePath},
			c.ID(), &fakeTaskService{shutdownErr: ttrpc.ErrClosed},
		)
		r.MarkShimDead()

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
		Expect(marker).To(BeAnExistingFile())
	})

	It("should not run the shim delete when the bundle is gone", func() {
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{
			Status:   oci.ContainerStateStopped,
			Finished: time.Now(),
		})
		Expect(os.RemoveAll(bundleDir)).To(Succeed())

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		r := oci.NewRuntimeVMWithHandler(&crioconfig.RuntimeHandler{
			RuntimePath: writeFakeShim(dir, argsFile),
		})

		// The command runs from the bundle, so retrying cannot clean up either.
		Expect(r.CleanupAfterDeadShim(context.Background(), c)).To(Succeed())
		Expect(argsFile).NotTo(BeAnExistingFile())
	})

	It("should remove a container whose bundle is gone", func() {
		// The runtime root exists, so without the bundle check the shim delete
		// could not start and the removal would fail on every retry.
		bundleDir := GinkgoT().TempDir()
		c := newTestContainerWithBundle(bundleDir)
		c.SetState(&oci.ContainerState{Status: oci.ContainerStateRunning})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{
				RuntimePath: writeFakeShim(dir, argsFile),
				RuntimeRoot: dir,
			},
			c.ID(), &fakeTaskService{shutdownErr: ttrpc.ErrClosed},
		)
		r.MarkShimDead()
		Expect(os.RemoveAll(bundleDir)).To(Succeed())

		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
		Expect(argsFile).NotTo(BeAnExistingFile())
	})

	It("should bound the shim delete by the request context", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{},
			c.ID(), &fakeTaskService{deleteBlock: true},
		)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		// A shim which stays connected but does not answer must not hold the
		// deletion open beyond the request.
		err := r.DeleteContainer(ctx, c)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
	})

	It("should shut the shim down when a forced cleanup cannot delete the task", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		svc := &fakeTaskService{deleteErr: context.DeadlineExceeded}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		// Delete failed, for example because the task was never created. The
		// shim still has to be told to exit, with a context which did not inherit
		// the expired deadline.
		Expect(r.DeleteContainerForce(context.Background(), c)).To(Succeed())
		Expect(svc.shutdownCalls).To(Equal(1))
		Expect(svc.shutdownCtxErr).ToNot(HaveOccurred())
	})

	It("should treat a missing task as already removed", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		svc := &fakeTaskService{
			deleteErr: status.Error(codes.NotFound, "container not found"),
		}
		r := runtimeWithTaskService(&crioconfig.RuntimeHandler{}, c.ID(), svc)

		// Delete is idempotent, like the OCI runtime: a retry after a removal
		// must not fail the container deletion.
		Expect(r.DeleteContainer(context.Background(), c)).To(Succeed())
		Expect(svc.shutdownCalls).To(Equal(1))
	})

	It("should bound the shim shutdown by the request context", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status: oci.ContainerStateRunning,
		})

		r := runtimeWithTaskService(
			&crioconfig.RuntimeHandler{},
			c.ID(), &fakeTaskService{shutdownBlock: true},
		)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		err := r.DeleteContainer(ctx, c)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
	})

	It("should share one shim delete for overlapping callers and retry after a failure", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status:   oci.ContainerStateStopped,
			Finished: time.Now(),
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		countFile := filepath.Join(dir, "count")
		marker := filepath.Join(dir, "attempted")

		// The first attempt fails after the second caller started waiting; the
		// next attempt finds the marker and succeeds.
		r := oci.NewRuntimeVMWithHandler(&crioconfig.RuntimeHandler{
			RuntimePath: writeFakeShim(dir, argsFile,
				"echo x >> "+shQuote(countFile),
				"sleep 0.2",
				"if [ ! -f "+shQuote(marker)+" ]; then",
				"\ttouch "+shQuote(marker),
				"\texit 1",
				"fi",
			),
		})

		errs := make(chan error, 2)

		go func() { errs <- r.CleanupAfterDeadShim(context.Background(), c) }()
		go func() { errs <- r.CleanupAfterDeadShim(context.Background(), c) }()

		// Both overlapping callers see the same failure, and the command ran once.
		Expect(<-errs).To(HaveOccurred())
		Expect(<-errs).To(HaveOccurred())

		data, err := os.ReadFile(countFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(string(data))).To(HaveLen(1))

		Expect(r.CleanupAfterDeadShim(context.Background(), c)).To(Succeed())

		// A failed attempt is retried, a successful one is not.
		Expect(r.CleanupAfterDeadShim(context.Background(), c)).To(Succeed())

		data, err = os.ReadFile(countFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(string(data))).To(HaveLen(2))
	})

	It("should not run the shim delete when the runtime state is gone", func() {
		c := newTestContainerWithState(&oci.ContainerState{
			Status:   oci.ContainerStateStopped,
			Finished: time.Now(),
		})

		dir := GinkgoT().TempDir()
		argsFile := filepath.Join(dir, "args")
		r := oci.NewRuntimeVMWithHandler(&crioconfig.RuntimeHandler{
			RuntimePath: writeFakeShim(dir, argsFile),
			RuntimeRoot: filepath.Join(dir, "gone"),
		})

		Expect(r.CleanupAfterDeadShim(context.Background(), c)).To(Succeed())
		Expect(argsFile).NotTo(BeAnExistingFile())
	})
})
