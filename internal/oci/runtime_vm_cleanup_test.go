package oci

import (
	"context"
	"os"
	"path/filepath"
	"time"

	cio "github.com/containerd/containerd/pkg/cri/io"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/pkg/config"
	"github.com/cri-o/cri-o/utils/errdefs"
)

// newDeadShimTestRuntime returns a runtimeVM whose RuntimePath points at a
// script that creates a marker file in its working directory (the bundle
// dir). This lets tests observe that cleanupDeadShim really ran the shim
// binary in "delete" mode.
func newDeadShimTestRuntime(bundleDir string) (*runtimeVM, string) {
	script := filepath.Join(bundleDir, "shim-delete")
	marker := filepath.Join(bundleDir, "shim-delete-called")

	content := "#!/bin/sh\ntouch \"" + marker + "\"\nexit 0\n"
	Expect(os.WriteFile(script, []byte(content), 0o755)).To(Succeed())

	return &runtimeVM{
		ctx:     context.Background(),
		handler: &config.RuntimeHandler{RuntimePath: script},
		ctrs:    make(map[string]containerInfo),
	}, marker
}

func newCleanupTestContainer(bundleDir string) *Container {
	c, err := NewContainer("test-ctr-id", "test-ctr", bundleDir, "",
		map[string]string{}, map[string]string{},
		map[string]string{}, "", nil, nil, "",
		&types.ContainerMetadata{}, "test-sandbox", false,
		false, false, "", "", time.Now(), "")
	Expect(err).ToNot(HaveOccurred())

	c.SetState(&ContainerState{})
	c.State().Status = ContainerStateCreated

	return c
}

var _ = Describe("RuntimeVM dead shim cleanup", func() {
	Context("wait/kill/remove with nil task", func() {
		var r *runtimeVM

		BeforeEach(func() {
			r = &runtimeVM{ctx: context.Background()}
		})

		It("wait should return ErrNotFound when no shim task was set up", func() {
			exitCode, err := r.wait("ctr-id", "")
			Expect(err).To(MatchError(errdefs.ErrNotFound))
			Expect(exitCode).To(Equal(int32(-1)))
		})

		It("kill should be a no-op when no shim task was set up", func() {
			Expect(r.kill(context.Background(), "ctr-id", "", 0x9)).To(Succeed())
		})

		It("remove should be a no-op when no shim task was set up", func() {
			Expect(r.remove("ctr-id", "")).To(Succeed())
		})
	})

	Context("deleteContainer with nil task", func() {
		It("should run the shim delete command and drop local bookkeeping", func() {
			bundleDir := GinkgoT().TempDir()
			c := newCleanupTestContainer(bundleDir)

			containerIO, err := cio.NewContainerIO(c.ID(), cio.WithNewFIFOs(bundleDir, false, false))
			Expect(err).ToNot(HaveOccurred())

			r, marker := newDeadShimTestRuntime(bundleDir)
			r.ctrs[c.ID()] = containerInfo{cio: containerIO}

			Expect(r.deleteContainer(c, false)).To(Succeed())

			// The shim binary's delete mode must have been invoked: the
			// marker script ran with the bundle dir as its working dir.
			Expect(marker).To(BeAnExistingFile())
			_, ok := r.ctrs[c.ID()]
			Expect(ok).To(BeFalse())
		})

		It("should still succeed when the shim binary cannot be executed", func() {
			bundleDir := GinkgoT().TempDir()
			c := newCleanupTestContainer(bundleDir)

			containerIO, err := cio.NewContainerIO(c.ID(), cio.WithNewFIFOs(bundleDir, false, false))
			Expect(err).ToNot(HaveOccurred())

			r := &runtimeVM{
				ctx:     context.Background(),
				handler: &config.RuntimeHandler{}, // empty RuntimePath
				ctrs:    map[string]containerInfo{c.ID(): {cio: containerIO}},
			}

			Expect(r.deleteContainer(c, false)).To(Succeed())
			_, ok := r.ctrs[c.ID()]
			Expect(ok).To(BeFalse())
		})
	})

	Context("updateContainerStatus with missing shim address", func() {
		It("should mark the container stopped and run the shim delete command", func() {
			bundleDir := GinkgoT().TempDir()
			c := newCleanupTestContainer(bundleDir)

			r, marker := newDeadShimTestRuntime(bundleDir)

			Expect(r.updateContainerStatus(context.Background(), c)).To(Succeed())
			Expect(string(c.State().Status)).To(Equal(ContainerStateStopped))
			Expect(marker).To(BeAnExistingFile())
		})
	})

	Context("cleanupDeadShim deadline", func() {
		It("should return promptly when the caller's context is cancelled", func() {
			bundleDir := GinkgoT().TempDir()
			c := newCleanupTestContainer(bundleDir)

			// A shim that would never return on its own.
			wedge := filepath.Join(bundleDir, "shim-wedge")
			Expect(os.WriteFile(
				wedge, []byte("#!/bin/sh\nsleep 60\nexit 0\n"), 0o755,
			)).To(Succeed())

			r := &runtimeVM{
				ctx:     context.Background(),
				handler: &config.RuntimeHandler{RuntimePath: wedge},
				ctrs:    make(map[string]containerInfo),
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				r.cleanupDeadShim(ctx, c)
				close(done)
			}()

			// Cancel long before the 30s shimDeleteTimeout would fire. The
			// whole process group of the wedged shim is killed, so the call
			// returns promptly instead of being stuck on the open pipe.
			time.Sleep(200 * time.Millisecond)
			cancel()

			Eventually(done, 10*time.Second, 100*time.Millisecond).Should(BeClosed())
		})

		It("should not block indefinitely when the shim delete wedges", func() {
			bundleDir := GinkgoT().TempDir()
			c := newCleanupTestContainer(bundleDir)

			// A shim that would never return on its own.
			wedge := filepath.Join(bundleDir, "shim-wedge")
			Expect(os.WriteFile(
				wedge, []byte("#!/bin/sh\nsleep 60\nexit 0\n"), 0o755,
			)).To(Succeed())

			r := &runtimeVM{
				ctx:     context.Background(),
				handler: &config.RuntimeHandler{RuntimePath: wedge},
				ctrs:    make(map[string]containerInfo),
			}

			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				r.cleanupDeadShim(context.Background(), c)
				close(done)
			}()

			// The call must return long before the 60s sleep would finish:
			// the 30s shimDeleteTimeout bounds it, and the bounded wait here
			// keeps the suite fast if the deadline handling regresses.
			Eventually(done, 40*time.Second, 100*time.Millisecond).Should(BeClosed())
		})
	})
})
