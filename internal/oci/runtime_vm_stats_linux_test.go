//go:build linux

package oci_test

import (
	"context"
	"time"

	cgroupsV2 "github.com/containerd/cgroups/v2/stats"
	task "github.com/containerd/containerd/api/runtime/task/v2"
	"github.com/containerd/containerd/protobuf"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/cri-o/cri-o/internal/oci"
)

func newStatsTask() *fakeTaskService {
	stats, err := typeurl.MarshalAny(&cgroupsV2.Metrics{
		CPU:    &cgroupsV2.CPUStat{},
		Memory: &cgroupsV2.MemoryStat{},
		Pids:   &cgroupsV2.PidsStat{},
	})
	Expect(err).ToNot(HaveOccurred())

	return &fakeTaskService{statsResp: &task.StatsResponse{Stats: protobuf.FromAny(stats)}}
}

var _ = t.Describe("RuntimeVM CgroupStats", func() {
	It("should not wait for a runtime state change", func() {
		c := newTestContainerWithBundle(GinkgoT().TempDir())
		r := oci.NewRuntimeVMWithTask(newStatsTask())

		// Held for the whole test, as StopContainer holds it during a stop.
		c.LockOp()
		defer c.UnlockOp()

		errCh := make(chan error, 1)

		go func() {
			_, err := r.CgroupStats(context.Background(), c, "")
			errCh <- err
		}()

		Eventually(errCh).WithTimeout(5 * time.Second).Should(Receive(BeNil()))
	})

	It("should return shim errors", func() {
		c := newTestContainerWithBundle(GinkgoT().TempDir())
		r := oci.NewRuntimeVMWithTask(&fakeTaskService{statsErr: ttrpc.ErrClosed})

		_, err := r.CgroupStats(context.Background(), c, "")
		Expect(err).To(HaveOccurred())
	})

	// Only catches a regression when run with -race.
	It("should not race with the shim connecting", func() {
		c := newTestContainerWithBundle(GinkgoT().TempDir())
		r := oci.NewRuntimeVM()
		taskClient := newStatsTask()
		done := make(chan struct{})

		go func() {
			defer close(done)

			for range 100 {
				r.SetTask(taskClient)
			}
		}()

		for range 100 {
			if _, err := r.CgroupStats(context.Background(), c, ""); err != nil {
				Expect(err.Error()).To(ContainSubstring("shim not connected"))
			}
		}

		<-done
	})
})
