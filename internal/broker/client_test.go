package broker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRevokeAll(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/revoke-all" {
				t.Errorf("got %s %s, want POST /revoke-all", r.Method, r.URL.Path)
			}
			_, _ = io.WriteString(w, `{"tasks":3,"revoked":2}`)
		}),
	)
	defer server.Close()

	got, err := RevokeAll(context.Background(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tasks != 3 || got.Revoked != 2 {
		t.Fatalf("RevokeAll = %+v, want tasks=3 revoked=2", got)
	}
}

func TestRevokeAllReportsError(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "broker is broken", http.StatusInternalServerError)
		}),
	)
	defer server.Close()

	if _, err := RevokeAll(context.Background(), server.URL); err == nil {
		t.Fatal("RevokeAll succeeded on a 500 response")
	}
}

func TestMintAsksForOneTaskAndOneRepository(t *testing.T) {
	var got struct {
		method, path, body string
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.method, got.path, got.body = r.Method, r.URL.Path, string(body)
		_, _ = io.WriteString(w, `{"token":"ghs_test","expires_at":"2026-01-01T00:00:00Z"}`)
	}))
	defer server.Close()

	minted, err := Mint(context.Background(), server.URL, "task-1", "acme/widget")
	if err != nil {
		t.Fatal(err)
	}
	if minted.Token != "ghs_test" || minted.ExpiresAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("Mint = %+v", minted)
	}
	if got.method != http.MethodPost || got.path != "/token" {
		t.Fatalf("asked %s %s, want POST /token", got.method, got.path)
	}
	if !strings.Contains(got.body, `"task":"task-1"`) || !strings.Contains(got.body, `"repo":"acme/widget"`) {
		t.Fatalf("mint body = %s", got.body)
	}
}

func TestMintCarriesTheBrokersRefusal(t *testing.T) {
	// A refusal's message names which lock refused (the allowlist, or a task that
	// already holds a token). Collapsing it to a status code loses the only part the
	// operator can act on.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"acme/widget is not in the broker allowlist"}`)
	}))
	defer server.Close()

	_, err := Mint(context.Background(), server.URL, "task-1", "acme/widget")
	if err == nil {
		t.Fatal("Mint succeeded on a 403")
	}
	if !strings.Contains(err.Error(), "not in the broker allowlist") {
		t.Fatalf("the broker's message was lost: %v", err)
	}
}

func TestReposReadsTheAllowlistTheBrokerEnforces(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/health" {
			t.Errorf("asked %s %s, want GET /health", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"ok":true,"issued":0,"repos":["acme/widget","acme/gadget"]}`)
	}))
	defer server.Close()

	repos, err := Repos(context.Background(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 || repos[0] != "acme/widget" {
		t.Fatalf("Repos = %v", repos)
	}
}

func TestRevokeNamesTheTask(t *testing.T) {
	var method, path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	if err := Revoke(context.Background(), server.URL, "task-1"); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodDelete || path != "/token/task-1" {
		t.Fatalf("asked %s %s, want DELETE /token/task-1", method, path)
	}
}
