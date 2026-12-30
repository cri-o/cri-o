//go:build linux

package hostport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	utiliptables "github.com/cri-o/cri-o/internal/iptables"
)

func TestHostportRemoveCommandDeadline(t *testing.T) {
	for _, stalled := range []string{"iptables-save", "iptables-restore"} {
		t.Run(stalled, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)

			started := filepath.Join(dir, "started")
			t.Setenv("STARTED", started)

			mapping := &PortMapping{HostPort: 8080, Protocol: "TCP"}
			chain := getHostportChain(kubeHostportChainPrefix, "pod", mapping)

			writeCommand := func(name, script string) {
				t.Helper()

				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			writeCommand("iptables", "echo 'iptables v1.8.9'")
			writeCommand("iptables-save", fmt.Sprintf("echo '*nat\n:%s - [0:0]\nCOMMIT'", chain))
			// The subprocess keeps stdout and stderr open after the shell is
			// killed. It exits when the test removes the temporary directory.
			writeCommand(stalled, `
(
	: > "$STARTED"
	while [ -e "$STARTED" ]; do /bin/sleep 0.05; done
) &
wait`)

			ipt, err := newHostportManagerIPTables(t.Context(), utiliptables.ProtocolIPv4)
			if err != nil {
				t.Fatal(err)
			}

			manager := newMetaHostportManagerInternal(ipt, nil, nil, nil)

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				done <- manager.Remove(ctx, "pod", []*PortMapping{mapping})
			}()

			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Remove returned %v, want deadline exceeded", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("cleanup blocked on %s or its inherited pipes", stalled)
			}

			if _, err := os.Stat(started); err != nil {
				t.Fatalf("%s did not run: %v", stalled, err)
			}
		})
	}
}

func TestHostportRemoveWhileBusy(t *testing.T) {
	ipt := &hostportManagerIPTables{iptables: newFakeIPTables()}
	if err := ipt.mu.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer ipt.mu.unlock()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- ipt.Remove(ctx, "pod", nil)
	}()

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Remove returned %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup still waiting for the hostport lock after cancellation")
	}
}
