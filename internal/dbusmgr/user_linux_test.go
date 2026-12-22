package dbusmgr

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	dbus "github.com/godbus/dbus/v5"
)

func TestUserBusDialHonorsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	calls := 0

	_, err := dialUserBus(ctx, "tcp:host=example.invalid,port=123;unix:path=/unused",
		func(ctx context.Context, _, _ string) (net.Conn, error) {
			calls++

			cancel()

			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
				return nil, errors.New("dial did not receive cancellation")
			}
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("dial error = %v, want cancellation", err)
	}

	if calls != 1 {
		t.Fatalf("dial called %d times after cancellation, want 1", calls)
	}
}

func TestUserBusDialAddress(t *testing.T) {
	dialErr := errors.New("dial reached")

	for _, tc := range []struct{ address, network, target string }{
		{"unix:path=/run/user/1000/bus", "unix", "/run/user/1000/bus"},
		{"unix:abstract=bus%2cname", "unix", "@bus,name"},
		{"tcp:host=localhost,port=123", "tcp", "localhost:123"},
		{"tcp:host=127.0.0.1,port=123,family=ipv4", "tcp4", "127.0.0.1:123"},
		{"tcp:host=%3a%3a1,port=123,family=ipv6", "tcp6", "[::1]:123"},
		{"nonce-tcp:host=localhost,port=123,noncefile=/nonce", "tcp", "localhost:123"},
	} {
		t.Run(tc.address, func(t *testing.T) {
			_, err := dialBusAddress(t.Context(), tc.address,
				func(_ context.Context, network, target string) (net.Conn, error) {
					if network != tc.network || target != tc.target {
						t.Errorf(
							"dial(%q, %q), want (%q, %q)",
							network,
							target,
							tc.network,
							tc.target,
						)
					}

					return nil, dialErr
				})
			if !errors.Is(err, dialErr) {
				t.Fatalf("dial error = %v, want injected error", err)
			}
		})
	}
}

func TestUserBusDialRejectsInvalidAddress(t *testing.T) {
	for _, address := range []string{
		"", "unix:", "unix:path=/bus,abstract=bus", "unix:path=%GG",
		"tcp:host=localhost", "tcp:port=123", "tcp:host=localhost,port=123,family=bad",
		"nonce-tcp:host=localhost,port=123", "unsupported:path=/bus",
	} {
		t.Run(address, func(t *testing.T) {
			_, err := dialUserBus(t.Context(), address,
				func(context.Context, string, string) (net.Conn, error) {
					t.Error("dial called for an invalid address")

					return nil, errors.New("unexpected dial")
				})
			if err == nil {
				t.Fatal("invalid address was accepted")
			}
		})
	}
}

func TestUserBusDialTriesAlternativeAddresses(t *testing.T) {
	var targets []string

	dialErr := errors.New("unavailable")

	_, err := dialUserBus(t.Context(), "unix:path=/first;tcp:host=localhost,port=123",
		func(_ context.Context, _, target string) (net.Conn, error) {
			targets = append(targets, target)

			return nil, dialErr
		})
	if !errors.Is(err, dialErr) {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(targets, []string{"/first", "localhost:123"}) {
		t.Fatalf("dial targets = %v", targets)
	}
}

func TestUserBusNonceTCP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	nonce := []byte("0123456789abcdef")

	noncefile := filepath.Join(t.TempDir(), "nonce")
	if err := os.WriteFile(noncefile, nonce, 0o600); err != nil {
		t.Fatal(err)
	}

	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	dialer := &net.Dialer{}

	conn, err := dialUserBus(ctx, "nonce-tcp:host="+host+",port="+port+",noncefile="+
		dbus.EscapeBusAddressValue(noncefile), dialer.DialContext)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, len(nonce))
	if _, err := io.ReadFull(peer, got); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, nonce) {
		t.Fatalf("nonce = %q, want %q", got, nonce)
	}
}
