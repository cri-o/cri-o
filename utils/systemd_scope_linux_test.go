package utils_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	systemdDbus "github.com/coreos/go-systemd/v22/dbus"
	"go.podman.io/storage/pkg/unshare"

	"github.com/cri-o/cri-o/internal/dbusmgr"
	"github.com/cri-o/cri-o/utils"
)

func TestSystemdScopeCancellationStopsQueuedJob(t *testing.T) {
	if os.Getenv("CRIO_TEST_SYSTEMD") != "1" {
		t.Skip("requires permission to create transient systemd units")
	}

	prefix := fmt.Sprintf("crio-scope-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	blocker := prefix + ".service"
	scope := prefix + ".scope"

	userArgs := []string{}
	if os.Getuid() != 0 {
		userArgs = append(userArgs, "--user")
	}

	command := func(binary string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		return exec.CommandContext(ctx, binary, append(userArgs, args...)...).CombinedOutput()
	}

	t.Cleanup(func() {
		// These uniquely named units and their processes belong only to this test.
		for _, args := range [][]string{
			{"kill", "--kill-whom=all", "--signal=KILL", blocker},
			{"stop", "--no-block", scope, blocker},
			{"reset-failed", scope, blocker},
		} {
			if out, err := command("systemctl", args...); err != nil {
				t.Logf("Cleanup of possibly collected units: %v: %s", err, out)
			}
		}
	})

	if out, err := command(
		"systemd-run",
		"--quiet",
		"--unit="+blocker,
		"--property=DefaultDependencies=no",
		"--property=ExecStop=/bin/sleep 60",
		"/bin/sleep",
		"120",
	); err != nil {
		t.Fatalf("start blocker: %v: %s", err, out)
	}

	if out, err := command("systemctl", "stop", "--no-block", blocker); err != nil {
		t.Fatalf("stop blocker: %v: %s", err, out)
	}

	mgr := dbusmgr.NewDbusConnManager(unshare.IsRootless())

	conn, err := mgr.GetConnection()
	if err != nil {
		t.Fatal(err)
	}

	waitFor := func(description string, ready func(context.Context) (bool, error)) {
		t.Helper()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()

		for {
			ok, err := ready(ctx)
			if err != nil {
				t.Fatal(err)
			}

			if ok {
				return
			}

			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", description)
			case <-ticker.C:
			}
		}
	}
	waitFor("blocker stopping", func(ctx context.Context) (bool, error) {
		state, err := conn.GetUnitPropertyContext(ctx, blocker, "ActiveState")
		if err != nil {
			return false, err
		}

		return state.Value.Value() == "deactivating", nil
	})

	child := exec.Command("/bin/sleep", "120")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("killing test child: %v", err)
		}

		if err := child.Wait(); err != nil {
			if _, ok := errors.AsType[*exec.ExitError](err); !ok {
				t.Errorf("waiting for test child: %v", err)
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)
	go func() {
		result <- utils.RunUnderSystemdScope(ctx, mgr, child.Process.Pid, "", scope, systemdDbus.PropAfter(blocker))
	}()

	waitFor("scope start queued", func(ctx context.Context) (bool, error) {
		jobs, err := conn.ListJobsContext(ctx)
		if err != nil {
			return false, err
		}

		for _, job := range jobs {
			if job.Unit == scope && job.JobType == "start" {
				return true, nil
			}
		}

		return false, nil
	})
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("scope cancellation: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("scope wait ignored cancellation")
	}

	waitFor("scope job removed", func(ctx context.Context) (bool, error) {
		jobs, err := conn.ListJobsContext(ctx)
		if err != nil {
			return false, err
		}

		for _, job := range jobs {
			if job.Unit == scope {
				return false, nil
			}
		}

		return true, nil
	})

	err = utils.RunUnderSystemdScope(ctx, mgr, child.Process.Pid, "", prefix+"-missing.scope")
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "stopping incomplete") {
		t.Fatalf("already-canceled scope creation: %v", err)
	}
}
