package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Revoked is the broker's answer to POST /revoke-all.
type Revoked struct {
	Tasks   int `json:"tasks"`
	Revoked int `json:"revoked"`
}

// Minted is the broker's answer to POST /token: one token, scoped by GitHub to one
// repository, with the expiry GitHub gave it.
type Minted struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// unixTransport dials socketPath for every request. The host in the URL is a
// placeholder: a Unix socket has no host, and this transport never resolves one. It
// is the client half of the broker's authentication - the kernel decides who may
// connect to the socket, so there is no credential to send.
func unixTransport(socketPath string) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
}

// RevokeAll asks a running broker to revoke every token it remembers. Tokens are
// memory-only, so a broker that is not running has none to revoke; the caller
// treats that case separately from a broker that answers with an error.
func RevokeAll(ctx context.Context, socketPath string) (Revoked, error) {
	var revoked Revoked
	if err := call(ctx, http.MethodPost, socketPath, "/revoke-all", nil, &revoked); err != nil {
		return Revoked{}, err
	}
	return revoked, nil
}

// Mint asks a running broker for a token that GitHub scopes to repo, for task. The
// broker refuses a repository outside its allowlist and a task that already holds a
// token, because one task is one live credential at a time. Its own explanation is
// carried through, because that message is what tells the operator which lock refused.
func Mint(ctx context.Context, socketPath, task, repo string) (Minted, error) {
	return mintFor(ctx, socketPath, map[string]string{"task": task, "repo": repo})
}

// Replace asks the broker for a fresh token for task in place of the one it is holding.
// The broker agrees only when supersedes is that exact token, so the run that minted it
// can refresh the credential for its own push and a second run of the same task cannot
// take it. The broker mints the replacement, sets it, then revokes the superseded token
// in the same request.
func Replace(ctx context.Context, socketPath, task, repo, supersedes string) (Minted, error) {
	return mintFor(ctx, socketPath, map[string]string{"task": task, "repo": repo, "supersedes": supersedes})
}

// mintFor is the shared POST /token request behind Mint and Replace. The name avoids
// the test package's mint helper, which starts a broker rather than calling one.
func mintFor(ctx context.Context, socketPath string, body map[string]string) (Minted, error) {
	var minted Minted
	if err := call(ctx, http.MethodPost, socketPath, "/token", body, &minted); err != nil {
		return Minted{}, err
	}
	return minted, nil
}

// Repos asks a running broker which repositories it will mint for. It is the
// preflight for repository mode: a run whose repository is not here refuses before
// the guest starts rather than after the agent has done the work.
func Repos(ctx context.Context, socketPath string) ([]string, error) {
	var health struct {
		Repos []string `json:"repos"`
	}
	if err := call(ctx, http.MethodGet, socketPath, "/health", nil, &health); err != nil {
		return nil, err
	}
	return health.Repos, nil
}

// Revoke gives up task's token. It is the other half of Mint: a run that has
// published its branch and is about to exit still holds the guest's copy only
// until this returns.
func Revoke(ctx context.Context, socketPath, task string) error {
	return call(ctx, http.MethodDelete, socketPath, "/token/"+url.PathEscape(task), nil, nil)
}

// call performs one broker request and decodes a successful JSON answer into out.
//
// A non-2xx answer is an error that carries the broker's own message: every refusal
// here (403 outside the allowlist, 409 a task that holds a token for another repository
// or a replacement that does not present it) is something the caller has to show the
// operator, and a bare status code would hide which lock refused.
func call(ctx context.Context, method, socketPath, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(
		ctx,
		method,
		"http://broker"+path,
		body,
	)
	if err != nil {
		return err
	}
	if in != nil {
		request.Header.Set("content-type", "application/json")
	}
	client := &http.Client{Timeout: 60 * time.Second, Transport: unixTransport(socketPath)}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return fmt.Errorf(
			"broker %s %s: %s: %s",
			method,
			path,
			response.Status,
			strings.TrimSpace(string(message)),
		)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return fmt.Errorf("broker %s %s: %w", method, path, err)
	}
	return nil
}
