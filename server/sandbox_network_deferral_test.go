package server

import (
	"context"
	"errors"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"go.uber.org/mock/gomock"

	ocicnitypesmock "github.com/cri-o/cri-o/test/mocks/ocicni"
)

func TestNetworkStopSixthAttemptAfterDeferralSucceeds(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	pluginMock := ocicnitypesmock.NewMockCNIPlugin(ctrl)
	gomock.InOrder(
		pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
			Return(errors.New("CNI plugin temporarily unavailable")).Times(5),
		pluginMock.EXPECT().TearDownPodWithContext(gomock.Any(), gomock.Any()).
			Return(nil),
	)

	s := newNetworkStopTestServer(t, pluginMock)
	sb := newNetworkStopTestSandbox(t)
	ctx := context.Background()

	for attempt := 1; attempt <= 5; attempt++ {
		if err := s.networkStop(ctx, sb); err == nil {
			t.Fatalf("attempt %d: expected teardown error", attempt)
		}

		if sb.NetworkStopped() {
			t.Fatalf("attempt %d: deferral must not mark network stopped", attempt)
		}
	}

	if got := sb.NetworkStopAttempts(); got != 5 {
		t.Fatalf("attempts = %d, want 5", got)
	}

	if !s.networkCleanupDeferred(sb, errors.New("still failing")) {
		t.Fatal("cleanup must be deferred after five failed attempts")
	}

	if err := s.networkStop(ctx, sb); err != nil {
		t.Fatalf("sixth attempt after plugin recovery: %v", err)
	}

	if !sb.NetworkStopped() {
		t.Fatal("sixth successful DEL must mark network stopped")
	}

	if got := sb.NetworkStopAttempts(); got != 0 {
		t.Fatalf("attempts after success = %d, want 0", got)
	}
}

func TestPermanentCNIDeleteErrorOnlyDefers(t *testing.T) {
	t.Parallel()

	if !isPermanentCNIDeleteError(
		&cnitypes.Error{Code: cnitypes.ErrInvalidNetworkConfig, Msg: "invalid network config"},
	) {
		t.Fatal("invalid network config must classify as permanent until operator fixes it")
	}

	if isPermanentCNIDeleteError(errors.New("delegate timeout")) {
		t.Fatal("untyped delegate errors must not classify as permanent")
	}

	if isPermanentCNIDeleteError(
		&cnitypes.Error{Code: cnitypes.ErrTryAgainLater, Msg: "try again later"},
	) {
		t.Fatal("try-again-later must not classify as permanent")
	}
}
