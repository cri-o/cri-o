//go:build linux

// Code in this package is heavily adapted from https://github.com/opencontainers/runc/blob/7362fa2d282feffb9b19911150e01e390a23899d/libcontainer/cgroups/systemd
// Credit goes to the runc authors.

package dbusmgr

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"time"

	systemdDbus "github.com/coreos/go-systemd/v22/dbus"
	dbus "github.com/godbus/dbus/v5"
)

var (
	dbusC        *systemdDbus.Conn
	dbusMu       sync.RWMutex
	dbusInited   bool
	dbusRootless bool
)

type DbusConnManager struct{}

// NewDbusConnManager initializes systemd dbus connection manager.
// When running as UID 0, we use system D-Bus even if rootless detection
// triggered due to user namespace detection or limited UID mappings.
// This ensures proper systemd cgroup manager functionality in containerized
// environments where the process runs as root but appears to be in a user namespace.
func NewDbusConnManager(rootless bool) *DbusConnManager {
	dbusMu.Lock()
	defer dbusMu.Unlock()

	useRootless := rootless
	if rootless && os.Getuid() == 0 {
		useRootless = false
	}

	if dbusInited && useRootless != dbusRootless {
		panic("can't have both root and rootless dbus")
	}

	dbusRootless = useRootless
	dbusInited = true

	return &DbusConnManager{}
}

// GetConnection lazily initializes and returns the systemd D-Bus connection.
func (d *DbusConnManager) GetConnection() (*systemdDbus.Conn, error) {
	return d.getConnection(context.Background())
}

func (d *DbusConnManager) getConnection(ctx context.Context) (*systemdDbus.Conn, error) {
	if err := lockContext(ctx, dbusMu.TryRLock); err != nil {
		return nil, err
	}

	if conn := dbusC; conn != nil {
		dbusMu.RUnlock()

		return conn, nil
	}

	dbusMu.RUnlock()

	if err := lockContext(ctx, dbusMu.TryLock); err != nil {
		return nil, err
	}
	defer dbusMu.Unlock()

	if conn := dbusC; conn != nil {
		return conn, nil
	}

	conn, err := d.newConnection(ctx)
	if err != nil {
		return nil, err
	}

	dbusC = conn

	return conn, nil
}

func (d *DbusConnManager) newConnection(ctx context.Context) (conn *systemdDbus.Conn, err error) {
	// Cancel a stalled handshake, but don't tie the shared connection's lifetime to its first caller.
	connCtx, cancel := context.WithCancel(context.Background())

	stop := context.AfterFunc(ctx, cancel)
	defer func() {
		stop()

		if ctx.Err() != nil {
			if conn != nil {
				conn.Close()
				conn = nil
			}

			err = ctx.Err()
		}

		if err != nil {
			cancel()
		}
	}()

	if dbusRootless {
		return newUserSystemdDbus(connCtx)
	}

	return systemdDbus.NewWithContext(connCtx)
}

// RetryOnDisconnect calls op, and if the error it returns is about closed dbus
// connection, the connection is re-established and the op is retried. This helps
// with the situation when dbus is restarted and we have a stale connection.
func (d *DbusConnManager) RetryOnDisconnect(op func(*systemdDbus.Conn) error) error {
	return d.RetryOnDisconnectContext(context.Background(), op)
}

// RetryOnDisconnectContext also cancels connection setup and lock waits with ctx.
func (d *DbusConnManager) RetryOnDisconnectContext(
	ctx context.Context,
	op func(*systemdDbus.Conn) error,
) error {
	for {
		conn, err := d.getConnection(ctx)
		if err != nil {
			return err
		}

		err = op(conn)
		if err == nil {
			return nil
		}

		if errors.Is(err, syscall.EAGAIN) {
			continue
		}

		if !errors.Is(err, dbus.ErrClosed) {
			return err
		}
		// dbus connection closed, we should reconnect and try again
		if err := d.resetConnection(ctx, conn); err != nil {
			return err
		}
	}
}

// resetConnection resets the connection to its initial state
// (so it can be reconnected if necessary).
func (d *DbusConnManager) resetConnection(ctx context.Context, conn *systemdDbus.Conn) error {
	if err := lockContext(ctx, dbusMu.TryLock); err != nil {
		return err
	}
	defer dbusMu.Unlock()

	if dbusC != nil && dbusC == conn {
		dbusC.Close()
		dbusC = nil
	}

	return nil
}

func lockContext(ctx context.Context, tryLock func() bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if tryLock() {
		return nil
	}

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if tryLock() {
				return nil
			}
		}
	}
}
