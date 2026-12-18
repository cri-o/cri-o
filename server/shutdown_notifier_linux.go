package server

import (
	"context"
	"fmt"
	"time"

	systemdDbus "github.com/coreos/go-systemd/v22/dbus"
	"go.podman.io/storage/pkg/unshare"

	"github.com/cri-o/cri-o/internal/dbusmgr"
	"github.com/cri-o/cri-o/internal/log"
)

// run polls the system manager until host shutdown is detected or ctx is done.
func (n *shutdownNotifier) run(ctx context.Context) {
	mgr := dbusmgr.NewDbusConnManager(unshare.IsRootless())

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		stopping, err := hostShuttingDown(ctx, mgr)
		if err != nil {
			log.Debugf(ctx, "Checking host shutdown state: %v", err)

			continue
		}

		if stopping {
			n.close()

			return
		}
	}
}

func hostShuttingDown(ctx context.Context, mgr *dbusmgr.DbusConnManager) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	stateCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	var state *systemdDbus.Property

	if err := mgr.RetryOnDisconnectContext(stateCtx, func(conn *systemdDbus.Conn) error {
		var err error

		state, err = conn.SystemStateContext(stateCtx)

		return err
	}); err != nil {
		return false, err
	}

	value, ok := state.Value.Value().(string)
	if !ok {
		return false, fmt.Errorf("unexpected systemd SystemState type %T", state.Value.Value())
	}

	return value == "stopping", nil
}
