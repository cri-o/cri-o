package server

import (
	"context"
	"errors"
	"os"
	"testing"

	"go.podman.io/storage/pkg/unshare"

	"github.com/cri-o/cri-o/internal/dbusmgr"
)

func TestHostShuttingDownCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := hostShuttingDown(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("query with canceled context: %v", err)
	}
}

func TestHostShuttingDownReconnect(t *testing.T) {
	if os.Getenv("CRIO_TEST_SYSTEMD") != "1" {
		t.Skip("requires a systemd D-Bus connection")
	}

	mgr := dbusmgr.NewDbusConnManager(unshare.IsRootless())

	conn, err := mgr.GetConnection()
	if err != nil {
		t.Fatal(err)
	}

	conn.Close()

	if _, err := hostShuttingDown(context.Background(), mgr); err != nil {
		t.Fatalf("host state after connection loss: %v", err)
	}

	reconnected, err := mgr.GetConnection()
	if err != nil {
		t.Fatal(err)
	}

	if reconnected == conn {
		t.Fatal("closed connection was reused")
	}
}
