package oci_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/cri-o/cri-o/internal/lib/stats"
	"github.com/cri-o/cri-o/internal/oci"
	libconfig "github.com/cri-o/cri-o/pkg/config"
	cgmgrmock "github.com/cri-o/cri-o/test/mocks/config/cgmgr"
)

var errTestStats = errors.New("stats from fake shim")

type statsResult[T any] struct {
	stats T
	err   error
}

// returnsWhileLocked runs f and fails unless it returns soon, although the
// caller holds the container's op lock.
func returnsWhileLocked[T any](f func() (T, error)) (T, error) {
	done := make(chan statsResult[T], 1)

	go func() {
		defer GinkgoRecover()

		s, err := f()
		done <- statsResult[T]{s, err}
	}()

	var res statsResult[T]
	Eventually(done).WithTimeout(5 * time.Second).Should(Receive(&res))

	return res.stats, res.err
}

// A stop holds the op lock for its whole grace period, stats collection must
// not wait for it.
var _ = t.Describe("Stats while a runtime operation holds the container", func() {
	var unlock func()

	BeforeEach(func() {
		beforeEach()

		unlock = myContainer.LockOp()
	})

	AfterEach(func() {
		unlock()
	})

	newRuntimeOCI := func(cgMgr *cgmgrmock.MockCgroupManager) oci.RuntimeOCI {
		cfg, err := libconfig.DefaultConfig()
		Expect(err).ToNot(HaveOccurred())

		cfg.ContainerAttachSocketDir = t.MustTempDir("attach-socket")
		if cgMgr != nil {
			cfg.SetCgroupManager(cgMgr)
		}

		r, err := oci.New(cfg)
		Expect(err).ToNot(HaveOccurred())

		return oci.NewRuntimeOCI(r, &libconfig.RuntimeHandler{})
	}

	It("should collect cgroup stats of an OCI runtime container", func() {
		// Given
		cgMgr := cgmgrmock.NewMockCgroupManager(mockCtrl)
		want := &stats.CgroupStats{}
		cgMgr.EXPECT().ContainerCgroupStats("parent", containerID).Return(want, nil)

		sut := newRuntimeOCI(cgMgr)

		// When
		got, err := returnsWhileLocked(func() (*stats.CgroupStats, error) {
			return sut.CgroupStats(context.Background(), myContainer, "parent")
		})

		// Then
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(BeIdenticalTo(want))
	})

	It("should collect disk stats of an OCI runtime container", func() {
		// Given
		myContainer.SetMountPoint(t.MustTempDir("mount-point"))

		sut := newRuntimeOCI(nil)

		// When
		got, err := returnsWhileLocked(func() (*stats.DiskStats, error) {
			return sut.DiskStats(context.Background(), myContainer, "parent")
		})

		// Then
		Expect(err).ToNot(HaveOccurred())
		Expect(got).NotTo(BeNil())
	})

	It("should ask the shim for cgroup stats of a VM runtime container", func() {
		// Given
		taskService := &fakeTaskService{statsErr: errTestStats}
		sut := oci.NewRuntimeVMWithTask(taskService)

		// When
		_, err := returnsWhileLocked(func() (*stats.CgroupStats, error) {
			return sut.CgroupStats(context.Background(), myContainer, "")
		})

		// Then
		// The shim error is converted, so only its message is kept.
		Expect(err).To(MatchError(ContainSubstring(errTestStats.Error())))

		// A slow shim must not hold the call open for long.
		deadline, hasDeadline := taskService.statsCtx.Deadline()
		Expect(hasDeadline).To(BeTrue())
		Expect(deadline).To(BeTemporally("<", time.Now().Add(10*time.Second)))
	})

	It("should return in time if the shim does not read the stats request", func() {
		// Given
		DeferCleanup(oci.SetShimStatsTimeout(100 * time.Millisecond))

		taskService := &fakeTaskService{statsErr: errTestStats, statsBlock: make(chan struct{})}
		sut := oci.NewRuntimeVMWithTask(taskService)

		cgroupStats := func() (*stats.CgroupStats, error) {
			return sut.CgroupStats(context.Background(), myContainer, "")
		}

		// When
		_, err := returnsWhileLocked(cgroupStats)

		// Then
		Expect(err).To(MatchError(context.DeadlineExceeded))

		// The blocked request is still in flight, so no further one gets
		// sent until it returns.
		_, err = returnsWhileLocked(cgroupStats)
		Expect(err).To(MatchError(ContainSubstring("has not returned yet")))

		close(taskService.statsBlock)

		Eventually(func() error {
			_, err := cgroupStats()

			return err
		}).Should(MatchError(ContainSubstring(errTestStats.Error())))
	})

	It("should fail without a shim connection of a VM runtime container", func() {
		// Given
		sut := oci.NewRuntimeVM()

		// When
		_, err := returnsWhileLocked(func() (*stats.CgroupStats, error) {
			return sut.CgroupStats(context.Background(), myContainer, "")
		})

		// Then
		Expect(err).To(MatchError(ContainSubstring("not connected")))
	})
})
