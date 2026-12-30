package server_test

import (
	"context"
	"errors"
	"os"
	"runtime"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/nsmgr"
	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/memorystore"
	"github.com/cri-o/cri-o/internal/oci"
)

// countingNamespace is a fake managed netns that only records how
// many times Remove was called. Its Path is empty, so networkStop
// treats the netns as missing and still attempts DEL with cached
// information; no real namespace file is touched. The count proves
// the managed netns survives every failed DEL (0 removals) and is
// removed exactly once after DEL succeeds.
type countingNamespace struct {
	removes int
}

func (n *countingNamespace) Path() string { return "" }

func (n *countingNamespace) Type() nsmgr.NSType { return nsmgr.NETNS }

func (n *countingNamespace) Remove() error {
	n.removes++

	return nil
}

// newDevShmSandbox builds a sandbox with ShmPath=sandbox.DevShmPath
// so UnmountShm is a no-op by design (it must never unmount the host
// /dev/shm). The shared suite fixture sets ShmPath to "test", and
// there is no Sandbox.SetShmPath, so the Remove cases below build
// their own sandbox instead of using testSandbox: a real unmount
// attempt on a fixture path must not be part of what these tests
// exercise.
func newDevShmSandbox() *sandbox.Sandbox {
	builder := sandbox.NewBuilder()
	builder.SetID(sandboxID)
	builder.SetName("sandboxName")
	builder.SetLogDir("test")
	builder.SetShmPath(sandbox.DevShmPath)
	builder.SetNamespace("")
	builder.SetKubeName("")
	builder.SetMountLabel("")
	builder.SetProcessLabel("")
	builder.SetCgroupParent("")
	builder.SetRuntimeHandler("")
	builder.SetResolvPath("")
	builder.SetHostname("")
	builder.SetPortMappings([]*hostport.PortMapping{})
	builder.SetHostNetwork(false)
	builder.SetUsernsMode("")
	builder.SetPodLinuxOverhead(nil)
	builder.SetPodLinuxResources(nil)
	builder.SetCreatedAt(time.Now())
	Expect(builder.SetCRISandbox(
		sandboxID,
		make(map[string]string),
		make(map[string]string),
		&types.PodSandboxMetadata{},
	)).To(Succeed())
	builder.SetPrivileged(false)
	builder.SetContainers(memorystore.New[*oci.Container]())

	sb, err := builder.GetSandbox()
	Expect(err).ToNot(HaveOccurred())
	Expect(sb.ShmPath()).To(Equal(sandbox.DevShmPath))

	return sb
}

// addInfraOnlySandbox registers testContainer only as the infra
// container of a DevShmPath sandbox with a counting fake netns. The
// shared addContainerAndSandbox helper also registers it as a
// regular container (sut.AddContainer adds it to the sandbox's
// regular container list), and removePodSandbox deletes regular
// containers before CNI DEL, which would delete the infra container
// ID index on the sixth attempt and make the seventh fail before
// reaching DEL for a fixture reason, not the production bug.
func addInfraOnlySandbox(
	ctx context.Context,
) (*sandbox.Sandbox, *countingNamespace) {
	sb := newDevShmSandbox()
	netns := &countingNamespace{}
	sb.AddManagedNamespaces([]nsmgr.Namespace{netns})
	Expect(sut.AddSandbox(ctx, sb)).To(Succeed())
	Expect(sb.SetInfraContainer(testContainer)).To(Succeed())
	sut.AddInfraContainer(ctx, testContainer)
	Expect(sut.CtrIDIndex().Add(testContainer.ID())).To(Succeed())
	Expect(sut.PodIDIndex().Add(sb.ID())).To(Succeed())
	testContainer.SetCreated()
	sb.SetCreated()
	Expect(sb.Containers().List()).To(BeEmpty(),
		"regular container list must stay empty for the infra-only fixture")
	Expect(sb.InfraContainer()).To(BeIdenticalTo(testContainer))
	Expect(sut.GetInfraContainer(ctx, testContainer.ID())).
		To(BeIdenticalTo(testContainer))
	Expect(sut.GetContainer(ctx, testContainer.ID())).To(BeNil(),
		"infra container must not be registered as a regular container")
	Expect(netns.removes).To(Equal(0))

	return sb, netns
}

// addRunningSandboxWithDevShm builds a sandbox that has not been
// stopped yet, with a running regular container and the running infra
// container. The shared suite fixture sets ShmPath to "test", so a
// first StopPodSandbox would call UnmountShm on that path; using
// sandbox.DevShmPath makes UnmountShm a no-op by design (it must never
// unmount the host /dev/shm), which keeps this test about DEL failure
// handling instead of mount cleanup.
func addRunningSandboxWithDevShm(
	ctx context.Context,
) (*sandbox.Sandbox, *oci.Container) {
	sb := newDevShmSandbox()
	Expect(sb.Stopped()).To(BeFalse(),
		"fixture must start from a sandbox that is not stopped yet")
	Expect(sb.NetworkStopped()).To(BeFalse())

	regularCtr, err := oci.NewContainer(
		"regularContainerID", "regular-container", "", "",
		make(map[string]string), make(map[string]string),
		make(map[string]string), "pauseImage", nil, nil, "",
		&types.ContainerMetadata{}, sandboxID, false, false,
		false, "", "", time.Now(), "",
	)
	Expect(err).ToNot(HaveOccurred())

	Expect(sut.AddSandbox(ctx, sb)).To(Succeed())
	Expect(sb.SetInfraContainer(testContainer)).To(Succeed())
	sut.AddInfraContainer(ctx, testContainer)
	sut.AddContainer(ctx, regularCtr)
	Expect(sut.CtrIDIndex().Add(testContainer.ID())).To(Succeed())
	Expect(sut.CtrIDIndex().Add(regularCtr.ID())).To(Succeed())
	Expect(sut.PodIDIndex().Add(sb.ID())).To(Succeed())
	testContainer.SetCreated()
	regularCtr.SetCreated()
	sb.SetCreated()

	Expect(sb.Containers().List()).To(HaveLen(1),
		"exactly the regular container belongs in the regular list")
	Expect(sb.InfraContainer()).To(BeIdenticalTo(testContainer))
	Expect(sut.GetContainer(ctx, testContainer.ID())).To(BeNil(),
		"infra container must not be registered as a regular container")

	return sb, regularCtr
}

var _ = t.Describe("PodSandboxRemoveNetworkRetry", func() {
	ctx := context.Background()

	BeforeEach(func() {
		beforeEach()
		mockRuntimeInLibConfig()
		setupSUT()
	})

	AfterEach(afterEach)

	It("releases the allocation when the plugin recovers on the seventh attempt", func() {
		// Given a stopped sandbox whose infra container is stopped.
		sb, netns := addInfraOnlySandbox(ctx)

		testContainer.SetState(&oci.ContainerState{
			State: specs.State{Status: oci.ContainerStateStopped},
		})
		sb.SetStopped(ctx, false)

		// DEL fails on attempts 1-6 and succeeds on attempt 7:
		// Stop x5 (deferred after the fifth), Remove x1, Remove x1.
		delErr := errors.New("transient CNI DEL failure")

		cniPluginMock.EXPECT().GetDefaultNetworkName().
			Return("test-network").AnyTimes()
		gomock.InOrder(
			cniPluginMock.EXPECT().
				TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(delErr),
			cniPluginMock.EXPECT().
				TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(delErr),
			cniPluginMock.EXPECT().
				TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(delErr),
			cniPluginMock.EXPECT().
				TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(delErr),
			cniPluginMock.EXPECT().
				TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(delErr),
			cniPluginMock.EXPECT().
				TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(delErr),
			cniPluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).Return(nil),
			// The infra container is deleted exactly once, and only
			// after the seventh DEL succeeds.
			runtimeServerMock.EXPECT().DeleteContainer(gomock.Any(), testContainer.ID()).
				Return(nil),
		)

		stopReq := &types.StopPodSandboxRequest{PodSandboxId: sb.ID()}
		removeReq := &types.RemovePodSandboxRequest{PodSandboxId: sb.ID()}

		// Attempts 1-4: Stop reports the DEL failure.
		for attempt := 1; attempt <= 4; attempt++ {
			_, err := sut.StopPodSandbox(ctx, stopReq)
			Expect(err).To(HaveOccurred(), "stop attempt %d", attempt)
			Expect(sb.NetworkStopped()).To(BeFalse())
		}

		// Attempt 5: Stop defers network cleanup without marking it done.
		_, err := sut.StopPodSandbox(ctx, stopReq)
		Expect(err).ToNot(HaveOccurred())
		Expect(sb.NetworkStopped()).To(BeFalse())
		Expect(netns.removes).To(Equal(0),
			"managed netns must survive every failed DEL")

		// Attempt 6: Remove still fails on DEL, and everything a retry
		// needs must survive: infra container ID index, pod ID index.
		_, err = sut.RemovePodSandbox(ctx, removeReq)
		Expect(err).To(MatchError(ContainSubstring(delErr.Error())),
			"sixth attempt must fail on DEL, not on a missing index entry")
		Expect(sb.NetworkStopped()).To(BeFalse())

		_, err = sut.CtrIDIndex().Get(testContainer.ID())
		Expect(err).ToNot(HaveOccurred(),
			"infra container index must survive a failed DEL")
		_, err = sut.PodIDIndex().Get(sb.ID())
		Expect(err).ToNot(HaveOccurred(),
			"pod index must survive a failed DEL")
		Expect(netns.removes).To(Equal(0),
			"managed netns must not be removed while DEL is pending")

		// Attempt 7: plugin recovered. Remove must reach DEL again
		// (not die with "no such id") and complete removal.
		_, err = sut.RemovePodSandbox(ctx, removeReq)
		Expect(err).ToNot(HaveOccurred())
		Expect(sb.NetworkStopped()).To(BeTrue())

		_, err = sut.CtrIDIndex().Get(testContainer.ID())
		Expect(err).To(HaveOccurred())
		_, err = sut.PodIDIndex().Get(sb.ID())
		Expect(err).To(HaveOccurred())
		Expect(netns.removes).To(Equal(1),
			"managed netns is removed exactly once, after DEL succeeds")
	})

	It("finishes removal when the infra index entry is already gone", func() {
		// Simulate a previous partial removal that deleted the infra
		// container ID index before failing: the retry must not fail
		// with "no such id" before reaching DEL.
		sb, netns := addInfraOnlySandbox(ctx)

		testContainer.SetState(&oci.ContainerState{
			State: specs.State{Status: oci.ContainerStateStopped},
		})
		sb.SetStopped(ctx, false)
		Expect(sut.CtrIDIndex().Delete(testContainer.ID())).To(Succeed())

		cniPluginMock.EXPECT().GetDefaultNetworkName().
			Return("test-network").AnyTimes()
		gomock.InOrder(
			cniPluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(nil),
			runtimeServerMock.EXPECT().DeleteContainer(gomock.Any(), testContainer.ID()).
				Return(nil),
		)

		Expect(netns.removes).To(Equal(0))

		_, err := sut.RemovePodSandbox(ctx,
			&types.RemovePodSandboxRequest{PodSandboxId: sb.ID()})
		Expect(err).ToNot(HaveOccurred())
		Expect(sb.NetworkStopped()).To(BeTrue())
		Expect(netns.removes).To(Equal(1),
			"managed netns is removed exactly once, after DEL succeeds")
	})

	It("stops containers and keeps the netns when the first DEL fails", func() {
		if runtime.GOOS != "linux" {
			Skip("valid netns fixture uses /proc/self/ns/net")
		}

		// Given a sandbox that is not stopped yet (unlike the two
		// cases above, which start from Stopped=true), with running
		// regular and infra containers and a joined netns.
		sb, regularCtr := addRunningSandboxWithDevShm(ctx)
		Expect(sb.NetNsJoin("/proc/self/ns/net")).To(Succeed())
		netnsPath := sb.NetNsPath()
		Expect(netnsPath).To(Equal("/proc/self/ns/net"))

		for _, ctr := range []*oci.Container{regularCtr, testContainer} {
			ctr.SetState(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateRunning},
			})
			ociRuntimeMock.EXPECT().
				ProbeMonitor(gomock.Any(), ctr).
				Return(nil).
				AnyTimes()
			ociRuntimeMock.EXPECT().
				UpdateContainerStatus(gomock.Any(), ctr).
				Return(nil).
				AnyTimes()
			sut.Runtime().SetRuntimeImpl(ctr.ID(), ociRuntimeMock)
		}

		Expect(sb.Stopped()).To(BeFalse())

		// The very first DEL fails. Container stopping must not be
		// skipped because of it: regular container first, then
		// infra, each with its storage stop in post-stop cleanup.
		delErr := errors.New("transient CNI DEL failure")

		cniPluginMock.EXPECT().GetDefaultNetworkName().
			Return("test-network").AnyTimes()

		markStopped := func(_ context.Context, ctr *oci.Container, _ int64) {
			ctr.SetState(&oci.ContainerState{
				State: specs.State{Status: oci.ContainerStateStopped},
			})
		}
		gomock.InOrder(
			cniPluginMock.EXPECT().
				TearDownPodWithContext(gomock.Any(), gomock.Any()).
				Return(delErr),
			ociRuntimeMock.EXPECT().
				StopContainer(gomock.Any(), regularCtr, gomock.Any()).
				Do(markStopped).
				Return(nil),
			runtimeServerMock.EXPECT().
				StopContainer(gomock.Any(), regularCtr.ID()).
				Return(nil),
			ociRuntimeMock.EXPECT().
				StopContainer(gomock.Any(), testContainer, gomock.Any()).
				Do(markStopped).
				Return(nil),
			runtimeServerMock.EXPECT().
				StopContainer(gomock.Any(), testContainer.ID()).
				Return(nil),
		)

		// Attempt 1 is below the deferral bound, so Stop still
		// reports the DEL failure to the kubelet for retry.
		_, err := sut.StopPodSandbox(ctx,
			&types.StopPodSandboxRequest{PodSandboxId: sb.ID()})
		Expect(err).To(MatchError(ContainSubstring(delErr.Error())),
			"first attempt must report the DEL failure, not defer it")

		// But the containers and the sandbox are stopped, the
		// network is not marked stopped, and the netns a DEL retry
		// needs is still there (namespace removal while DEL is
		// pending must keep the netns).
		Expect(regularCtr.State().Status).
			To(Equal(specs.StateStopped))
		Expect(testContainer.State().Status).
			To(Equal(specs.StateStopped))
		Expect(sb.Stopped()).To(BeTrue())
		Expect(sb.NetworkStopped()).To(BeFalse())
		Expect(sb.NetNsPath()).To(Equal(netnsPath),
			"netns must be retained while DEL is pending")
		_, err = os.Stat(netnsPath)
		Expect(err).ToNot(HaveOccurred(),
			"netns path must still exist after a failed first DEL")
	})
})
