package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.podman.io/image/v5/types"
	"golang.org/x/sys/unix"

	"github.com/cri-o/cri-o/pkg/config"
)

func TestUnrecordedLegacyBackendSharesLockAndBlocksNativeSwitch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for range 2 {
		legacy, _, err := lockBackendState(root, true)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := legacy.close(); err != nil {
				t.Error(err)
			}
		})

		if !legacy.skipRecord {
			t.Fatal("unrecorded legacy startup would overwrite a shared record")
		}
	}

	if _, _, err := lockBackendState(root, false); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("exclusive switch with active legacy daemons returned %v", err)
	}

	switching, _, err := lockBackendState(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := switching.close(); err != nil {
			t.Error(err)
		}
	})

	if _, _, err := lockBackendState(
		filepath.Dir(switching.path),
		true,
	); !errors.Is(
		err,
		unix.EWOULDBLOCK,
	) {
		t.Fatalf("legacy startup during a first switch returned %v", err)
	}
}

func TestUnrecordedLegacyBackendUsesConfiguredStoragePaths(t *testing.T) {
	dir := t.TempDir()
	graphRoot := filepath.Join(dir, "legacy-graph")
	runRoot := filepath.Join(dir, "legacy-run")
	containerDir := filepath.Join(graphRoot, "overlay-containers")

	if err := os.MkdirAll(containerDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(containerDir, "volatile-containers.json"),
		[]byte(`[{"metadata":"{\"pod-name\":\"sandbox\",\"pod-id\":\"id\"}"}]`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	conf := filepath.Join(dir, "storage.conf")
	data := fmt.Sprintf(
		"[storage]\ndriver = \"overlay\"\ngraphroot = %q\nrunroot = %q\n",
		graphRoot,
		runRoot,
	)

	if err := os.WriteFile(conf, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONTAINERS_STORAGE_CONF", conf)

	cfg := &config.Config{
		RootConfig: config.RootConfig{ImageBackend: config.ImageBackendNative},
	}
	cfg.SystemContext = &types.SystemContext{}

	record, needsTeardown, err := unrecordedLegacyBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}

	if !needsTeardown || record == nil || record.Backend != config.ImageBackendLegacy ||
		record.Root != graphRoot || record.RunRoot != runRoot {
		t.Fatalf("unexpected previous backend record: %+v", record)
	}
}

func TestBackendInstanceRecordSurvivesCustomRootRemoval(t *testing.T) {
	t.Parallel()

	defaultRoot := t.TempDir()
	listen := filepath.Join(t.TempDir(), "crio.sock")
	native := &config.Config{
		RootConfig: config.RootConfig{ImageBackend: config.ImageBackendNative},
		APIConfig:  config.APIConfig{Listen: listen},
		NativeStore: config.NativeStoreConfig{
			Root:       t.TempDir(),
			RunRoot:    t.TempDir(),
			ImageStore: t.TempDir(),
		},
	}
	native.SystemContext = &types.SystemContext{}

	legacy := &config.Config{
		RootConfig: config.RootConfig{ImageBackend: config.ImageBackendLegacy},
		APIConfig:  config.APIConfig{Listen: listen},
		NativeStore: config.NativeStoreConfig{
			Root: defaultRoot,
		},
	}
	legacy.SystemContext = &types.SystemContext{}

	first, previous, err := lockConfiguredBackendState(
		native,
		config.ImageBackendNative,
		defaultRoot,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}

	if previous != nil {
		t.Fatalf("found backend before first startup: %+v", previous)
	}

	if err := first.record(native); err != nil {
		t.Fatal(err)
	}

	if _, _, err := lockConfiguredBackendState(
		legacy,
		config.ImageBackendLegacy,
		defaultRoot,
		false,
	); !errors.Is(
		err,
		unix.EWOULDBLOCK,
	) {
		t.Fatalf("backend change with the same active socket returned %v", err)
	}

	if err := first.close(); err != nil {
		t.Fatal(err)
	}

	second, previous, err := lockConfiguredBackendState(
		legacy,
		config.ImageBackendLegacy,
		defaultRoot,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}

	if previous == nil || previous.Backend != config.ImageBackendNative ||
		previous.Native.Root != native.NativeStore.Root || previous.Native.RunRoot != native.NativeStore.RunRoot ||
		previous.Native.ImageStore != native.NativeStore.ImageStore {
		t.Fatalf(
			"failed to find the previous native store after configuration removal: %+v",
			previous,
		)
	}

	legacyMarker := backendRecordFor(legacy, config.ImageBackendLegacy)
	if err := second.prepareInstanceRecord(legacyMarker); err != nil {
		t.Fatal(err)
	}

	published, err := readBackendRecord(second.instancePath)
	if err != nil {
		t.Fatal(err)
	}

	if published == nil || published.Backend != config.ImageBackendNative {
		t.Fatalf("preparing the legacy record replaced the active record: %+v", published)
	}

	stagedPath := second.instanceTemp
	if err := second.record(legacy); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(stagedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the staged record to be renamed into place: %v", err)
	}

	if err := second.close(); err != nil {
		t.Fatal(err)
	}

	third, previous, err := lockConfiguredBackendState(
		native,
		config.ImageBackendNative,
		defaultRoot,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer third.close()

	if previous == nil || previous.Backend != config.ImageBackendLegacy {
		t.Fatalf("a stale native-root marker superseded the latest instance record: %+v", previous)
	}
}

func TestRootlessLegacyUsesWritableInstanceLock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	unusableRoot := filepath.Join(dir, "unusable-root")
	if err := os.WriteFile(unusableRoot, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		APIConfig:   config.APIConfig{Listen: filepath.Join(dir, "first.sock")},
		NativeStore: config.NativeStoreConfig{Root: unusableRoot},
	}

	first, _, err := lockConfiguredBackendState(cfg, config.ImageBackendLegacy, unusableRoot, true)
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()

	if err := first.record(cfg); err != nil {
		t.Fatal(err)
	}

	if _, _, err := lockConfiguredBackendState(
		cfg,
		config.ImageBackendLegacy,
		unusableRoot,
		true,
	); !errors.Is(
		err,
		unix.EWOULDBLOCK,
	) {
		t.Fatalf("parallel startup using the same socket returned %v", err)
	}

	cfg.Listen = filepath.Join(dir, "second.sock")

	second, _, err := lockConfiguredBackendState(cfg, config.ImageBackendLegacy, unusableRoot, true)
	if err != nil {
		t.Fatal(err)
	}

	if err := second.close(); err != nil {
		t.Fatal(err)
	}
}

func TestBackendInstanceLockGuardsSocketCleanup(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cfg := &config.Config{
		APIConfig: config.APIConfig{Listen: filepath.Join(root, "socket-dir", "crio.sock")},
	}

	first, _, err := lockConfiguredBackendState(cfg, config.ImageBackendLegacy, root, true)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(cfg.Listen, nil, 0o600); err != nil {
		first.close()
		t.Fatal(err)
	}

	_, _, err = lockConfiguredBackendState(cfg, config.ImageBackendLegacy, root, true)
	if !errors.Is(err, unix.EWOULDBLOCK) {
		first.close()
		t.Fatalf("second startup with the same socket returned %v", err)
	}

	if _, err := os.Stat(cfg.Listen); err != nil {
		first.close()
		t.Fatalf("startup without the instance lock touched the socket path: %v", err)
	}

	if err := first.close(); err != nil {
		t.Fatal(err)
	}

	second, _, err := lockConfiguredBackendState(cfg, config.ImageBackendLegacy, root, true)
	if err != nil {
		t.Fatal(err)
	}

	defer second.close()

	if _, err := os.Stat(cfg.Listen); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected startup holding the instance lock to remove the unused socket: %v", err)
	}
}

func TestBackendInstanceRecordAbortKeepsActiveRecord(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	session, _, err := lockBackendState(root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()

	session.instancePath = filepath.Join(root, "record")

	nativeMarker := &backendRecord{Backend: config.ImageBackendNative}
	if err := writeBackendRecord(session.instancePath, nativeMarker); err != nil {
		t.Fatal(err)
	}

	legacyMarker := &backendRecord{Backend: config.ImageBackendLegacy}
	if err := session.prepareInstanceRecord(legacyMarker); err != nil {
		t.Fatal(err)
	}

	stagedPath := session.instanceTemp
	if err := session.close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(stagedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the abandoned record to be removed: %v", err)
	}

	active, err := readBackendRecord(session.instancePath)
	if err != nil {
		t.Fatal(err)
	}

	if active == nil || active.Backend != config.ImageBackendNative {
		t.Fatalf("aborted stage changed the active record: %+v", active)
	}
}

func TestBackendMarkerAgreementAcrossSocketsAndStores(t *testing.T) {
	t.Parallel()

	root, socketDir := t.TempDir(), t.TempDir()
	socket := filepath.Join(socketDir, "crio.sock")
	otherSocket := filepath.Join(socketDir, "other.sock")

	aliasDir := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(socketDir, aliasDir); err != nil {
		t.Fatal(err)
	}

	store := &backendRecord{Backend: config.ImageBackendLegacy, Listen: otherSocket}

	instance := &backendRecord{
		Backend: config.ImageBackendNative,
		Listen:  socket,
		Native:  config.NativeStoreConfig{Root: root},
	}
	if err := validateBackendMarkerAgreement(root, socket, store, instance); err == nil {
		t.Fatal("accepted conflicting records for the same store and different sockets")
	}

	if err := validateBackendMarkerAgreement(t.TempDir(), socket, store, instance); err != nil {
		t.Fatalf("a conflicting backend in an independent store blocked startup: %v", err)
	}

	store.Listen = filepath.Join(aliasDir, filepath.Base(socket))
	if err := validateBackendMarkerAgreement(root, socket, store, instance); err != nil {
		t.Fatalf("an older store marker for the same socket blocked recovery: %v", err)
	}
}

func TestBackendTeardownUsesSourceSELinux(t *testing.T) {
	t.Parallel()

	target := &config.Config{SystemContext: &types.SystemContext{}}

	previous := backendRecordFor(target, config.ImageBackendLegacy)

	target.SELinux = true
	if previous.configForTeardown(target).SELinux {
		t.Fatal("disabled source confinement was replaced with the target setting")
	}

	previous = backendRecordFor(target, config.ImageBackendLegacy)
	target.SELinux = false

	if !previous.configForTeardown(target).SELinux {
		t.Fatal("enabled source confinement was replaced with the target setting")
	}

	target.SELinux = true

	oldNative := &backendRecord{Backend: config.ImageBackendNative}
	if oldNative.configForTeardown(target).SELinux {
		t.Fatal("an old native record inherited unsupported confinement")
	}

	native := backendRecordFor(target, config.ImageBackendNative)
	if native.SELinux == nil || *native.SELinux {
		t.Fatal(
			"native source recorded configured SELinux instead of effective disabled confinement",
		)
	}
}
