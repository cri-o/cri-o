//go:build linux

package dbusmgr

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	systemdDbus "github.com/coreos/go-systemd/v22/dbus"
	dbus "github.com/godbus/dbus/v5"
)

// newUserSystemdDbus creates a connection for systemd user-instance.
func newUserSystemdDbus(ctx context.Context) (*systemdDbus.Conn, error) {
	addr, err := detectUserDbusSessionBusAddress(ctx)
	if err != nil {
		return nil, err
	}

	uid, err := detectUID(ctx)
	if err != nil {
		return nil, err
	}

	dialer := &net.Dialer{}

	return systemdDbus.NewConnection(func() (*dbus.Conn, error) {
		conn, err := dialUserBus(ctx, addr, dialer.DialContext)
		if err != nil {
			return nil, fmt.Errorf("error while dialing %q: %w", addr, err)
		}

		methods := []dbus.Auth{dbus.AuthExternal(strconv.Itoa(uid))}

		err = conn.Auth(methods)
		if err != nil {
			conn.Close()

			return nil, fmt.Errorf(
				"error while authenticating connection, address=%q, UID=%d: %w",
				addr,
				uid,
				err,
			)
		}

		if err = conn.Hello(); err != nil {
			conn.Close()

			return nil, fmt.Errorf(
				"error while sending Hello message, address=%q, UID=%d: %w",
				addr,
				uid,
				err,
			)
		}

		return conn, nil
	})
}

// godbus applies WithContext only after dialing; bound transport setup as well.
func dialUserBus(
	ctx context.Context,
	address string,
	dial func(context.Context, string, string) (net.Conn, error),
) (*dbus.Conn, error) {
	var err error

	for endpoint := range strings.SplitSeq(address, ";") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var conn *dbus.Conn

		conn, err = dialBusAddress(ctx, endpoint, dial)
		if err == nil {
			return conn, nil
		}
	}

	return nil, err
}

func dialBusAddress(
	ctx context.Context,
	address string,
	dial func(context.Context, string, string) (net.Conn, error),
) (*dbus.Conn, error) {
	transport, options, ok := strings.Cut(address, ":")
	if !ok {
		return nil, errors.New("invalid D-Bus address: missing transport")
	}

	properties := make(map[string]string)

	for option := range strings.SplitSeq(options, ",") {
		key, value, ok := strings.Cut(option, "=")
		if !ok {
			return nil, fmt.Errorf("invalid D-Bus address option %q", option)
		}

		value, err := dbus.UnescapeBusAddressValue(value)
		if err != nil {
			return nil, err
		}

		if _, exists := properties[key]; !exists {
			properties[key] = value
		}
	}

	var network, target, noncefile string

	switch transport {
	case "unix":
		path, abstract := properties["path"], properties["abstract"]
		if (path == "") == (abstract == "") {
			return nil, errors.New("D-Bus unix address must set exactly one of path or abstract")
		}

		network, target = "unix", path
		if abstract != "" {
			target = "@" + abstract
		}
	case "tcp", "nonce-tcp":
		host, port := properties["host"], properties["port"]
		if host == "" || port == "" {
			return nil, errors.New("D-Bus TCP address must set host and port")
		}

		switch properties["family"] {
		case "":
			network = "tcp"
		case "ipv4":
			network = "tcp4"
		case "ipv6":
			network = "tcp6"
		default:
			return nil, errors.New("invalid D-Bus TCP family: must be ipv4 or ipv6")
		}

		target = net.JoinHostPort(host, port)

		if transport == "nonce-tcp" {
			noncefile = properties["noncefile"]
			if noncefile == "" {
				return nil, errors.New("D-Bus nonce-tcp address must set noncefile")
			}
		}
	default:
		return nil, fmt.Errorf("unsupported D-Bus transport %q", transport)
	}

	socket, err := dial(ctx, network, target)
	if err != nil {
		return nil, err
	}

	var conn *dbus.Conn

	if unixSocket, ok := socket.(*net.UnixConn); ok {
		conn, err = dbus.DialUnix(unixSocket, dbus.WithContext(ctx))
	} else {
		conn, err = dbus.NewConn(socket, dbus.WithContext(ctx))
	}

	if err != nil {
		socket.Close()

		return nil, err
	}

	if noncefile != "" {
		nonce, err := os.ReadFile(noncefile)
		if err == nil {
			_, err = socket.Write(nonce)
		}

		if err != nil {
			conn.Close()

			return nil, err
		}
	}

	return conn, nil
}
