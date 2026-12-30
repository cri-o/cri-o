package server

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"go.uber.org/mock/gomock"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/pkg/config"
	ocicnitypesmock "github.com/cri-o/cri-o/test/mocks/ocicni"
)

func newNetworkStopTestSandbox(t *testing.T) *sandbox.Sandbox {
	t.Helper()

	builder := sandbox.NewBuilder()
	builder.SetCreatedAt(time.Now())
	builder.SetID("test-sandbox-id")

	if err := builder.SetCRISandbox(
		"test-sandbox-id",
		map[string]string{},
		map[string]string{},
		&types.PodSandboxMetadata{
			Name:      "test-pod",
			Namespace: "test-namespace",
			Uid:       "test-uid",
		},
	); err != nil {
		t.Fatalf("SetCRISandbox: %v", err)
	}

	builder.SetNamespace("test-namespace")
	builder.SetName("k8s_test-pod_test-namespace_test-uid_0")
	builder.SetKubeName("test-pod")
	builder.SetLogDir(t.TempDir())
	builder.SetShmPath(t.TempDir())
	builder.SetProcessLabel("")
	builder.SetMountLabel("")
	builder.SetCgroupParent("")
	builder.SetPrivileged(false)
	builder.SetRuntimeHandler("")
	builder.SetResolvPath("")
	builder.SetHostname("")
	builder.SetPortMappings([]*hostport.PortMapping{})
	builder.SetHostNetwork(false)
	builder.SetUsernsMode("")
	builder.SetPodLinuxOverhead(&types.LinuxContainerResources{})
	builder.SetPodLinuxResources(&types.LinuxContainerResources{})

	sb, err := builder.GetSandbox()
	if err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}

	return sb
}

func newNetworkStopTestServer(t *testing.T, pluginMock *ocicnitypesmock.MockCNIPlugin) *Server {
	t.Helper()

	pluginMock.EXPECT().GetDefaultNetworkName().Return("test-network").AnyTimes()
	pluginMock.EXPECT().Status().Return(nil).AnyTimes()
	pluginMock.EXPECT().StatusWithContext(gomock.Any()).Return(nil).AnyTimes()
	pluginMock.EXPECT().Shutdown().Return(nil).AnyTimes()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	if err := cfg.SetCNIPlugin(pluginMock); err != nil {
		t.Fatalf("SetCNIPlugin: %v", err)
	}

	return &Server{
		config:          *cfg,
		hostportManager: hostport.NewNoopHostportManager(),
	}
}

func TestNetworkStopValidNetNSFailureRetries(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("valid netns fixture uses /proc/self/ns/net")
	}

	ctrl := gomock.NewController(t)
	pluginMock := ocicnitypesmock.NewMockCNIPlugin(ctrl)
	gomock.InOrder(
		pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
			Return(errors.New("transient CNI DEL failure")),
		pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
			Return(nil),
	)

	s := newNetworkStopTestServer(t, pluginMock)

	sb := newNetworkStopTestSandbox(t)
	if err := sb.NetNsJoin("/proc/self/ns/net"); err != nil {
		t.Fatalf("NetNsJoin: %v", err)
	}

	ctx := context.Background()

	if err := s.networkStop(ctx, sb); err == nil {
		t.Fatal("expected first networkStop to return teardown error")
	}

	if sb.NetworkStopped() {
		t.Fatal("failed CNI DEL must not mark network stopped")
	}

	if err := s.networkStop(ctx, sb); err != nil {
		t.Fatalf("retry networkStop: %v", err)
	}

	if !sb.NetworkStopped() {
		t.Fatal("successful retry must mark network stopped")
	}
}

func TestNetworkStopMissingNetNSFailureRetries(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	pluginMock := ocicnitypesmock.NewMockCNIPlugin(ctrl)
	gomock.InOrder(
		pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
			Return(errors.New("transient delegate failure")),
		pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
			Return(nil),
	)

	s := newNetworkStopTestServer(t, pluginMock)
	sb := newNetworkStopTestSandbox(t)
	ctx := context.Background()

	if err := s.networkStop(ctx, sb); err == nil {
		t.Fatal("expected first networkStop to return teardown error")
	}

	if sb.NetworkStopped() {
		t.Fatal("failed CNI DEL with missing netns must not mark network stopped")
	}

	if err := s.networkStop(ctx, sb); err != nil {
		t.Fatalf("retry networkStop: %v", err)
	}

	if !sb.NetworkStopped() {
		t.Fatal("successful retry must mark network stopped")
	}
}

func TestNetworkStopPersistentFailureKeepsRetryable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	pluginMock := ocicnitypesmock.NewMockCNIPlugin(ctrl)
	pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
		Return(errors.New("CNI DEL still failing")).Times(3)

	s := newNetworkStopTestServer(t, pluginMock)
	sb := newNetworkStopTestSandbox(t)
	ctx := context.Background()

	for i := range 3 {
		if err := s.networkStop(ctx, sb); err == nil {
			t.Fatalf("attempt %d: expected error", i)
		}

		if sb.NetworkStopped() {
			t.Fatalf("attempt %d: network must stay retryable", i)
		}
	}
}

func TestNetworkStopSuccessMarksStoppedOnce(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	pluginMock := ocicnitypesmock.NewMockCNIPlugin(ctrl)
	pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
		Return(nil).Times(1)

	s := newNetworkStopTestServer(t, pluginMock)
	sb := newNetworkStopTestSandbox(t)
	ctx := context.Background()

	if err := s.networkStop(ctx, sb); err != nil {
		t.Fatalf("networkStop: %v", err)
	}

	if !sb.NetworkStopped() {
		t.Fatal("successful teardown must mark network stopped")
	}

	if err := s.networkStop(ctx, sb); err != nil {
		t.Fatalf("second networkStop: %v", err)
	}
}

func TestNetworkStopBeyondDeferralStillAttemptsDEL(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	pluginMock := ocicnitypesmock.NewMockCNIPlugin(ctrl)
	pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
		Return(errors.New("CNI DEL still failing")).Times(7)

	s := newNetworkStopTestServer(t, pluginMock)
	sb := newNetworkStopTestSandbox(t)
	ctx := context.Background()

	for attempt := 1; attempt <= 7; attempt++ {
		if err := s.networkStop(ctx, sb); err == nil {
			t.Fatalf("attempt %d: expected error", attempt)
		}

		if sb.NetworkStopped() {
			t.Fatalf("attempt %d: network must remain retryable", attempt)
		}
	}
}
