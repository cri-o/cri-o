package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	rspec "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/cri-o/cri-o/utils/cmdrunner"
)

// UnrestoredWorkloadCleanup returns the stopped-workload cleanup method from
// the restored sandbox. Unknown and VM runtimes need the original container state.
func (r *Runtime) UnrestoredWorkloadCleanup(
	infraID string,
) func(context.Context, string, string) error {
	impl, _ := r.lookupRuntimeImpl(infraID)
	switch runtime := impl.(type) {
	case *runtimeOCI:
		return runtime.deleteUnrestoredWorkload
	case *runtimePod:
		return runtime.oci.deleteUnrestoredWorkload
	default:
		return nil
	}
}

func (r *runtimeOCI) deleteUnrestoredWorkload(ctx context.Context, id, bundle string) error {
	status, err := r.recoveryCommand(ctx, "state", id)
	if err != nil {
		var exitErr *exec.ExitError

		if errors.As(err, &exitErr) && runtimeStateAbsent(id, string(exitErr.Stderr)) {
			return nil
		}

		return fmt.Errorf("read runtime state for %s: %w", id, err)
	}

	var state rspec.State
	if err := json.Unmarshal(status, &state); err != nil {
		return fmt.Errorf("decode runtime state for %s: %w", id, err)
	}

	if state.ID != id || filepath.Clean(state.Bundle) != filepath.Clean(bundle) {
		return fmt.Errorf("runtime state for %s does not match bundle %s", id, bundle)
	}

	if state.Status != rspec.StateStopped {
		return fmt.Errorf("runtime state for %s is %q", id, state.Status)
	}

	if _, err := r.recoveryCommand(ctx, "delete", id); err != nil {
		return fmt.Errorf("delete stopped runtime state for %s: %w", id, err)
	}

	return nil
}

func (r *runtimeOCI) recoveryCommand(ctx context.Context, verb, id string) ([]byte, error) {
	const commandTimeout = 10 * time.Second

	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	args := append(r.defaultRuntimeArgs(), verb, id)
	cmd := cmdrunner.CommandContext(ctx, r.handler.RuntimePath, args...)
	cmd.WaitDelay = time.Second
	r.prepareEnv(cmd, false)

	return cmd.Output()
}

func runtimeStateAbsent(id, message string) bool {
	// runc and crun use different messages when the container no longer exists.
	return strings.Contains(message, "container does not exist") ||
		strings.Contains(message, "container `"+id+"` does not exist")
}
