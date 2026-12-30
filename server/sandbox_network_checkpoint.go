package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/google/uuid"
	"go.podman.io/storage/pkg/ioutils"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/nsmgr"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
)

// RunRoot outlives the daemon, but not a reboot that discards the namespace
// mounts. Do not put these records in the sandbox storage being rolled back.
func (s *Server) networkCleanupDir() string {
	return filepath.Join(s.config.RunRoot, "crio-network-cleanup")
}

func (s *Server) recordFailedRestore(
	ctx context.Context, sb *sandbox.Sandbox, pending map[string]*pendingNetworkCleanup,
) error {
	if sb.HostNetwork() || sb.NetworkStopped() ||
		sb.PodNetwork() == types.PodNetwork_POD_NETWORK_ISOLATED {
		return nil
	}

	pod, err := s.newPodNetwork(ctx, sb)
	if err != nil {
		return err
	}

	// LoadSandbox already releases managed namespaces on error.
	task := newPendingNetworkCleanup(sb, &pod, nil)
	if err := s.saveNetworkCleanup(task); err != nil {
		return err
	}

	pending[sb.ID()] = task

	return nil
}

func (s *Server) saveNetworkCleanup(task *pendingNetworkCleanup) error {
	dir := s.networkCleanupDir()
	if !filepath.IsAbs(dir) || !filepath.IsLocal(task.Pod.ID) ||
		filepath.Base(task.Pod.ID) != task.Pod.ID {
		return errors.New("invalid network cleanup directory or sandbox ID")
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	//nolint:musttag // Preserve the field names of the embedded ocicni and hostport types.
	data, err := json.Marshal(task)
	if err != nil {
		return err
	}

	path := filepath.Join(dir, task.Pod.ID+".json")
	if err := ioutils.AtomicWriteFile(path, data, 0o600); err != nil {
		return err
	}

	task.path = path

	return nil
}

func (s *Server) loadNetworkCleanups(ctx context.Context) map[string]*pendingNetworkCleanup {
	pending := make(map[string]*pendingNetworkCleanup)
	dir := s.networkCleanupDir()

	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Errorf(ctx, "Cannot read pending network cleanups: %v", err)
	}

	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		task, err := s.readNetworkCleanup(filepath.Join(dir, entry.Name()))
		if err != nil {
			log.Errorf(ctx, "Cannot restore network cleanup %s: %v", entry.Name(), err)

			continue
		}

		pending[task.Pod.ID] = task
	}

	return pending
}

func (s *Server) readNetworkCleanup(path string) (*pendingNetworkCleanup, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	task := &pendingNetworkCleanup{path: path}
	//nolint:musttag // Read the original ocicni and hostport types without a second schema.
	if err := json.Unmarshal(data, task); err != nil {
		return nil, err
	}

	if task.Pod.ID == "" || filepath.Base(path) != task.Pod.ID+".json" {
		return nil, errors.New("network cleanup sandbox ID mismatch")
	}

	// Never replay a persisted unmount against an arbitrary path or a
	// process namespace. Linux pinns gives a pod's mounts the same UUID.
	if runtime.GOOS == "linux" && len(task.Pins) != 0 {
		if task.Pod.NetNS == "" || task.Pins[nsmgr.NETNS] != task.Pod.NetNS {
			return nil, errors.New("network cleanup namespace mismatch")
		}

		for kind, pin := range task.Pins {
			switch kind {
			case nsmgr.NETNS, nsmgr.IPCNS, nsmgr.UTSNS, nsmgr.USERNS:
			default:
				return nil, fmt.Errorf("invalid namespace type %q", kind)
			}

			name := filepath.Base(task.Pod.NetNS)
			if uuid.Validate(name) != nil ||
				pin != filepath.Join(s.config.NamespacesDir, string(kind)+"ns", name) {
				return nil, fmt.Errorf("invalid %s namespace pin for %s", kind, task.Pod.ID)
			}
		}
	}

	if len(task.Pins) != 0 {
		task.removeNamespaces = task.removePins
	}

	return task, nil
}

func (task *pendingNetworkCleanup) removePins() error {
	for kind, path := range task.Pins {
		// A previous cleanup may have succeeded for only some of the pins.
		if runtime.GOOS == "linux" {
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			if err != nil {
				return err
			}

			if !info.Mode().IsRegular() {
				return fmt.Errorf("unexpected namespace pin type at %s", path)
			}
		}

		// GetNamespace returns a removable handle even for a stale pin.
		ns, err := nsmgr.GetNamespace(path, kind)
		if err != nil && ns == nil {
			return err
		}

		if err := ns.Remove(); err != nil {
			return err
		}
	}

	return nil
}
