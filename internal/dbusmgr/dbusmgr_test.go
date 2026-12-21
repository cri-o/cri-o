//go:build linux

package dbusmgr

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	systemdDbus "github.com/coreos/go-systemd/v22/dbus"
)

func isolateConnection(t *testing.T, rootless bool) *DbusConnManager {
	t.Helper()

	dbusMu.Lock()
	oldConn, oldRootless := dbusC, dbusRootless
	dbusC, dbusRootless = nil, rootless
	dbusMu.Unlock()

	t.Cleanup(func() {
		dbusMu.Lock()
		defer dbusMu.Unlock()

		if dbusC != nil {
			dbusC.Close()
		}

		dbusC, dbusRootless = oldConn, oldRootless
	})

	return &DbusConnManager{}
}

// blackholeBus accepts authentication, then stalls either Auth or Hello.
func blackholeBus(t *testing.T, network, phase string) <-chan error {
	t.Helper()

	path := fmt.Sprintf("crio-dbus-%d", time.Now().UnixNano())
	listenAddress := "@" + path
	busAddress := "unix:abstract=" + path

	if network == "tcp" {
		listenAddress = "127.0.0.1:0"
	}

	listener, err := net.Listen(network, listenAddress)
	if err != nil {
		t.Fatal(err)
	}

	if network == "tcp" {
		host, port, err := net.SplitHostPort(listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		busAddress = "tcp:host=" + host + ",port=" + port
	}

	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", busAddress)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", busAddress)

	accepted := make(chan net.Conn, 1)
	ready := make(chan error, 1)
	done := make(chan struct{})

	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}

		if conn, ok := <-accepted; ok {
			if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Error(err)
			}
		}

		<-done
	})

	go func() {
		defer close(done)

		conn, err := listener.Accept()
		if err != nil {
			close(accepted)

			ready <- err

			return
		}

		accepted <- conn

		reader := bufio.NewReader(conn)

		line, err := reader.ReadString('\n')
		if err != nil {
			ready <- fmt.Errorf("initial AUTH: %w", err)

			return
		}

		if strings.Trim(line, "\x00\r\n") != "AUTH" {
			ready <- fmt.Errorf("initial AUTH %q", line)

			return
		}

		if phase == "hello" {
			if _, err := io.WriteString(conn, "REJECTED EXTERNAL\r\n"); err != nil {
				ready <- err

				return
			}

			if _, err := reader.ReadString('\n'); err != nil {
				ready <- err

				return
			}

			if _, err := io.WriteString(
				conn,
				"OK 0123456789abcdef0123456789abcdef\r\n",
			); err != nil {
				ready <- err

				return
			}

			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					ready <- err

					return
				}

				if line == "BEGIN\r\n" {
					break
				}

				if _, err := io.WriteString(conn, "ERROR\r\n"); err != nil {
					ready <- err

					return
				}
			}

			// The first binary message is Hello; deliberately don't reply.
			if _, err := io.ReadFull(reader, make([]byte, 16)); err != nil {
				ready <- err

				return
			}
		}

		ready <- nil

		if _, err := io.Copy(io.Discard, reader); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Logf("blackhole bus disconnected: %v", err)
		}
	}()

	return ready
}

func TestConnectionDeadlineIncludesHandshake(t *testing.T) {
	for _, rootless := range []bool{false, true} {
		for _, tc := range []struct{ network, phase string }{
			{"unix", "auth"}, {"unix", "hello"}, {"tcp", "auth"}, {"tcp", "hello"},
		} {
			t.Run(
				fmt.Sprintf("rootless=%t/%s/%s", rootless, tc.network, tc.phase),
				func(t *testing.T) {
					mgr := isolateConnection(t, rootless)
					ready := blackholeBus(t, tc.network, tc.phase)

					ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					defer cancel()

					result := make(chan error, 1)
					go func() {
						result <- mgr.RetryOnDisconnectContext(ctx, func(*systemdDbus.Conn) error {
							return errors.New("operation reached before handshake completed")
						})
					}()

					select {
					case err := <-ready:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(time.Second):
						t.Fatal("fixture did not reach the blocked handshake")
					}

					select {
					case err := <-result:
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("connection returned %v", err)
						}
					case <-time.After(time.Second):
						t.Fatal("handshake outlived the connection deadline")
					}
				},
			)
		}
	}
}

func TestConnectionDeadlineIncludesLockWait(t *testing.T) {
	dbusMu.Lock()
	defer dbusMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	if _, err := (&DbusConnManager{}).getConnection(
		ctx,
	); !errors.Is(
		err,
		context.DeadlineExceeded,
	) {
		t.Fatalf("connection waiting for the manager lock: %v", err)
	}
}

func TestConnectionOutlivesCreatingRequest(t *testing.T) {
	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("requires dbus-daemon")
	}

	mgr := isolateConnection(t, true)
	path := fmt.Sprintf("crio-dbus-%d", time.Now().UnixNano())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, daemon, "--session", "--nofork", "--nopidfile",
		"--address=unix:abstract="+path, "--print-address=1")

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		cancel()

		if err := cmd.Wait(); err != nil {
			if _, ok := errors.AsType[*exec.ExitError](err); !ok {
				t.Error(err)
			}
		}
	})

	address, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("DBUS_SESSION_BUS_ADDRESS", strings.TrimSpace(address))

	requestCtx, requestCancel := context.WithCancel(ctx)
	defer requestCancel()

	conn, err := mgr.getConnection(requestCtx)
	if err != nil {
		t.Fatal(err)
	}

	requestCancel()

	if !conn.Connected() {
		t.Fatal("request cancellation closed the shared connection")
	}

	if again, err := mgr.getConnection(ctx); err != nil || again != conn || !again.Connected() {
		t.Fatalf("shared connection was not reusable: %v", err)
	}
}
