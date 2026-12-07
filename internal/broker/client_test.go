package broker

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

// serveOnSocket runs handler on a Unix socket and returns its path. The client dials
// a socket, not a port, because that is what authenticates it to the broker; a test
// that served over TCP would be testing an endpoint the broker no longer has.
func serveOnSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	socket := filepath.Join(shortTempDir(t), "broker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return socket
}

func TestRevokeAll(t *testing.T) {
	socket := serveOnSocket(t, http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/revoke-all" {
				t.Errorf("got %s %s, want POST /revoke-all", r.Method, r.URL.Path)
			}
			_, _ = io.WriteString(w, `{"tasks":3,"revoked":2}`)
		},
	))

	got, err := RevokeAll(context.Background(), socket)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tasks != 3 || got.Revoked != 2 {
		t.Fatalf("RevokeAll = %+v, want tasks=3 revoked=2", got)
	}
}

func TestRevokeAllReportsError(t *testing.T) {
	socket := serveOnSocket(t, http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "broker is broken", http.StatusInternalServerError)
		},
	))

	if _, err := RevokeAll(context.Background(), socket); err == nil {
		t.Fatal("RevokeAll succeeded on a 500 response")
	}
}
