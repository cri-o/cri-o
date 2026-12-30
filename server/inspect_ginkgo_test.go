package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/mock/gomock"

	"github.com/cri-o/cri-o/internal/oci"
	runnerMock "github.com/cri-o/cri-o/test/mocks/cmdrunner"
	"github.com/cri-o/cri-o/utils/cmdrunner"
)

var _ = t.Describe("Inspect", func() {
	var (
		recorder *httptest.ResponseRecorder
		mux      *chi.Mux
	)

	// Prepare the sut
	BeforeEach(func() {
		beforeEach()
		mockRuntimeInLibConfig()
		setupSUT()

		recorder = httptest.NewRecorder()
		mux = sut.GetExtendInterfaceMux(false)
		Expect(mux).NotTo(BeNil())
		Expect(recorder).NotTo(BeNil())
	})
	AfterEach(afterEach)

	t.Describe("GetExtendInterfaceMux", func() {
		It("should succeed with /info route", func() {
			// Given
			// When
			request, err := http.NewRequest(http.MethodGet, "/info", http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusOK))
		})

		It("should succeed with valid /containers route", func() {
			ctx := context.TODO()
			// Given
			Expect(sut.AddSandbox(ctx, testSandbox)).To(Succeed())
			testContainer.SetStateAndSpoofPid(&oci.ContainerState{})
			Expect(testSandbox.SetInfraContainer(testContainer)).To(Succeed())
			sut.AddContainer(ctx, testContainer)

			// When
			request, err := http.NewRequest(http.MethodGet,
				"/containers/"+testContainer.ID(), http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusOK))
		})

		It("should fail if sandbox not found on /containers route", func() {
			ctx := context.TODO()
			// Given
			Expect(sut.AddSandbox(ctx, testSandbox)).To(Succeed())
			testContainer.SetStateAndSpoofPid(&oci.ContainerState{})
			Expect(testSandbox.SetInfraContainer(testContainer)).To(Succeed())
			sut.AddContainer(ctx, testContainer)
			Expect(sut.RemoveSandbox(ctx, testSandbox.ID())).To(Succeed())

			// When
			request, err := http.NewRequest(http.MethodGet,
				"/containers/"+testContainer.ID(), http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusNotFound))
		})

		It("should fail if container state is nil on /containers route", func() {
			ctx := context.TODO()
			// Given
			Expect(sut.AddSandbox(ctx, testSandbox)).To(Succeed())
			Expect(testSandbox.SetInfraContainer(testContainer)).To(Succeed())
			testContainer.SetState(nil)
			sut.AddContainer(ctx, testContainer)

			// When
			request, err := http.NewRequest(http.MethodGet,
				"/containers/"+testContainer.ID(), http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).
				To(BeEquivalentTo(http.StatusInternalServerError))
		})

		It("should fail with empty with /containers route", func() {
			// Given
			// When
			request, err := http.NewRequest(http.MethodGet, "/containers", http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusNotFound))
		})

		It("should fail with invalid container ID on /containers route", func() {
			// Given
			// When
			request, err := http.NewRequest(http.MethodGet, "/containers/123", http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusNotFound))
		})

		It("should fail with empty on /pause route", func() {
			// Given
			// When
			request, err := http.NewRequest(http.MethodGet, "/pause", http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusNotFound))
		})

		It("should fail with invalid container ID on /pause route", func() {
			// Given
			// When
			request, err := http.NewRequest(http.MethodGet, "/pause/123", http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusNotFound))
		})

		It(
			"should fail with valid container ID on /pause route because update status error",
			func() {
				// Given
				state := &oci.ContainerState{
					State: specs.State{
						Status: oci.ContainerStateRunning,
					},
				}
				testContainer.SetState(state)
				addContainerAndSandbox()

				// When
				request, err := http.NewRequest(
					http.MethodGet,
					"/pause/"+testContainer.ID(),
					http.NoBody,
				)
				mux.ServeHTTP(recorder, request)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(request).NotTo(BeNil())
				Expect(recorder.Code).To(BeEquivalentTo(http.StatusInternalServerError))
			},
		)

		It(
			"should fail with valid container ID on /pause route with already paused container",
			func() {
				// Given
				state := &oci.ContainerState{
					State: specs.State{
						Status: oci.ContainerStatePaused,
					},
				}
				testContainer.SetState(state)
				addContainerAndSandbox()

				// When
				request, err := http.NewRequest(
					http.MethodGet,
					"/pause/"+testContainer.ID(),
					http.NoBody,
				)
				mux.ServeHTTP(recorder, request)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(request).NotTo(BeNil())
				Expect(recorder.Code).To(BeEquivalentTo(http.StatusConflict))
			},
		)

		It("waits for an in-flight status refresh before unpausing", func() {
			ctx := context.Background()

			testContainer.SetState(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})
			addContainerAndSandbox()

			entered := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			runner := runnerMock.NewMockCommandRunner(mockCtrl)
			cmdrunner.SetMocked(runner)

			var calls sync.WaitGroup

			defer cmdrunner.ResetPrependedCmd()
			defer calls.Wait()
			defer unblock()

			gomock.InOrder(
				runner.EXPECT().Command(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ string, _ ...string) *exec.Cmd {
						close(entered)
						<-release

						return exec.Command("printf", "%s", "{\"status\":\"paused\",\"pid\":123}")
					}),
				runner.EXPECT().Command(gomock.Any(), gomock.Any()).
					Return(exec.Command("true")),
				runner.EXPECT().Command(gomock.Any(), gomock.Any()).
					Return(exec.Command("printf", "%s", "{\"status\":\"running\",\"pid\":123}")),
			)

			refreshed := make(chan error, 1)

			calls.Go(func() {
				refreshed <- sut.Runtime().UpdateContainerStatus(ctx, testContainer)
			})
			Eventually(entered).WithTimeout(time.Second).Should(BeClosed())

			started := make(chan struct{})
			code := make(chan int, 1)

			calls.Go(func() {
				request := httptest.NewRequest(
					http.MethodGet,
					"/unpause/"+testContainer.ID(),
					http.NoBody,
				)

				close(started)
				mux.ServeHTTP(recorder, request)

				code <- recorder.Code
			})
			Eventually(started).WithTimeout(time.Second).Should(BeClosed())
			Consistently(code, 100*time.Millisecond).ShouldNot(Receive())

			unblock()
			Eventually(refreshed).WithTimeout(time.Second).Should(Receive(Succeed()))
			Eventually(code).WithTimeout(time.Second).Should(Receive(Equal(http.StatusOK)))
		})

		It("should fail with empty on /unpause route", func() {
			// Given
			// When
			request, err := http.NewRequest(http.MethodGet, "/unpause", http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusNotFound))
		})

		It("should fail with invalid container ID on /unpause route", func() {
			// Given
			// When
			request, err := http.NewRequest(http.MethodGet, "/unpause/123", http.NoBody)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusNotFound))
		})

		It(
			"should fail with valid container ID on /unpause route because update status error",
			func() {
				// Given
				state := &oci.ContainerState{
					State: specs.State{
						Status: oci.ContainerStatePaused,
					},
				}
				testContainer.SetState(state)
				addContainerAndSandbox()

				// When
				request, err := http.NewRequest(
					http.MethodGet,
					"/unpause/"+testContainer.ID(),
					http.NoBody,
				)
				mux.ServeHTTP(recorder, request)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(request).NotTo(BeNil())
				Expect(recorder.Code).To(BeEquivalentTo(http.StatusInternalServerError))
			},
		)

		It("should fail with valid container ID on /unpause route with running container", func() {
			// Given
			state := &oci.ContainerState{
				State: specs.State{
					Status: oci.ContainerStateRunning,
				},
			}
			testContainer.SetState(state)
			addContainerAndSandbox()

			// When
			request, err := http.NewRequest(
				http.MethodGet,
				"/unpause/"+testContainer.ID(),
				http.NoBody,
			)
			mux.ServeHTTP(recorder, request)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(recorder.Code).To(BeEquivalentTo(http.StatusConflict))
		})
	})
})
