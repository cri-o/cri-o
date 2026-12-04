package storage_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/cri-o/cri-o/internal/storage"
)

var _ = t.Describe("PreferRequestedRepoDigest", func() {
	const (
		digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	DescribeTable("should order repo digests",
		func(repoDigests []string, userSpecifiedImage string, expected []string) {
			input := append([]string(nil), repoDigests...)

			res := storage.PreferRequestedRepoDigest(repoDigests, userSpecifiedImage)
			Expect(res).To(Equal(expected))
			Expect(repoDigests).To(Equal(input), "input must not be modified")
		},
		Entry("same repository on a different port",
			[]string{
				"registry:30106/grafana/loki@" + digestA,
				"registry:5000/grafana/loki@" + digestA,
			},
			"registry:5000/grafana/loki:2.9.8",
			[]string{
				"registry:5000/grafana/loki@" + digestA,
				"registry:30106/grafana/loki@" + digestA,
			},
		),
		Entry("same repository on a different registry, keeping the rest in order",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"quay.io/foo/baz@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
			"registry.example.com/foo/bar:latest",
			[]string{
				"registry.example.com/foo/bar@" + digestA,
				"quay.io/foo/bar@" + digestA,
				"quay.io/foo/baz@" + digestA,
			},
		),
		Entry("exact repo@digest match wins over the first same-repository entry",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestB,
			},
			"registry.example.com/foo/bar@"+digestB,
			[]string{
				"registry.example.com/foo/bar@" + digestB,
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
		),
		Entry("exact digest match with a tag in the user specified image",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestB,
			},
			"registry.example.com/foo/bar:v1@"+digestB,
			[]string{
				"registry.example.com/foo/bar@" + digestB,
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
		),
		Entry("same digest in another repository is not an exact match",
			[]string{
				"quay.io/foo/bar@" + digestB,
				"registry.example.com/foo/bar@" + digestA,
			},
			"registry.example.com/foo/bar@"+digestB,
			[]string{
				"registry.example.com/foo/bar@" + digestA,
				"quay.io/foo/bar@" + digestB,
			},
		),
		Entry("user specified image without tag or digest",
			[]string{
				"registry:30106/grafana/loki@" + digestA,
				"registry:5000/grafana/loki@" + digestA,
			},
			"registry:5000/grafana/loki",
			[]string{
				"registry:5000/grafana/loki@" + digestA,
				"registry:30106/grafana/loki@" + digestA,
			},
		),
		Entry("short name keeps the order",
			[]string{
				"a.example.com/foo/bar@" + digestA,
				"docker.io/foo/bar@" + digestA,
			},
			"foo/bar:latest",
			[]string{
				"a.example.com/foo/bar@" + digestA,
				"docker.io/foo/bar@" + digestA,
			},
		),
		Entry("fully qualified docker.io name",
			[]string{
				"a.example.com/library/nginx@" + digestA,
				"docker.io/library/nginx@" + digestA,
			},
			"docker.io/library/nginx:latest",
			[]string{
				"docker.io/library/nginx@" + digestA,
				"a.example.com/library/nginx@" + digestA,
			},
		),
		Entry("first entry already matches",
			[]string{
				"registry:5000/grafana/loki@" + digestA,
				"registry:30106/grafana/loki@" + digestA,
			},
			"registry:5000/grafana/loki:2.9.8",
			[]string{
				"registry:5000/grafana/loki@" + digestA,
				"registry:30106/grafana/loki@" + digestA,
			},
		),
		Entry("no matching repository",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
			"other.example.com/foo/bar:latest",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
		),
		Entry("empty user specified image",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
			"",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
		),
		Entry("unparsable user specified image",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
			"Invalid:Image",
			[]string{
				"quay.io/foo/bar@" + digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
		),
		Entry("unparsable repo digest entries are skipped",
			[]string{
				digestA,
				"registry.example.com/foo/bar@" + digestA,
			},
			"registry.example.com/foo/bar:latest",
			[]string{
				"registry.example.com/foo/bar@" + digestA,
				digestA,
			},
		),
		Entry("single entry",
			[]string{"quay.io/foo/bar@" + digestA},
			"registry.example.com/foo/bar:latest",
			[]string{"quay.io/foo/bar@" + digestA},
		),
		Entry("no entries", nil, "registry.example.com/foo/bar:latest", nil),
	)
})
