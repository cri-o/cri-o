//go:build linux

package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cri-o/ocicni/pkg/ocicni"
	"github.com/google/uuid"
	"go.uber.org/mock/gomock"

	"github.com/cri-o/cri-o/internal/config/nsmgr"
	"github.com/cri-o/cri-o/internal/hostport"
	"github.com/cri-o/cri-o/internal/resourcestore"
	ocicnitypesmock "github.com/cri-o/cri-o/test/mocks/ocicni"
)

type restartPin struct {
	kind nsmgr.NSType
	path string
}

func (p restartPin) Path() string       { return p.path }
func (p restartPin) Type() nsmgr.NSType { return p.kind }
func (p restartPin) Remove() error      { return nil }

func TestNetworkCleanupRestart(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	plugin := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
	s := newNetworkStopTestServer(t, plugin)
	t.Cleanup(s.stopNetworkCleanup)
	sb := newNetworkStopTestSandbox(t)
	sb.Annotations()["kubernetes.io/egress-bandwidth"] = "1M"
	sb.SetPortMappings([]*hostport.PortMapping{{HostPort: 8080, ContainerPort: 80}})

	// Keep real pin names without requiring mounts or elevated privileges.
	id := uuid.NewString()
	net := filepath.Join(s.config.NamespacesDir, "netns", id)
	ipc := filepath.Join(s.config.NamespacesDir, "ipcns", id)
	sb.AddManagedNamespaces([]nsmgr.Namespace{
		restartPin{nsmgr.NETNS, net},
		restartPin{nsmgr.IPCNS, ipc},
	})

	pod, err := s.newPodNetwork(ctx, sb)
	if err != nil {
		t.Fatal(err)
	}

	unavailable := errors.New("CNI unavailable")
	plugin.EXPECT().SetUpPodWithContext(gomock.Any(), pod).Return(nil, unavailable)
	plugin.EXPECT().TearDownPodWithContext(gomock.Any(), pod).Return(unavailable).MinTimes(1)

	record := filepath.Join(s.config.RunRoot, "crio-network-cleanup", sb.ID()+".json")
	cleaner := resourcestore.NewResourceCleaner()
	deleted := false

	cleaner.Add(ctx, "delete sandbox storage", func() error {
		if _, err := os.Stat(record); err != nil {
			t.Errorf("cleanup must be durable before storage deletion: %v", err)
		}

		deleted = true

		return nil
	})

	_, _, err = s.networkStart(ctx, sb, cleaner, sb.RemoveManagedNamespaces)
	if !errors.Is(err, unavailable) {
		t.Fatalf("expected partial ADD failure, got %v", err)
	}

	if err := cleaner.Cleanup(); err != nil {
		t.Fatal(err)
	}

	s.stopNetworkCleanup()

	if !deleted || sb.NetworkStopped() {
		t.Fatal("storage cleanup must proceed while DEL remains pending")
	}

	// A fresh server has no reference to the old sandbox or rollback closure.
	recovered := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
	after := newNetworkStopTestServer(t, recovered)
	after.config.RunRoot = s.config.RunRoot
	after.config.NamespacesDir = s.config.NamespacesDir

	task := after.loadNetworkCleanups(ctx)[sb.ID()]
	if task == nil || task.DELComplete ||
		task.Pins[nsmgr.NETNS] != net || task.Pins[nsmgr.IPCNS] != ipc {
		t.Fatal("restart lost the pending DEL or namespace pins")
	}

	if len(task.Ports) != 1 || *task.Ports[0] != *sb.PortMappings()[0] {
		t.Fatal("restart lost the original host port mapping")
	}

	gomock.InOrder(
		recovered.EXPECT().TearDownPodWithContext(gomock.Any(), pod).Return(unavailable),
		recovered.EXPECT().TearDownPodWithContext(gomock.Any(), pod).Return(nil),
	)

	busy := errors.New("namespace busy")
	task.removeNamespaces = func() error { return busy }

	if err := after.cleanupNetwork(ctx, task); !errors.Is(err, unavailable) {
		t.Fatalf("expected failed DEL, got %v", err)
	}

	if retry := after.loadNetworkCleanups(ctx)[sb.ID()]; retry == nil || retry.DELComplete {
		t.Fatal("failed DEL must remain pending on disk")
	}

	if err := after.cleanupNetwork(ctx, task); !errors.Is(err, busy) {
		t.Fatalf("expected namespace cleanup failure, got %v", err)
	}

	// Reload once more. Missing pins are harmless and DEL must not run again.
	retry := after.loadNetworkCleanups(ctx)[sb.ID()]
	if retry == nil || !retry.DELComplete {
		t.Fatal("namespace failure lost the completed DEL checkpoint")
	}

	if err := after.cleanupNetwork(ctx, retry); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed cleanup record still present: %v", err)
	}
}

func TestNetworkCleanupWriteFailure(t *testing.T) {
	t.Parallel()

	s := &Server{}
	s.config.RunRoot = t.TempDir()

	path := filepath.Join(s.config.RunRoot, "crio-network-cleanup")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	task := &pendingNetworkCleanup{Pod: ocicni.PodNetwork{ID: "test-sandbox-id"}}
	if err := s.saveNetworkCleanup(task); err == nil {
		t.Fatal("failed persistence must be reported to the rollback cleaner")
	}
}

func TestNetworkCleanupRejectsForeignPin(t *testing.T) {
	t.Parallel()

	s := &Server{}
	s.config.RunRoot = t.TempDir()
	s.config.NamespacesDir = t.TempDir()
	name := uuid.NewString()
	netns := filepath.Join(s.config.NamespacesDir, "netns", name)

	task := &pendingNetworkCleanup{
		Pod: ocicni.PodNetwork{ID: "bad-pin", NetNS: netns},
		Pins: map[nsmgr.NSType]string{
			nsmgr.NETNS: netns,
			nsmgr.IPCNS: filepath.Join(s.config.NamespacesDir, "ipcns", uuid.NewString()),
		},
	}
	if err := s.saveNetworkCleanup(task); err != nil {
		t.Fatal(err)
	}

	if got := s.loadNetworkCleanups(t.Context()); len(got) != 0 {
		t.Fatal("replay must not unmount another sandbox's pin")
	}
}

func TestNetworkCleanupFailedRestore(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	plugin := ocicnitypesmock.NewMockCNIPlugin(gomock.NewController(t))
	s := newNetworkStopTestServer(t, plugin)
	sb := newNetworkStopTestSandbox(t)
	pending := make(map[string]*pendingNetworkCleanup)

	if err := s.recordFailedRestore(ctx, sb, pending); err != nil {
		t.Fatal(err)
	}

	task := s.loadNetworkCleanups(ctx)[sb.ID()]
	if task == nil || pending[sb.ID()] == nil || task.removeNamespaces != nil {
		t.Fatal("a failed restore should keep only the original network teardown")
	}

	plugin.EXPECT().TearDownPodWithContext(gomock.Any(), task.Pod).Return(nil)

	if err := s.cleanupNetwork(ctx, task); err != nil {
		t.Fatal(err)
	}

	if len(s.loadNetworkCleanups(ctx)) != 0 {
		t.Fatal("completed DEL was not retired")
	}
}
