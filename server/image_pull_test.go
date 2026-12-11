package server_test

import (
	"context"
	"os"
	"sync"
	"sync/atomic"

	"github.com/cri-o/crio-credential-provider/pkg/auth"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/storage"
	"github.com/cri-o/cri-o/internal/storage/references"
	"github.com/cri-o/cri-o/server"
	"github.com/cri-o/cri-o/utils"
)

// errOnlyContext reports to be canceled without closing its done channel. It
// deterministically models a waiting caller whose context is done right after
// the in-progress pull finished.
type errOnlyContext struct {
	context.Context

	canceled atomic.Bool
}

func (c *errOnlyContext) Err() error {
	if c.canceled.Load() {
		return context.Canceled
	}

	return nil
}

// The actual test suite.
var _ = t.Describe("ImagePull", func() {
	imageCandidate, err := references.ParseRegistryImageReferenceFromOutOfProcessData(
		"docker.io/library/image:latest",
	)
	Expect(err).ToNot(HaveOccurred())

	// Prepare the sut, after nested specs had the chance to modify the config
	BeforeEach(beforeEach)
	JustBeforeEach(setupSUT)
	AfterEach(afterEach)

	t.Describe("ImagePull", func() {
		It("should succeed with pull and return image ID", func() {
			// Given
			const idHex = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

			imageID, err := storage.ParseStorageImageIDFromOutOfProcessData(idHex)
			Expect(err).ToNot(HaveOccurred())

			pulledRef, err := references.ParseRegistryImageReferenceFromOutOfProcessData(
				"docker.io/library/image@sha256:340d9b015b194dc6e2a13938944e0d016e57b9679963fdeb9ce021daac430221",
			)
			Expect(err).ToNot(HaveOccurred())

			gomock.InOrder(
				imageServerMock.EXPECT().CandidatesForPotentiallyShortImageName(
					gomock.Any(), "image").
					Return([]storage.RegistryImageReference{imageCandidate}, nil),
				imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					Return(pulledRef, nil),
				imageServerMock.EXPECT().ImageStatusByName(gomock.Any(), pulledRef).
					Return(&storage.ImageResult{ID: imageID}, nil),
			)

			// When
			response, err := sut.PullImage(context.Background(),
				&types.PullImageRequest{Image: &types.ImageSpec{
					Image: "image",
				}})

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(response).NotTo(BeNil())
			Expect(response.GetImageRef()).To(Equal(idHex))
		})

		It("should fail credential decode errors", func() {
			// Given
			// When
			response, err := sut.PullImage(context.Background(),
				&types.PullImageRequest{
					Image: &types.ImageSpec{Image: "id"},
					Auth: &types.AuthConfig{
						Auth: "❤️",
					},
				})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})

		It("should fail when image pull errors", func() {
			// Given
			gomock.InOrder(
				imageServerMock.EXPECT().CandidatesForPotentiallyShortImageName(
					gomock.Any(), "image").
					Return([]storage.RegistryImageReference{imageCandidate}, nil),
				imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					Return(storage.RegistryImageReference{}, t.TestError),
			)

			// When
			response, err := sut.PullImage(context.Background(),
				&types.PullImageRequest{Image: &types.ImageSpec{
					Image: "image",
				}})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})

		It("should fail when resolve names errors", func() {
			// Given
			gomock.InOrder(
				imageServerMock.EXPECT().CandidatesForPotentiallyShortImageName(
					gomock.Any(), "").
					Return(nil, t.TestError),
			)

			// When
			response, err := sut.PullImage(context.Background(),
				&types.PullImageRequest{})

			// Then
			Expect(err).To(HaveOccurred())
			Expect(response).To(BeNil())
		})
	})

	t.Describe("ImagePull deduplication", func() {
		const idHex = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

		type pullResult struct {
			response *types.PullImageResponse
			err      error
		}

		var (
			imageID   storage.StorageImageID
			pulledRef storage.RegistryImageReference

			// specDone releases every blocking mock pull once the spec
			// ended, also if it failed before releasing them itself.
			specDone chan struct{}
			// workers are the running pulls of the spec.
			workers sync.WaitGroup
		)

		BeforeEach(func() {
			specDone = make(chan struct{})

			var err error

			imageID, err = storage.ParseStorageImageIDFromOutOfProcessData(idHex)
			Expect(err).ToNot(HaveOccurred())

			pulledRef, err = references.ParseRegistryImageReferenceFromOutOfProcessData(
				"docker.io/library/image@sha256:340d9b015b194dc6e2a13938944e0d016e57b9679963fdeb9ce021daac430221",
			)
			Expect(err).ToNot(HaveOccurred())

			serverConfig.NamespacedAuthDir = t.MustTempDir("auth")
		})

		// Before the mocks get finished.
		JustAfterEach(func() {
			close(specDone)
			workers.Wait()
		})

		// await blocks until ch gets closed or the spec ended.
		await := func(ch <-chan struct{}) {
			select {
			case <-ch:
			case <-specDone:
			}
		}

		// pullAsyncInCgroup pulls the image for a pod in the same namespace as
		// all other pods.
		pullAsyncInCgroup := func(ctx context.Context, pod, cgroupParent string) <-chan pullResult {
			result := make(chan pullResult, 1)

			workers.Add(1)

			go func() {
				defer GinkgoRecover()
				defer workers.Done()

				response, err := sut.PullImage(ctx, &types.PullImageRequest{
					Image: &types.ImageSpec{Image: "image"},
					SandboxConfig: &types.PodSandboxConfig{
						Metadata: &types.PodSandboxMetadata{
							Name:      pod,
							Uid:       pod,
							Namespace: "default",
						},
						Linux: &types.LinuxPodSandboxConfig{
							CgroupParent: cgroupParent,
						},
					},
				})
				result <- pullResult{response, err}
			}()

			return result
		}

		// pullAsync pulls the image for a pod with a unique cgroup parent.
		pullAsync := func(ctx context.Context, pod string) <-chan pullResult {
			return pullAsyncInCgroup(ctx, pod, "kubepods-"+pod+".slice")
		}

		// blockingPull returns a mocked image server pull which signals that
		// it started and blocks until release gets closed.
		blockingPull := func(started chan<- string, release <-chan struct{}) any {
			return func(
				ctx context.Context, _ storage.RegistryImageReference, opts *storage.ImageCopyOptions,
			) (storage.RegistryImageReference, error) {
				started <- opts.CgroupPull.ParentCgroup

				select {
				case <-release:
					return pulledRef, nil
				case <-ctx.Done():
					return storage.RegistryImageReference{}, ctx.Err()
				case <-specDone:
					return storage.RegistryImageReference{}, context.Canceled
				}
			}
		}

		expectPulls := func(times int, started chan<- string, release <-chan struct{}) {
			imageServerMock.EXPECT().CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
				Times(times).
				Return([]storage.RegistryImageReference{imageCandidate}, nil)
			imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
				Times(times).
				DoAndReturn(blockingPull(started, release))
			imageServerMock.EXPECT().ImageStatusByName(gomock.Any(), pulledRef).
				Times(times).
				Return(&storage.ImageResult{ID: imageID}, nil)
		}

		expectSuccess := func(result <-chan pullResult) {
			GinkgoHelper()

			var res pullResult
			Eventually(result).Should(Receive(&res))
			Expect(res.err).ToNot(HaveOccurred())
			Expect(res.response.GetImageRef()).To(Equal(idHex))
		}

		It("should share a single pull between pods", func() {
			// Given
			started := make(chan string, 2)
			release := make(chan struct{})
			expectPulls(1, started, release)

			// When
			first := pullAsync(context.Background(), "a")

			Eventually(started).Should(Receive(BeEmpty()))

			second := pullAsync(context.Background(), "b")

			Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(1))

			close(release)

			// Then
			expectSuccess(first)
			expectSuccess(second)
			Expect(started).ToNot(Receive())
		})

		It("should stop waiting if the context of a waiter is done", func() {
			// Given
			started := make(chan string, 2)
			release := make(chan struct{})
			expectPulls(1, started, release)

			first := pullAsync(context.Background(), "a")

			Eventually(started).Should(Receive())

			ctx, cancel := context.WithCancel(context.Background())
			second := pullAsync(ctx, "b")

			Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(1))

			// When
			cancel()

			// Then
			var res pullResult
			Eventually(second).Should(Receive(&res))
			Expect(res.err).To(MatchError(context.Canceled))
			Expect(res.response).To(BeNil())
			Expect(sut.PullImageWaiters("image")).To(BeZero())

			close(release)
			expectSuccess(first)
		})

		It("should retry the pull for waiters if the pulling caller went away", func() {
			// Given
			started := make(chan string, 2)
			release := make(chan struct{})

			imageServerMock.EXPECT().
				CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
				Times(2).
				Return([]storage.RegistryImageReference{imageCandidate}, nil)
			gomock.InOrder(
				imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					DoAndReturn(blockingPull(started, nil)),
				imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					DoAndReturn(blockingPull(started, release)),
			)
			imageServerMock.EXPECT().ImageStatusByName(gomock.Any(), pulledRef).
				Return(&storage.ImageResult{ID: imageID}, nil)

			ctx, cancel := context.WithCancel(context.Background())
			first := pullAsync(ctx, "a")

			Eventually(started).Should(Receive())

			second := pullAsync(context.Background(), "b")

			Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(1))

			// When
			cancel()

			// Then
			var res pullResult
			Eventually(first).Should(Receive(&res))
			Expect(res.err).To(MatchError(context.Canceled))

			Eventually(started).Should(Receive())
			close(release)
			expectSuccess(second)
		})

		It("should retry the pull only once for all waiters", func() {
			// Given
			started := make(chan string, 3)

			imageServerMock.EXPECT().
				CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
				Times(2).
				Return([]storage.RegistryImageReference{imageCandidate}, nil)
			gomock.InOrder(
				imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					DoAndReturn(blockingPull(started, nil)),
				// The replacement returns right away, so that it may finish
				// before the other waiter retries.
				imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					Return(pulledRef, nil),
			)
			imageServerMock.EXPECT().ImageStatusByName(gomock.Any(), pulledRef).
				Return(&storage.ImageResult{ID: imageID}, nil)

			ctx, cancel := context.WithCancel(context.Background())
			first := pullAsync(ctx, "a")

			Eventually(started).Should(Receive())

			second := pullAsync(context.Background(), "b")
			third := pullAsync(context.Background(), "c")

			Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(2))

			// When
			cancel()

			// Then
			var res pullResult
			Eventually(first).Should(Receive(&res))
			Expect(res.err).To(MatchError(context.Canceled))

			expectSuccess(second)
			expectSuccess(third)
		})

		It("should not retry the pull for waiters which went away as well", func() {
			// Given
			started := make(chan string, 2)

			imageServerMock.EXPECT().CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
				Return([]storage.RegistryImageReference{imageCandidate}, nil)
			imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
				DoAndReturn(blockingPull(started, nil))

			ctx, cancel := context.WithCancel(context.Background())
			first := pullAsync(ctx, "a")

			Eventually(started).Should(Receive())

			waiterCtx := &errOnlyContext{Context: context.Background()}
			second := pullAsync(waiterCtx, "b")

			Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(1))

			// When
			waiterCtx.canceled.Store(true)
			cancel()

			// Then
			for _, result := range []<-chan pullResult{first, second} {
				var res pullResult
				Eventually(result).Should(Receive(&res))
				Expect(res.err).To(MatchError(context.Canceled))
			}

			Expect(started).ToNot(Receive())
		})

		t.Describe("retrying a pull whose caller went away", func() {
			const (
				image     = "image"
				namespace = "default"
			)

			// failedPull returns a shared pull which failed because its
			// caller went away.
			failedPull := func() *server.PullOperation {
				GinkgoHelper()

				failed, inProgress := sut.StartOrJoinPull(image, namespace, "a", false, nil)
				Expect(inProgress).To(BeFalse())
				sut.FinishPull(image, namespace, "a", false, failed, context.Canceled, true)

				return failed
			}

			It("should prefer the pull of the pod over the replacement", func() {
				// Given
				failed := failedPull()

				replacement, inProgress := sut.StartOrJoinPull(image, namespace, "b", false, failed)
				Expect(inProgress).To(BeFalse())

				podPull, inProgress := sut.StartOrJoinPull(image, namespace, "c", true, nil)
				Expect(inProgress).To(BeFalse())

				// When
				got, inProgress := sut.StartOrJoinPull(image, namespace, "c", false, failed)

				// Then
				Expect(inProgress).To(BeTrue())
				Expect(got).To(BeIdenticalTo(podPull))

				sut.FinishPull(image, namespace, "c", true, podPull, nil, false)
				sut.FinishPull(image, namespace, "b", false, replacement, nil, false)
			})

			It("should share a joined pull with all waiters as the replacement", func() {
				// Given
				failed := failedPull()

				// A new request started a pull after the failed one ended.
				running, inProgress := sut.StartOrJoinPull(image, namespace, "d", false, nil)
				Expect(inProgress).To(BeFalse())

				joined, inProgress := sut.StartOrJoinPull(image, namespace, "b", false, failed)
				Expect(inProgress).To(BeTrue())
				Expect(joined).To(BeIdenticalTo(running))

				sut.FinishPull(image, namespace, "d", false, running, nil, false)

				// When
				got, inProgress := sut.StartOrJoinPull(image, namespace, "c", false, failed)

				// Then
				Expect(inProgress).To(BeTrue())
				Expect(got).To(BeIdenticalTo(running))
				Expect(sut.PullImageWaiters(image)).To(BeZero())
			})
		})

		t.Describe("with a namespaced auth file", func() {
			var authFilePath string

			// writeAuthFile writes the auth file like the credential provider
			// does before each pull of the image for a pod.
			writeAuthFile := func() {
				GinkgoHelper()
				Expect(os.WriteFile(authFilePath, []byte("{}"), 0o600)).To(Succeed())
			}

			BeforeEach(func() {
				var err error

				authFilePath, err = auth.FilePath(
					serverConfig.NamespacedAuthDir, "default", "docker.io/library/image",
				)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should not share the pull with other pods", func() {
				// Given
				started := make(chan string, 2)
				release := make(chan struct{})
				expectPulls(2, started, release)

				// When
				writeAuthFile()

				first := pullAsync(context.Background(), "a")

				Eventually(started).Should(Receive())
				Expect(authFilePath).ToNot(BeAnExistingFile())

				writeAuthFile()

				second := pullAsync(context.Background(), "b")

				Eventually(started).Should(Receive())

				// Then
				Expect(sut.PullImageWaiters("image")).To(BeZero())
				Expect(authFilePath).ToNot(BeAnExistingFile())

				close(release)
				expectSuccess(first)
				expectSuccess(second)
			})

			It("should share the pull of the pod after it consumed the auth file", func() {
				// Given
				started := make(chan string, 2)
				release := make(chan struct{})
				expectPulls(1, started, release)

				writeAuthFile()

				first := pullAsync(context.Background(), "a")

				Eventually(started).Should(Receive())
				Expect(authFilePath).ToNot(BeAnExistingFile())

				// When
				second := pullAsync(context.Background(), "a")

				// Then
				Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(1))

				close(release)
				expectSuccess(first)
				expectSuccess(second)
				Expect(started).ToNot(Receive())
			})

			It("should prefer the pull of the pod over a shared one", func() {
				// Given
				started := make(chan string, 2)
				sharedRelease := make(chan struct{})
				podRelease := make(chan struct{})

				imageServerMock.EXPECT().
					CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
					Times(2).
					Return([]storage.RegistryImageReference{imageCandidate}, nil)
				imageServerMock.EXPECT().
					PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					Times(2).
					DoAndReturn(func(
						_ context.Context, _ storage.RegistryImageReference, opts *storage.ImageCopyOptions,
					) (storage.RegistryImageReference, error) {
						started <- opts.SourceCtx.AuthFilePath

						if opts.SourceCtx.AuthFilePath == "" {
							await(sharedRelease)
						} else {
							await(podRelease)
						}

						return pulledRef, nil
					})
				imageServerMock.EXPECT().ImageStatusByName(gomock.Any(), pulledRef).
					Times(2).
					Return(&storage.ImageResult{ID: imageID}, nil)

				shared := pullAsync(context.Background(), "b")

				Eventually(started).Should(Receive(BeEmpty()))

				writeAuthFile()

				first := pullAsync(context.Background(), "a")

				Eventually(started).Should(Receive(Not(BeEmpty())))

				// When
				second := pullAsync(context.Background(), "a")

				Eventually(func() int {
					return sut.PullImageWaitersWithAuth("image")
				}).Should(Equal(1))

				// Then
				close(podRelease)
				expectSuccess(first)
				expectSuccess(second)

				close(sharedRelease)
				expectSuccess(shared)
			})

			It("should not retry a pull with an auth file if the pulling caller went away", func() {
				// Given
				started := make(chan string, 2)

				imageServerMock.EXPECT().
					CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
					Return([]storage.RegistryImageReference{imageCandidate}, nil)
				imageServerMock.EXPECT().
					PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					DoAndReturn(blockingPull(started, nil))

				writeAuthFile()

				ctx, cancel := context.WithCancel(context.Background())
				first := pullAsync(ctx, "a")

				Eventually(started).Should(Receive())

				// The credential provider writes the file again for the
				// second pull of the pod.
				writeAuthFile()

				second := pullAsync(context.Background(), "a")

				Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(1))

				// When
				cancel()

				// Then
				for _, result := range []<-chan pullResult{first, second} {
					var res pullResult
					Eventually(result).Should(Receive(&res))
					Expect(res.err).To(MatchError(context.Canceled))
				}

				Expect(started).ToNot(Receive())
				Expect(authFilePath).To(BeAnExistingFile())
			})

			It("should not share the pull with other pods without a cgroup parent", func() {
				// Given
				started := make(chan string, 2)
				release := make(chan struct{})
				expectPulls(2, started, release)

				// When
				writeAuthFile()

				first := pullAsyncInCgroup(context.Background(), "a", "")

				Eventually(started).Should(Receive())

				writeAuthFile()

				second := pullAsyncInCgroup(context.Background(), "b", "")

				Eventually(started).Should(Receive())

				// Then
				Expect(sut.PullImageWaiters("image")).To(BeZero())

				close(release)
				expectSuccess(first)
				expectSuccess(second)
			})

			It("should not use an auth file written after a shared pull started", func() {
				// Given
				authFiles := make(chan string, 2)
				release := make(chan struct{})

				// recordingPull records the auth file of the pull and blocks
				// until release gets closed or the pull gets canceled.
				recordingPull := func(release <-chan struct{}) any {
					return func(
						ctx context.Context, _ storage.RegistryImageReference, opts *storage.ImageCopyOptions,
					) (storage.RegistryImageReference, error) {
						authFiles <- opts.SourceCtx.AuthFilePath

						select {
						case <-release:
							return pulledRef, nil
						case <-ctx.Done():
							return storage.RegistryImageReference{}, ctx.Err()
						case <-specDone:
							return storage.RegistryImageReference{}, context.Canceled
						}
					}
				}

				imageServerMock.EXPECT().
					CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
					Times(2).
					Return([]storage.RegistryImageReference{imageCandidate}, nil)
				gomock.InOrder(
					imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
						DoAndReturn(recordingPull(nil)),
					imageServerMock.EXPECT().PullImage(gomock.Any(), imageCandidate, gomock.Any()).
						DoAndReturn(recordingPull(release)),
				)
				imageServerMock.EXPECT().ImageStatusByName(gomock.Any(), pulledRef).
					Return(&storage.ImageResult{ID: imageID}, nil)

				ctx, cancel := context.WithCancel(context.Background())
				first := pullAsync(ctx, "a")

				Eventually(authFiles).Should(Receive(BeEmpty()))

				second := pullAsync(context.Background(), "b")

				Eventually(func() int { return sut.PullImageWaiters("image") }).Should(Equal(1))

				// When
				// The credential provider writes the auth file for another
				// pod, while the second pod retries the shared pull.
				writeAuthFile()
				cancel()

				// Then
				var res pullResult
				Eventually(first).Should(Receive(&res))
				Expect(res.err).To(MatchError(context.Canceled))

				Eventually(authFiles).Should(Receive(BeEmpty()))
				Expect(authFilePath).To(BeAnExistingFile())

				close(release)
				expectSuccess(second)
			})
		})

		t.Describe("with separate pull cgroup per pod", func() {
			BeforeEach(func() {
				serverConfig.SeparatePullCgroup = utils.PodCgroupName
			})

			It("should pull separately for each pod in its cgroup", func() {
				// Given
				started := make(chan string, 2)
				release := make(chan struct{})
				expectPulls(2, started, release)

				// When
				first := pullAsync(context.Background(), "a")
				second := pullAsync(context.Background(), "b")

				cgroups := make([]string, 0, 2)

				for range 2 {
					var cgroup string
					Eventually(started).Should(Receive(&cgroup))
					cgroups = append(cgroups, cgroup)
				}

				// Then
				Expect(cgroups).To(ConsistOf("kubepods-a.slice", "kubepods-b.slice"))
				Expect(sut.PullImageWaiters("image")).To(BeZero())

				close(release)
				expectSuccess(first)
				expectSuccess(second)
			})

			It("should mark the image as being pulled until the last pull ends", func() {
				// Given
				started := make(chan string, 2)
				releases := map[string]chan struct{}{
					"kubepods-a.slice": make(chan struct{}),
					"kubepods-b.slice": make(chan struct{}),
				}

				imageServerMock.EXPECT().
					CandidatesForPotentiallyShortImageName(gomock.Any(), "image").
					Times(2).
					Return([]storage.RegistryImageReference{imageCandidate}, nil)
				imageServerMock.EXPECT().
					PullImage(gomock.Any(), imageCandidate, gomock.Any()).
					Times(2).
					DoAndReturn(func(
						_ context.Context, _ storage.RegistryImageReference, opts *storage.ImageCopyOptions,
					) (storage.RegistryImageReference, error) {
						started <- opts.CgroupPull.ParentCgroup

						await(releases[opts.CgroupPull.ParentCgroup])

						return pulledRef, nil
					})
				imageServerMock.EXPECT().ImageStatusByName(gomock.Any(), pulledRef).
					Times(2).
					Return(&storage.ImageResult{ID: imageID}, nil)

				first := pullAsync(context.Background(), "a")
				second := pullAsync(context.Background(), "b")

				for range 2 {
					Eventually(started).Should(Receive())
				}

				// When
				close(releases["kubepods-a.slice"])
				expectSuccess(first)

				// Then
				_, beingPulled := storage.ImageBeingPulled.Load("image")
				Expect(beingPulled).To(BeTrue())

				close(releases["kubepods-b.slice"])
				expectSuccess(second)

				_, beingPulled = storage.ImageBeingPulled.Load("image")
				Expect(beingPulled).To(BeFalse())
			})
		})
	})
})
