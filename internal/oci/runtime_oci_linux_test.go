//go:build linux

package oci

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
)

// halfClosingStream is a client stream which sends a request, then reports EOF
// like a client that half-closed its connection, and records what it receives.
type halfClosingStream struct {
	io.Reader

	mu       sync.Mutex
	received bytes.Buffer
}

func (s *halfClosingStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.received.Write(p)
}

func (s *halfClosingStream) Close() error { return nil }

func (s *halfClosingStream) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.received.String()
}

func TestForwardStreamsPassesClientEOF(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	serverDone := make(chan error, 1)

	// The server reads the whole request until EOF and only then replies.
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverDone <- err

			return
		}
		defer conn.Close()

		req, err := io.ReadAll(conn)
		if err != nil {
			serverDone <- err

			return
		}

		_, err = conn.Write([]byte("reply to " + string(req)))
		serverDone <- err
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	stream := &halfClosingStream{Reader: strings.NewReader("request")}

	if err := forwardStreams(context.Background(), conn, stream, t.Logf); err != nil {
		t.Fatalf("forwardStreams: %v", err)
	}

	if got, want := stream.String(), "reply to request"; got != want {
		t.Fatalf("client received %q, want %q", got, want)
	}

	conn.Close()

	if err := <-serverDone; err != nil {
		t.Fatalf("server: %v", err)
	}
}
