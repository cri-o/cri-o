package client_test

import (
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cri-o/cri-o/internal/client"
)

// newClient serves handler on a unix socket and returns a client for it.
func newClient(t *testing.T, handler http.Handler) client.CrioClient {
	t.Helper()

	socket := filepath.Join(t.TempDir(), "s.sock")

	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{Handler: handler}

	go func() {
		if err := srv.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()

	t.Cleanup(func() { _ = srv.Close() })

	c, err := client.New(socket)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func write(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()

	if _, err := w.Write([]byte(body)); err != nil {
		t.Error(err)
	}
}

func TestDaemonInfo(t *testing.T) {
	t.Parallel()

	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		write(t, w, `{"storage_driver":"overlay","cgroup_driver":"systemd"}`)
	}))

	info, err := c.DaemonInfo(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if info.StorageDriver != "overlay" || info.CgroupDriver != "systemd" {
		t.Fatalf("unexpected info: %+v", info)
	}
}

func TestContainerInfoNotFound(t *testing.T) {
	t.Parallel()

	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "can't find the container with id abc", http.StatusNotFound)
	}))

	info, err := c.ContainerInfo(t.Context(), "abc")
	if err == nil {
		t.Fatalf("expected an error, got %+v", info)
	}

	for _, want := range []string{"404", "can't find the container with id abc"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}

	if strings.Contains(err.Error(), "invalid character") {
		t.Errorf("error %q comes from decoding the error message as JSON", err)
	}
}

func TestContainerInfoEscapesID(t *testing.T) {
	t.Parallel()

	var got string

	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.EscapedPath()

		write(t, w, `{"name":"ctr"}`)
	}))

	info, err := c.ContainerInfo(t.Context(), "a/b?c")
	if err != nil {
		t.Fatal(err)
	}

	if info.Name != "ctr" {
		t.Errorf("unexpected container info: %+v", info)
	}

	if want := "/containers/a%2Fb%3Fc"; got != want {
		t.Errorf("requested path %q, want %q", got, want)
	}
}

func TestPlainTextEndpointsReportFailures(t *testing.T) {
	t.Parallel()

	c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))

	for name, call := range map[string]func() (any, error){
		"config":     func() (any, error) { return c.ConfigInfo(t.Context()) },
		"goroutines": func() (any, error) { return c.GoRoutinesInfo(t.Context()) },
		"heap":       func() (any, error) { return c.HeapInfo(t.Context()) },
		"info":       func() (any, error) { return c.DaemonInfo(t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := call()
			if err == nil || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("expected the server message in the error, got %v", err)
			}
		})
	}
}
