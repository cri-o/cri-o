package ulimits_test

import (
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/ulimits"
)

func limit(name string, soft, hard int64) *types.Ulimit {
	return &types.Ulimit{
		Name: name,
		Soft: &types.Int64Value{Value: soft},
		Hard: &types.Int64Value{Value: hard},
	}
}

var _ = t.Describe("ApplyContainer", func() {
	It("keeps defaults when the container supplies no limits", func() {
		g := &generate.Generator{}
		g.AddProcessRlimits("RLIMIT_NOFILE", 256, 128)

		Expect(ulimits.ApplyContainer(g, nil)).To(Succeed())
		Expect(g.Config.Process.Rlimits).To(ConsistOf(
			rspec.POSIXRlimit{Type: "RLIMIT_NOFILE", Soft: 128, Hard: 256},
		))
	})

	It("overrides only requested defaults and converts unlimited values", func() {
		g := &generate.Generator{}
		g.AddProcessRlimits("RLIMIT_NOFILE", 256, 128)
		g.AddProcessRlimits("RLIMIT_NPROC", 2048, 1024)

		Expect(ulimits.ApplyContainer(g, []*types.Ulimit{
			limit("nofile", 512, 1024),
			limit("core", -1, -1),
			limit("as", math.MaxInt64, -1),
			limit("cpu", 0, 0),
		})).To(Succeed())
		Expect(g.Config.Process.Rlimits).To(ConsistOf(
			rspec.POSIXRlimit{Type: "RLIMIT_NOFILE", Soft: 512, Hard: 1024},
			rspec.POSIXRlimit{Type: "RLIMIT_NPROC", Soft: 1024, Hard: 2048},
			rspec.POSIXRlimit{Type: "RLIMIT_CORE", Soft: math.MaxUint64, Hard: math.MaxUint64},
			rspec.POSIXRlimit{Type: "RLIMIT_AS", Soft: math.MaxInt64, Hard: math.MaxUint64},
			rspec.POSIXRlimit{Type: "RLIMIT_CPU", Soft: 0, Hard: 0},
		))
	})

	It("uses the kernel ceiling for unlimited nofile", func() {
		if runtime.GOOS != "linux" {
			Skip("requires Linux procfs")
		}

		data, err := os.ReadFile("/proc/sys/fs/nr_open")
		Expect(err).NotTo(HaveOccurred())

		maxFiles, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
		Expect(err).NotTo(HaveOccurred())

		g := &generate.Generator{}
		Expect(ulimits.ApplyContainer(g, []*types.Ulimit{limit("nofile", -1, -1)})).To(Succeed())
		Expect(g.Config.Process.Rlimits).To(ConsistOf(
			rspec.POSIXRlimit{Type: "RLIMIT_NOFILE", Soft: maxFiles, Hard: maxFiles},
		))
	})

	DescribeTable("rejects values below -1 without changing the spec", func(soft, hard int64) {
		g := &generate.Generator{}
		g.AddProcessRlimits("RLIMIT_CORE", 100, 50)

		err := ulimits.ApplyContainer(g, []*types.Ulimit{
			limit("core", 0, 0),
			limit("nofile", soft, hard),
		})
		Expect(err).To(MatchError(ContainSubstring(`ulimit "nofile" values must be -1 or non-negative`)))
		Expect(g.Config.Process.Rlimits).To(ConsistOf(
			rspec.POSIXRlimit{Type: "RLIMIT_CORE", Soft: 50, Hard: 100},
		))
	},
		Entry("invalid soft", int64(-2), int64(1024)),
		Entry("invalid hard", int64(0), int64(-2)),
		Entry("both invalid", int64(-2), int64(-3)),
		Entry("minimum int64 with unlimited hard", int64(math.MinInt64), int64(-1)),
	)

	DescribeTable("rejects invalid requests", func(limits []*types.Ulimit) {
		Expect(ulimits.ApplyContainer(&generate.Generator{}, limits)).To(HaveOccurred())
	},
		Entry("nil limit", []*types.Ulimit{nil}),
		Entry("unknown name", []*types.Ulimit{limit("bad", 1, 2)}),
		Entry("duplicate name", []*types.Ulimit{limit("cpu", 1, 2), limit("cpu", 2, 3)}),
		Entry("missing soft", []*types.Ulimit{{Name: "cpu", Hard: &types.Int64Value{}}}),
		Entry("missing hard", []*types.Ulimit{{Name: "cpu", Soft: &types.Int64Value{}}}),
		Entry("soft exceeds hard", []*types.Ulimit{limit("cpu", 2, 1)}),
		Entry("unlimited soft with finite hard", []*types.Ulimit{limit("cpu", -1, 1)}),
	)
})
