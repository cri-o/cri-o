package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/sirupsen/logrus"
	"go.podman.io/storage/pkg/unshare"
	"golang.org/x/sys/unix"

	"github.com/cri-o/cri-o/internal/criocli"
	"github.com/cri-o/cri-o/internal/storage"
	libconfig "github.com/cri-o/cri-o/pkg/config"
	"github.com/cri-o/cri-o/server"
	"github.com/cri-o/cri-o/utils"
)

type backendRecord struct {
	Backend         libconfig.ImageBackend      `json:"backend"`
	Native          libconfig.NativeStoreConfig `json:"native"`
	Root            string                      `json:"root"`
	RunRoot         string                      `json:"runroot"`
	Images          string                      `json:"imagestore"`
	Driver          string                      `json:"driver"`
	Options         []string                    `json:"options"`
	Listen          string                      `json:"listen"`
	Policy          string                      `json:"policy"`
	Policies        string                      `json:"policies"`
	Registries      string                      `json:"registries"`
	RegistryDropIns string                      `json:"registryDropIns"`
	SELinux         *bool                       `json:"selinux,omitempty"`
}

type backendSession struct {
	lock         *os.File
	path         string
	instanceLock *os.File
	instancePath string
	instanceTemp string
	native       *storage.NativeServices
	skipRecord   bool
}

const defaultBackendStateRoot = "/var/lib/crio"

func openBackendSession(
	ctx context.Context,
	cfg *libconfig.Config,
) (_ *backendSession, retErr error) {
	backend, err := cfg.ResolveImageBackend()
	if err != nil {
		return nil, err
	}

	session, previous, err := lockConfiguredBackendState(
		cfg, backend, defaultBackendStateRoot, unshare.IsRootless(),
	)
	if err != nil {
		return nil, err
	}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, session.close())
		}
	}()

	needsTeardown := previous != nil && previous.Backend != backend
	if previous == nil && backend == libconfig.ImageBackendNative {
		previous, needsTeardown, err = unrecordedLegacyBackend(cfg)
		if err != nil {
			return nil, err
		}
	}

	if previous == nil || previous.Backend == backend {
		return session, nil
	}

	source := previous.configForTeardown(cfg)
	if backend == libconfig.ImageBackendNative {
		warnings, err := criocli.CheckNativePreflight(source, cfg)
		if err != nil {
			return nil, fmt.Errorf("preflight before switching image backend: %w", err)
		}

		for _, warning := range warnings {
			logrus.Warn(warning)
		}
	}

	if needsTeardown {
		if session.instancePath != "" {
			if err := session.prepareInstanceRecord(backendRecordFor(cfg, backend)); err != nil {
				return nil, fmt.Errorf("prepare backend instance record before teardown: %w", err)
			}
		}

		if backend == libconfig.ImageBackendNative {
			session.native, err = storage.NewNativeMigrationServices(ctx, cfg)
			if err != nil {
				return nil, fmt.Errorf("open target native storage before teardown: %w", err)
			}
		}

		if err := teardownPreviousBackend(ctx, previous.Listen, source); err != nil {
			return nil, err
		}
	}

	return session, nil
}

func lockConfiguredBackendState(
	cfg *libconfig.Config, backend libconfig.ImageBackend, defaultRoot string, rootless bool,
) (_ *backendSession, _ *backendRecord, retErr error) {
	if rootless && backend == libconfig.ImageBackendNative {
		return nil, nil, errors.New("native storage requires root")
	}

	dir, err := filepath.Abs(filepath.Dir(cfg.Listen))
	if err != nil {
		return nil, nil, err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("create socket directory: %w", err)
	}

	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, nil, err
	}

	socket := filepath.Join(dir, filepath.Base(cfg.Listen))
	key := digest.FromString(socket).Encoded()

	instanceLock, err := openBackendLock(filepath.Join(dir, ".crio-backend-"+key+".lock"))
	if err != nil {
		return nil, nil, err
	}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, instanceLock.Close())
		}
	}()

	if err := flockBackend(instanceLock, unix.LOCK_EX); err != nil {
		return nil, nil, err
	}

	if err := libconfig.RemoveUnusedSocket(socket); err != nil {
		return nil, nil, err
	}

	if rootless {
		// Rootless legacy startup only owns its socket and storage paths.
		return &backendSession{lock: instanceLock, skipRecord: true}, nil, nil
	}

	root := cfg.NativeStore.Root
	if backend == libconfig.ImageBackendLegacy && root == "" {
		root = defaultRoot
	}

	shareUnrecorded := backend == libconfig.ImageBackendLegacy &&
		filepath.Clean(root) == defaultRoot

	session, previous, err := lockBackendState(root, shareUnrecorded)
	if err != nil {
		return nil, nil, err
	}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, session.close())
		}
	}()

	path := filepath.Join(defaultRoot, "backend-instances", key)

	record, err := readBackendRecord(path)
	if err != nil {
		return nil, nil, err
	}

	// The per-socket record survives removal of the native configuration.
	// Fall back to the original marker for stores written by older daemons.
	if record != nil {
		if err := validateBackendMarkerAgreement(root, socket, previous, record); err != nil {
			return nil, nil, err
		}

		previous = record
	}

	if record != nil || backend == libconfig.ImageBackendNative {
		session.instancePath = path
	}

	session.instanceLock = instanceLock

	return session, previous, nil
}

func validateBackendMarkerAgreement(root, socket string, store, instance *backendRecord) error {
	if store == nil || store.Backend == instance.Backend || store.Listen == "" ||
		store.Listen == instance.Listen || instance.Native.Root == "" {
		return nil
	}

	storeDir, err := os.Stat(root)
	if err != nil {
		return err
	}

	instanceDir, err := os.Stat(instance.Native.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if !os.SameFile(storeDir, instanceDir) {
		return nil
	}

	oldDir, err := filepath.Abs(filepath.Dir(store.Listen))
	if err != nil {
		return err
	}

	oldDir, err = filepath.EvalSymlinks(oldDir)
	if err == nil && filepath.Join(oldDir, filepath.Base(store.Listen)) == socket {
		// An interrupted publication can leave the same instance's older store marker.
		return nil
	}

	return fmt.Errorf(
		"backend records for sockets %s and %s disagree about storage root %s",
		socket,
		store.Listen,
		root,
	)
}

func lockBackendState(
	root string, shareUnrecorded bool,
) (_ *backendSession, _ *backendRecord, retErr error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) == "/" {
		return nil, nil, fmt.Errorf("invalid native backend state root %q", root)
	}

	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, nil, err
	}

	lock, err := openBackendLock(filepath.Join(root, "backend.lock"))
	if err != nil {
		return nil, nil, err
	}

	session := &backendSession{lock: lock, path: filepath.Join(root, "backend")}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, session.close())
		}
	}()

	mode := unix.LOCK_EX
	if shareUnrecorded {
		mode = unix.LOCK_SH
	}

	if err := flockBackend(lock, mode); err != nil {
		return nil, nil, err
	}

	previous, err := readBackendRecord(session.path)
	if err != nil {
		return nil, nil, err
	}

	if !shareUnrecorded {
		return session, previous, nil
	}

	if previous == nil {
		// Independent legacy instances can share the default state lock.
		// A native switch needs the exclusive lock even before a record exists.
		session.skipRecord = true

		return session, nil, nil
	}

	if err := flockBackend(lock, unix.LOCK_EX); err != nil {
		return nil, nil, err
	}

	// Linux can drop the shared lock before granting the exclusive lock.
	previous, err = readBackendRecord(session.path)

	return session, previous, err
}

func openBackendLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}

	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}

	if !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("invalid backend lock %s", path), file.Close())
	}

	return file, nil
}

func flockBackend(lock *os.File, mode int) error {
	if err := unix.Flock(int(lock.Fd()), mode|unix.LOCK_NB); err != nil {
		return fmt.Errorf("another CRI-O instance holds the backend lock: %w", err)
	}

	return nil
}

func (s *backendSession) close() error {
	if s == nil {
		return nil
	}

	err := errors.Join(s.native.Close(), s.lock.Close())
	if s.instanceTemp != "" {
		err = errors.Join(err, os.Remove(s.instanceTemp))
	}

	if s.instanceLock != nil {
		err = errors.Join(err, s.instanceLock.Close())
	}

	return err
}

func (s *backendSession) takeNativeServices() *storage.NativeServices {
	if s == nil {
		return nil
	}

	native := s.native
	s.native = nil

	return native
}

func readBackendRecord(path string) (*backendRecord, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	const maxRecordSize = 1 << 20

	if !info.Mode().IsRegular() || info.Size() > maxRecordSize {
		return nil, fmt.Errorf("invalid image backend record %s", path)
	}

	record := new(backendRecord)

	decoder := json.NewDecoder(io.LimitReader(file, maxRecordSize+1))
	if err := decoder.Decode(record); err != nil {
		return nil, fmt.Errorf("read previous image backend: %w", err)
	}

	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing data in image backend record %s", path)
	}

	switch record.Backend {
	case libconfig.ImageBackendLegacy, libconfig.ImageBackendNative:
		return record, nil
	default:
		return nil, fmt.Errorf("invalid recorded image backend %q", record.Backend)
	}
}

func backendRecordFor(cfg *libconfig.Config, backend libconfig.ImageBackend) *backendRecord {
	confinement := backend == libconfig.ImageBackendLegacy && cfg.SELinux

	return &backendRecord{
		Backend:         backend,
		Native:          cfg.NativeStore,
		Root:            cfg.Root,
		RunRoot:         cfg.RunRoot,
		Images:          cfg.ImageStore,
		Driver:          cfg.Storage,
		Options:         cfg.StorageOptions,
		Listen:          cfg.Listen,
		Policy:          cfg.SignaturePolicyPath,
		Policies:        cfg.SignaturePolicyDir,
		Registries:      cfg.SystemContext.SystemRegistriesConfPath,
		RegistryDropIns: cfg.SystemContext.SystemRegistriesConfDirPath,
		SELinux:         &confinement,
	}
}

func (s *backendSession) record(cfg *libconfig.Config) error {
	if s == nil || s.skipRecord && s.instancePath == "" {
		return nil
	}

	backend, err := cfg.ResolveImageBackend()
	if err != nil {
		return err
	}

	record := backendRecordFor(cfg, backend)

	if s.instancePath != "" {
		if s.instanceTemp == "" {
			if err := s.prepareInstanceRecord(record); err != nil {
				return err
			}
		}

		if err := os.Rename(s.instanceTemp, s.instancePath); err != nil {
			return err
		}

		s.instanceTemp = ""
		if err := utils.SyncParent(s.instancePath); err != nil {
			return err
		}
	}

	if s.skipRecord {
		return nil
	}

	return writeBackendRecord(s.path, record)
}

func (s *backendSession) prepareInstanceRecord(record *backendRecord) error {
	dir := filepath.Dir(s.instancePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	temp, err := stageBackendRecord(dir, record)
	if err != nil {
		return err
	}

	s.instanceTemp = temp

	// The native root may be elsewhere, so sync any newly created tracking directories.
	return errors.Join(utils.SyncParent(dir), utils.SyncParent(filepath.Dir(dir)))
}

func writeBackendRecord(path string, record *backendRecord) error {
	temp, err := stageBackendRecord(filepath.Dir(path), record)
	if err != nil {
		return err
	}

	if err := os.Rename(temp, path); err != nil {
		return errors.Join(err, os.Remove(temp))
	}

	return utils.SyncParent(path)
}

func stageBackendRecord(dir string, record *backendRecord) (_ string, retErr error) {
	file, err := os.CreateTemp(dir, ".backend-")
	if err != nil {
		return "", err
	}

	defer func() {
		if retErr != nil {
			_ = os.Remove(file.Name())
		}
	}()

	if err := json.NewEncoder(file).Encode(record); err != nil {
		return "", errors.Join(err, file.Close())
	}

	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return "", err
	}

	return file.Name(), nil
}

func unrecordedLegacyBackend(cfg *libconfig.Config) (*backendRecord, bool, error) {
	legacy := *cfg
	legacy.ImageBackend = libconfig.ImageBackendLegacy

	if err := criocli.ResolveLegacyPreflightStorage(&legacy); err != nil {
		return nil, false, err
	}

	legacyContext := cfg.LegacyRegistryContext()
	legacy.SystemContext = &legacyContext

	record := backendRecordFor(&legacy, libconfig.ImageBackendLegacy)

	for _, path := range []string{legacy.Root, legacy.RunRoot} {
		used, err := legacyHasCRIORecords(path)
		if err != nil {
			return nil, false, err
		}

		if used {
			return record, true, nil
		}
	}

	return record, false, nil
}

func legacyHasCRIORecords(root string) (bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, err
	}

	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), "-containers") {
			continue
		}

		for _, name := range []string{"containers.json", "volatile-containers.json"} {
			found, err := legacyContainerFileHasCRIORecords(filepath.Join(root, entry.Name(), name))
			if err != nil {
				return false, err
			}

			if found {
				return true, nil
			}
		}
	}

	return false, nil
}

func legacyContainerFileHasCRIORecords(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	var records []struct {
		Metadata string `json:"metadata"`
	}

	if err := json.Unmarshal(data, &records); err != nil {
		return false, fmt.Errorf("read legacy container records in %s: %w", path, err)
	}

	for _, record := range records {
		var metadata storage.RuntimeContainerMetadata
		if json.Unmarshal([]byte(record.Metadata), &metadata) == nil &&
			storage.IsCrioContainer(&metadata) {
			return true, nil
		}
	}

	return false, nil
}

func (previous *backendRecord) configForTeardown(target *libconfig.Config) *libconfig.Config {
	source := *target
	source.ImageBackend = previous.Backend
	source.NativeStore = previous.Native
	source.Root, source.RunRoot, source.ImageStore = previous.Root, previous.RunRoot, previous.Images
	source.Storage, source.StorageOptions = previous.Driver, previous.Options
	source.SignaturePolicyPath, source.SignaturePolicyDir = previous.Policy, previous.Policies
	sys := *target.SystemContext
	sys.SystemRegistriesConfPath, sys.SystemRegistriesConfDirPath = previous.Registries, previous.RegistryDropIns
	source.SystemContext = &sys
	source.InternalRepair, source.InternalWipe, source.CleanShutdownFile = false, false, ""
	source.EnablePodEvents = false

	if previous.Backend == libconfig.ImageBackendNative {
		// Native never created confined workloads, including when a
		// daemon with a disabled SELinux host accepted selinux=true.
		source.SELinux = false
	} else if previous.SELinux != nil {
		source.SELinux = *previous.SELinux
	}

	return &source
}

func teardownPreviousBackend(ctx context.Context, listen string, source *libconfig.Config) error {
	if listen != "" {
		if conn, err := net.DialTimeout("unix", listen, time.Second); err == nil {
			conn.Close()

			return errors.New("stop the previous CRI-O daemon before switching the image backend")
		}
	}

	if err := source.NetworkConfig.Validate(true); err != nil {
		return err
	}

	return server.TeardownStorage(ctx, source)
}
