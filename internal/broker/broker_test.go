package broker

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// broker.mjs ships as data, so a syntax error would otherwise surface only when
// the broker starts with a real key. `node --check` catches it in the same run as
// the gates' `bash -n`; `nix flake check` executes this.
func TestScriptParses(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not on PATH")
	}
	path := filepath.Join(t.TempDir(), "broker.mjs")
	if err := os.WriteFile(path, script, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", "--check", path).CombinedOutput(); err != nil {
		t.Fatalf("broker.mjs does not parse: %v\n%s", err, out)
	}
}

// A request the broker cannot parse must cost one response, not the process, and
// the response must blame the request rather than report a server fault. Every token
// the broker minted lives only in its memory, so a crash strands credentials that
// can no longer be revoked.
func TestMalformedRequestsAre400AndTheBrokerKeepsServing(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not on PATH")
	}

	socket := freeSocket(t)
	_, stderr := startBroker(t, socket)

	// `GET // HTTP/1.1` is scheme-relative, so Node cannot resolve it against a base
	// and `new URL` throws before any route is matched.
	raw := "GET // HTTP/1.1\r\nHost: broker\r\nConnection: close\r\n\r\n"
	if status := rawStatus(t, socket, raw); status != http.StatusBadRequest {
		t.Fatalf("GET // = %d, want 400\n%s", status, stderr.String())
	}

	// %C0%AF is a well-formed escape sequence that decodes to an overlong UTF-8
	// encoding, which decodeURIComponent rejects. Go's URL parser accepts it, so the
	// request reaches the handler and throws there.
	request, err := http.NewRequest(http.MethodDelete, brokerURL()+"/token/%C0%AF", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := clientOn(socket).Do(request)
	if err != nil {
		t.Fatalf("DELETE malformed revoke path: %v\n%s", err, stderr.String())
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed revoke path = %d, want 400\n%s", response.StatusCode, stderr.String())
	}

	// The process must still be serving: a dead broker refuses the connection.
	response, err = clientOn(socket).Get(brokerURL() + "/health")
	if err != nil {
		t.Fatalf("the broker died on a bad request: %v\n%s", err, stderr.String())
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("health after a bad request = %d, want 200", response.StatusCode)
	}
}

// The socket is the authentication, so the modes are part of the contract rather
// than a detail of the environment. Two things have to hold for a caller to be
// authenticated at all: the directory and the socket carry no group or other bits,
// and they belong to this uid. A directory that arrived 0755 - copied, restored, or
// made by an older version - is the failure this test exists for, because it would
// silently admit every account on the machine.
func TestSocketIsOwnerOnlyAndTheKernelRefusesAnUntraversableDirectory(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not on PATH")
	}

	dir := filepath.Join(shortTempDir(t), "crew-sandbox")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Set it explicitly: MkdirAll's mode is filtered by the umask, and the point is a
	// directory that is genuinely wide open before the broker starts.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "broker.sock")

	// startBroker waits for the health route, so both modes have been set by the time
	// this returns.
	startBroker(t, socket)

	for _, path := range []string{dir, socket} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s is mode %04o, want 0700 or 0600 (no group or other bits)", path, perm)
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("%s carries no uid this test can read", path)
		}
		if int(owner.Uid) != os.Getuid() {
			t.Fatalf("%s is owned by uid %d, and the broker runs as %d", path, owner.Uid, os.Getuid())
		}
	}
	if info, err := os.Stat(socket); err != nil {
		t.Fatal(err)
	} else if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a socket", socket)
	}

	// The gate itself, proven rather than asserted: connect() requires search
	// permission on every directory in the path, so with that bit gone the kernel
	// refuses the connection before the broker reads a byte. That is the same check
	// that refuses a caller under another account.
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := net.Dial("unix", socket); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("dial with an untraversable directory = %v, want EACCES", err)
	}
}

// The access-token endpoint takes bare repository names. A full "owner/name" there
// names a repository the installation does not have, and the live endpoint answers
// 422 for it: the broker asked for the allowlist entry verbatim and the emulated
// GitHub accepted it, so no test ever saw the mismatch. What the API reads is the
// request body, so the body is what this asserts, and the fake now answers it the way
// GitHub does - which is what makes the old body fail here rather than in production.
func TestMintSendsTheBareRepositoryNameGitHubTakes(t *testing.T) {
	b := startFakeBroker(t, fakeGitHubOptions{})
	mint(t, b.socket, "mint-shape")

	var body struct {
		Repositories []string `json:"repositories"`
	}
	if err := json.Unmarshal([]byte(mintBody(t, b.log)), &body); err != nil {
		t.Fatalf("the mint body is not json: %v", err)
	}
	// The allowlist the test configures is aditya-sathish-rao/crew-sandbox. The name
	// after the slash is the requirement, so it is written out here rather than derived
	// by the code under test.
	if want := []string{"crew-sandbox"}; !slices.Equal(body.Repositories, want) {
		t.Fatalf("the mint asked for %q, want %q\n%s", body.Repositories, want, b.stderr)
	}
}

// One spelling, compared exactly. A bare entry can never match the OWNER/NAME a
// repository-mode run sends, so the broker refuses it at startup rather than leaving
// the run to fail with a 403 after the guest has done its work.
func TestBrokerRefusesAnAllowlistEntryThatIsNotOwnerName(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not on PATH")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := Command(ctx, Config{
		AppID:      "12345",
		PrivateKey: testPrivateKey(t),
		Repos:      []byte("crew-sandbox\n"),
		Socket:     freeSocket(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Cleanup)
	var stderr syncBuffer
	p.Cmd.Stderr = &stderr

	err = p.Cmd.Run()
	if err == nil {
		t.Fatalf("the broker started with a bare allowlist entry\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "OWNER/NAME") {
		t.Fatalf("the refusal does not name the required spelling: %s", stderr.String())
	}
}

// A fatal rejection must not take the tokens with it. They live only in the broker's
// memory, so a death that does not revoke leaves credentials nobody can invalidate.
func TestFatalErrorRevokesTokensBeforeExit(t *testing.T) {
	b := startFatalBroker(t, "")
	mint(t, b.socket, "fatal-revoke")

	var exitErr *exec.ExitError
	if err := b.process.Cmd.Wait(); !errors.As(err, &exitErr) {
		t.Fatalf("the broker did not exit nonzero after an unhandled rejection: %v\n%s", err, b.stderr)
	}

	logged := readLog(t, b.log)
	mintAt := strings.Index(logged, "/access_tokens")
	revokeAt := strings.Index(logged, "DELETE https://api.github.com/installation/token")
	if revokeAt < 0 {
		t.Fatalf("the broker exited without revoking its token\n%s\n%s", logged, b.stderr)
	}
	// Order matters: a revoke that lands after the exit is not a revoke.
	if mintAt < 0 || revokeAt < mintAt {
		t.Fatalf("the revoke did not follow the mint\n%s", logged)
	}
	if !strings.Contains(b.stderr.String(), "unhandled rejection, revoking and exiting") {
		t.Fatalf("the exit did not say why\n%s", b.stderr)
	}
}

// A polite signal is this broker's common death: `crew-sandbox run` sends SIGTERM here
// when the operator cancels, and launchd sends it on stop or restart. Node's default
// handling for SIGTERM and SIGINT exits at once, which strands every token in the map
// for up to an hour, so both must take the same revoke-and-exit path the fatal
// rejection takes.
func TestSignalsRevokeTokensBeforeExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal syscall.Signal
		code   int
	}{
		{"SIGTERM", syscall.SIGTERM, 143},
		{"SIGINT", syscall.SIGINT, 130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startFakeBroker(t, fakeGitHubOptions{})
			// Two tokens, because the sweep has to find everything the broker holds
			// rather than the one the request happened to name.
			mint(t, b.socket, "signal-one")
			mint(t, b.socket, "signal-two")

			if err := b.process.Cmd.Process.Signal(tc.signal); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- b.process.Cmd.Wait() }()
			var err error
			select {
			case err = <-done:
			case <-time.After(20 * time.Second):
				_ = b.process.Cmd.Process.Kill()
				t.Fatalf("the broker never exited after %s\n%s", tc.name, b.stderr)
			}

			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("the broker did not exit nonzero after %s: %v\n%s", tc.name, err, b.stderr)
			}
			// The status a shell reports for a process that died from that signal, so a
			// parent that asked for the stop still sees the stop happened.
			if got := exitErr.ExitCode(); got != tc.code {
				t.Errorf("exit status after %s = %d, want %d", tc.name, got, tc.code)
			}

			logged := readLog(t, b.log)
			if revokes := strings.Count(logged, "DELETE https://api.github.com/installation/token"); revokes != 2 {
				t.Fatalf("%s revoked %d of the 2 tokens it held\n%s\n%s", tc.name, revokes, logged, b.stderr)
			}
			// Order matters: a revoke that lands after the exit is not a revoke.
			mintAt := strings.Index(logged, "/access_tokens")
			revokeAt := strings.Index(logged, "DELETE https://api.github.com/installation/token")
			if mintAt < 0 || revokeAt < mintAt {
				t.Fatalf("the revoke did not follow the mint\n%s", logged)
			}
			if !strings.Contains(b.stderr.String(), tc.name+" received, revoking and exiting") {
				t.Fatalf("the exit did not say why\n%s", b.stderr)
			}
		})
	}
}

// A token GitHub has already expired must not keep its task id blocked. The guard
// protects a live credential; an entry that outlives the credential it guards turns one
// run whose teardown never ran into a task id no later run can use.
func TestALapsedHeldTokenDoesNotBlockItsTask(t *testing.T) {
	b := startFakeBroker(t, fakeGitHubOptions{expiresAt: "2000-01-01T00:00:00Z"})

	status, first, err := postMint(b.socket, "lapsed", "")
	if err != nil {
		t.Fatalf("the first mint: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("the first mint = %d, want 200: %v\n%s", status, first, b.stderr)
	}

	// A second run presents nothing: it was never given the token the task holds.
	status, second, err := postMint(b.socket, "lapsed", "")
	if err != nil {
		t.Fatalf("the mint for a lapsed task: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("a mint whose held token has expired = %d, want 200: %v\n%s", status, second, b.stderr)
	}
	if second["token"] == first["token"] {
		t.Fatalf("the mint handed back the expired token %v", first["token"])
	}
	if held := issuedCount(t, b.socket); held != 1 {
		t.Fatalf("the broker holds %d tokens for one task, want 1", held)
	}
}

// The lapse rule is about the credential, not the repository the request names: a task
// id whose only token GitHub already expired must not stay blocked when the operator
// later reuses it for another allowlisted repository.
func TestALapsedHeldTokenDoesNotBlockItsTaskInAnotherRepository(t *testing.T) {
	const otherRepo = "aditya-sathish-rao/other"
	b := startFakeBroker(t, fakeGitHubOptions{
		expiresAt: "2000-01-01T00:00:00Z",
		repos:     []string{testRepo, otherRepo},
	})

	status, first, err := postMintFor(b.socket, "moved", testRepo, "")
	if err != nil {
		t.Fatalf("the first mint: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("the first mint = %d, want 200: %v\n%s", status, first, b.stderr)
	}

	status, second, err := postMintFor(b.socket, "moved", otherRepo, "")
	if err != nil {
		t.Fatalf("the mint in another repository: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("a mint in another repository whose held token has expired = %d, want 200: %v\n%s", status, second, b.stderr)
	}
	if second["token"] == first["token"] {
		t.Fatalf("the mint handed back the expired token %v", first["token"])
	}
	if held := issuedCount(t, b.socket); held != 1 {
		t.Fatalf("the broker holds %d tokens for one task, want 1", held)
	}
}

// A live token still makes its task one repository, so the request that names another
// one is refused and told how an operator clears a task id no run is using.
func TestATaskInAnotherRepositoryIsRefusedWhileItsTokenIsLive(t *testing.T) {
	const otherRepo = "aditya-sathish-rao/other"
	b := startFakeBroker(t, fakeGitHubOptions{repos: []string{testRepo, otherRepo}})

	status, first, err := postMintFor(b.socket, "pinned", testRepo, "")
	if err != nil {
		t.Fatalf("the first mint: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("the first mint = %d, want 200: %v\n%s", status, first, b.stderr)
	}

	status, second, err := postMintFor(b.socket, "pinned", otherRepo, "")
	if err != nil {
		t.Fatalf("the mint in another repository: %v\n%s", err, b.stderr)
	}
	if status != http.StatusConflict {
		t.Fatalf("a mint in another repository while the held token is live = %d, want 409: %v\n%s", status, second, b.stderr)
	}
	if message, _ := second["error"].(string); !strings.Contains(message, "crew-sandbox down") {
		t.Fatalf("the refusal does not name the way to clear a held task: %q", message)
	}
	if held := issuedCount(t, b.socket); held != 1 {
		t.Fatalf("the broker holds %d tokens for one task, want 1", held)
	}
}

// One task is one run at a time even when two runs ask in the same instant. The guard
// was a lookup before the mint, so both requests saw an empty table, both minted, and
// the second entry overwrote the first: a live token nothing could revoke.
func TestTwoRunsOfATaskThatAskAtOnceGetOneToken(t *testing.T) {
	b := startFakeBroker(t, fakeGitHubOptions{mintDelayMs: 500})

	type answer struct {
		status int
		body   map[string]any
		err    error
	}
	first := make(chan answer, 1)
	go func() {
		status, body, err := postMint(b.socket, "race", "")
		first <- answer{status: status, body: body, err: err}
	}()
	// The first request is inside the mint - the fake has recorded it and is holding the
	// answer - when the second one arrives.
	waitForLog(t, b.log, "/access_tokens")
	secondStatus, second, err := postMint(b.socket, "race", "")
	if err != nil {
		t.Fatalf("the second mint: %v\n%s", err, b.stderr)
	}
	got := <-first
	if got.err != nil {
		t.Fatalf("the first mint: %v\n%s", got.err, b.stderr)
	}

	if got.status != http.StatusOK || secondStatus != http.StatusConflict {
		t.Fatalf("two runs of one task at once = [%d %d], want [200 409]\n%s", got.status, secondStatus, b.stderr)
	}
	if message, _ := second["error"].(string); !strings.Contains(message, "crew-sandbox down") {
		t.Fatalf("the refusal does not name the way to clear a held task: %q", message)
	}
	logged := readLog(t, b.log)
	if mints := strings.Count(logged, "/access_tokens"); mints != 1 {
		t.Fatalf("the broker minted %d tokens for one task, want 1\n%s", mints, logged)
	}
	if held := issuedCount(t, b.socket); held != 1 {
		t.Fatalf("the broker holds %d tokens for one task, want 1", held)
	}

	// The one token it minted is the one it remembers, so the task's teardown revokes it.
	token, _ := got.body["token"].(string)
	if token == "" {
		t.Fatalf("the mint returned no token: %v", got.body)
	}
	request, err := http.NewRequest(http.MethodDelete, brokerURL()+"/token/race", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := clientOn(b.socket).Do(request)
	if err != nil {
		t.Fatalf("revoke: %v\n%s", err, b.stderr)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke = %d, want 204\n%s", response.StatusCode, b.stderr)
	}
	logged = readLog(t, b.log)
	if revokes := strings.Count(logged, "DELETE https://api.github.com/installation/token"); revokes != 1 {
		t.Fatalf("the teardown revoked %d tokens, want the one it minted\n%s", revokes, logged)
	}
}

// A mint that fails must not leave the task reserved: the run never got a token, so a
// later run of that task has to be able to ask again.
func TestAFailedMintDoesNotLeaveTheTaskReserved(t *testing.T) {
	b := startFakeBroker(t, fakeGitHubOptions{failFirstMint: true})

	status, first, err := postMint(b.socket, "failed-mint", "")
	if err != nil {
		t.Fatalf("the failing mint: %v\n%s", err, b.stderr)
	}
	if status != http.StatusBadGateway {
		t.Fatalf("a mint GitHub refuses = %d, want 502: %v\n%s", status, first, b.stderr)
	}

	status, second, err := postMint(b.socket, "failed-mint", "")
	if err != nil {
		t.Fatalf("the mint after a failed one: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("a mint after a failed one = %d, want 200: %v\n%s", status, second, b.stderr)
	}
	if held := issuedCount(t, b.socket); held != 1 {
		t.Fatalf("the broker holds %d tokens after one failed and one good mint, want 1", held)
	}
}

// A revoke that arrives while a mint for the same task is in flight has to answer at
// once - a teardown cannot wait minutes on a GitHub call it did not start - and the
// token that mint produces must be revoked, because nobody else ever learns it.
func TestRevokingATaskMidMintDoesNotWaitAndLeavesNoLiveToken(t *testing.T) {
	b := startFakeBroker(t, fakeGitHubOptions{mintDelayMs: 2000})

	type answer struct {
		status int
		body   map[string]any
		err    error
	}
	minting := make(chan answer, 1)
	go func() {
		status, body, err := postMint(b.socket, "abandoned", "")
		minting <- answer{status: status, body: body, err: err}
	}()
	waitForLog(t, b.log, "/access_tokens")

	request, err := http.NewRequest(http.MethodDelete, brokerURL()+"/token/abandoned", nil)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	response, err := clientOn(b.socket).Do(request)
	if err != nil {
		t.Fatalf("the revoke: %v\n%s", err, b.stderr)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("the revoke = %d, want 204\n%s", response.StatusCode, b.stderr)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("the revoke waited %s for a mint it did not start", elapsed)
	}
	if held := issuedCount(t, b.socket); held != 0 {
		t.Fatalf("the broker still holds %d tokens for a task it revoked", held)
	}
	select {
	case got := <-minting:
		t.Fatalf("the mint settled before the revoke could be observed: %+v", got)
	default:
	}

	got := <-minting
	if got.err != nil {
		t.Fatalf("the mint: %v\n%s", got.err, b.stderr)
	}
	if got.status != http.StatusConflict {
		t.Fatalf("a mint whose task was revoked = %d, want 409: %v\n%s", got.status, got.body, b.stderr)
	}
	logged := readLog(t, b.log)
	if revokes := strings.Count(logged, "DELETE https://api.github.com/installation/token"); revokes != 1 {
		t.Fatalf("the abandoned token was revoked %d times, want 1\n%s", revokes, logged)
	}

	// The task is mintable again, which it would not be if the reservation survived.
	status, body, err := postMint(b.socket, "abandoned", "")
	if err != nil {
		t.Fatalf("the mint after an abandoned one: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("a mint after an abandoned one = %d, want 200: %v\n%s", status, body, b.stderr)
	}
}

// Two replacements for one task must not both mint. The second - a second run presenting
// the token, or the same run retrying a request that timed out - is refused while the
// first is in flight, because two mints would leave one live credential in no table.
func TestAReplacementInFlightRefusesASecondReplacement(t *testing.T) {
	b := startFakeBroker(t, fakeGitHubOptions{mintDelayMs: 2000, mintDelayFrom: 2})

	status, first, err := postMint(b.socket, "replace-race", "")
	if err != nil {
		t.Fatalf("the first mint: %v\n%s", err, b.stderr)
	}
	if status != http.StatusOK {
		t.Fatalf("the first mint = %d, want 200: %v\n%s", status, first, b.stderr)
	}
	held, _ := first["token"].(string)
	if held == "" {
		t.Fatalf("the first mint returned no token: %v", first)
	}

	type answer struct {
		status int
		body   map[string]any
		err    error
	}
	replacing := make(chan answer, 1)
	go func() {
		status, body, err := postMint(b.socket, "replace-race", held)
		replacing <- answer{status: status, body: body, err: err}
	}()
	// The replacement is inside its mint when the second request arrives.
	waitForLogCount(t, b.log, "/access_tokens", 2)

	status, second, err := postMint(b.socket, "replace-race", held)
	if err != nil {
		t.Fatalf("the second replacement: %v\n%s", err, b.stderr)
	}
	if status != http.StatusConflict {
		t.Fatalf("a replacement while one is in flight = %d, want 409: %v\n%s", status, second, b.stderr)
	}

	got := <-replacing
	if got.err != nil {
		t.Fatalf("the replacement: %v\n%s", got.err, b.stderr)
	}
	if got.status != http.StatusOK {
		t.Fatalf("the replacement = %d, want 200: %v\n%s", got.status, got.body, b.stderr)
	}
	logged := readLog(t, b.log)
	if mints := strings.Count(logged, "/access_tokens"); mints != 2 {
		t.Fatalf("the broker minted %d tokens for one task, want 2\n%s", mints, logged)
	}
	if revokes := strings.Count(logged, "DELETE https://api.github.com/installation/token"); revokes != 1 {
		t.Fatalf("the replacement revoked %d tokens, want the one it superseded\n%s", revokes, logged)
	}
	if count := issuedCount(t, b.socket); count != 1 {
		t.Fatalf("the broker holds %d tokens for one task, want 1", count)
	}
}

// The cap is what stops a dying broker from living forever on a GitHub call that never
// answers. Without it this test never returns.
func TestFatalErrorExitsWhenTheRevokeHangs(t *testing.T) {
	b := startFatalBroker(t, "1")
	mint(t, b.socket, "fatal-hang")

	done := make(chan error, 1)
	go func() { done <- b.process.Cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		_ = b.process.Cmd.Process.Kill()
		t.Fatalf("the broker never exited; the revoke cap did not fire\n%s", b.stderr)
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("the broker did not exit nonzero with a hung revoke: %v\n%s", err, b.stderr)
	}
	if log := readLog(t, b.log); !strings.Contains(log, "DELETE https://api.github.com/installation/token") {
		t.Fatalf("the broker did not attempt the revoke\n%s", log)
	}
	if !strings.Contains(b.stderr.String(), "revoke before exit hit the 3000ms cap") {
		t.Fatalf("the exit did not report the cap\n%s", b.stderr)
	}
	if skipped := strings.Contains(b.stderr.String(), "revoke before exit failed"); skipped {
		t.Fatalf("the hung revoke unwound as an error instead of the cap\n%s", b.stderr)
	}
}

// fakeBroker is a running broker whose GitHub is testdata/fake-github.mjs: it answers
// the mint and the revoke and records every request in log. That preload is the only
// way to watch what the broker does on the way out without real credentials.
type fakeBroker struct {
	process *Process
	stderr  *syncBuffer
	log     string
	socket  string
}

// fakeGitHubOptions selects what the fake GitHub does beyond answering requests.
type fakeGitHubOptions struct {
	// rejectOnMint delivers an unhandled rejection once a token is in the broker's
	// map, so the test can prove the fatal path revokes before it exits.
	rejectOnMint bool
	// hangRevoke makes the revoke never settle, so the test can prove the broker's own
	// cap ends the process rather than waiting on GitHub forever.
	hangRevoke bool
	// expiresAt is the expiry every mint reports, so a test can hand the broker a
	// credential GitHub has already expired.
	expiresAt string
	// mintDelayMs holds the mint open, so a second request for the same task arrives
	// while the first is waiting on GitHub.
	mintDelayMs int
	// mintDelayFrom is the first mint the delay applies to, one-based, so a test can
	// leave the mint that sets up its state instant and delay only the one it races.
	mintDelayFrom int
	// failFirstMint refuses the first mint, so a test can watch the broker give up a
	// reservation it never filled.
	failFirstMint bool
	// repos is the allowlist the broker reads, so a test can give it a second
	// repository. Empty means testRepo alone.
	repos []string
}

// startFakeBroker launches the broker with the fake GitHub preloaded.
func startFakeBroker(t *testing.T, opts fakeGitHubOptions) *fakeBroker {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not on PATH")
	}
	harness, err := filepath.Abs(filepath.Join("testdata", "fake-github.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	// Set before Command builds the child, which inherits this process's environment.
	logPath := filepath.Join(t.TempDir(), "github.log")
	t.Setenv("CREW_TEST_GITHUB_LOG", logPath)
	if opts.rejectOnMint {
		t.Setenv("CREW_TEST_GITHUB_REJECT_ON_MINT", "1")
	}
	if opts.hangRevoke {
		t.Setenv("CREW_TEST_GITHUB_HANG", "1")
	}
	if opts.expiresAt != "" {
		t.Setenv("CREW_TEST_GITHUB_EXPIRES", opts.expiresAt)
	}
	if opts.mintDelayMs > 0 {
		t.Setenv("CREW_TEST_GITHUB_MINT_DELAY_MS", strconv.Itoa(opts.mintDelayMs))
	}
	if opts.mintDelayFrom > 0 {
		t.Setenv("CREW_TEST_GITHUB_MINT_DELAY_FROM", strconv.Itoa(opts.mintDelayFrom))
	}
	if opts.failFirstMint {
		t.Setenv("CREW_TEST_GITHUB_FAIL_FIRST_MINT", "1")
	}

	socket := freeSocket(t)
	repos := opts.repos
	if len(repos) == 0 {
		repos = []string{testRepo}
	}
	p, stderr := startBrokerWithRepos(t, socket, repos, "--import="+harness)
	return &fakeBroker{process: p, stderr: stderr, log: logPath, socket: socket}
}

// startFatalBroker is startFakeBroker preloaded to deliver an unhandled rejection once
// a token has been minted. hang makes the fake's revoke never settle.
func startFatalBroker(t *testing.T, hang string) *fakeBroker {
	t.Helper()
	return startFakeBroker(t, fakeGitHubOptions{rejectOnMint: true, hangRevoke: hang != ""})
}

// startBroker launches the real broker on socket and waits for its health route. The
// nodeFlags are spliced in ahead of the script. It returns the process and its stderr.
func startBroker(t *testing.T, socket string, nodeFlags ...string) (*Process, *syncBuffer) {
	t.Helper()
	return startBrokerWithRepos(t, socket, []string{testRepo}, nodeFlags...)
}

// startBrokerWithRepos is startBroker for a test that needs more than the one
// repository the broker is usually allowlisted for.
func startBrokerWithRepos(t *testing.T, socket string, repos []string, nodeFlags ...string) (*Process, *syncBuffer) {
	t.Helper()
	p, err := Command(context.Background(), Config{
		AppID:          "12345",
		PrivateKey:     testPrivateKey(t),
		Repos:          []byte(strings.Join(repos, "\n") + "\n"),
		Socket:         socket,
		InstallationID: "999",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Cleanup)

	if len(nodeFlags) > 0 {
		args := append([]string{p.Cmd.Args[0]}, nodeFlags...)
		p.Cmd.Args = append(args, p.Cmd.Args[1:]...)
	}

	var stderr syncBuffer
	p.Cmd.Stderr = &stderr
	if err := p.Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.Cmd.Process.Kill()
		_ = p.Cmd.Wait()
	})
	waitForHealth(t, socket, &stderr)
	return p, &stderr
}

// testRepo is the one repository the broker under test is allowlisted for.
const testRepo = "aditya-sathish-rao/crew-sandbox"

// mint asks the broker for one token. A fatal-path test only needs the broker to be
// holding a token it must revoke on the way out.
func mint(t *testing.T, socket, task string) {
	t.Helper()
	body := strings.NewReader(
		fmt.Sprintf(`{"task":%q,"repo":%q}`, task, testRepo),
	)
	response, err := clientOn(socket).Post(brokerURL()+"/token", "application/json", body)
	if err != nil {
		t.Fatalf("mint %s: %v", task, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		t.Fatalf("mint %s = %d: %s", task, response.StatusCode, payload)
	}
}

// postMint is one POST /token with the broker's answer decoded, for tests that assert
// on the status rather than only that the mint succeeded.
func postMint(socket, task, supersedes string) (int, map[string]any, error) {
	return postMintFor(socket, task, testRepo, supersedes)
}

// postMintFor is postMint for a test that names a repository other than testRepo.
func postMintFor(socket, task, repo, supersedes string) (int, map[string]any, error) {
	body := fmt.Sprintf(`{"task":%q,"repo":%q`, task, repo)
	if supersedes != "" {
		body += fmt.Sprintf(`,"supersedes":%q`, supersedes)
	}
	body += "}"
	response, err := clientOn(socket).Post(
		brokerURL()+"/token",
		"application/json",
		strings.NewReader(body),
	)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return response.StatusCode, nil, err
	}
	return response.StatusCode, payload, nil
}

// issuedCount is what the broker reports holding, which is the number of live tokens.
func issuedCount(t *testing.T, socket string) int {
	t.Helper()
	response, err := clientOn(socket).Get(brokerURL() + "/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	defer response.Body.Close()
	var health struct {
		Issued int `json:"issued"`
	}
	if err := json.NewDecoder(response.Body).Decode(&health); err != nil {
		t.Fatalf("health: %v", err)
	}
	return health.Issued
}

// waitForLog waits until the fake GitHub has recorded a line containing substr, so a
// test can act while the broker is inside a request rather than racing it.
func waitForLog(t *testing.T, path, substr string) {
	t.Helper()
	waitForLogCount(t, path, substr, 1)
}

// waitForLogCount is waitForLog for the nth occurrence, so a test can tell which of two
// requests the broker is inside.
func waitForLogCount(t *testing.T, path, substr string, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if body, err := os.ReadFile(path); err == nil && strings.Count(string(body), substr) >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the fake GitHub never recorded %d occurrences of %q", n, substr)
}

// rawStatus writes bytes straight to a socket, so a request Go's client would refuse
// to build still reaches the server. It returns the status code.
func rawStatus(t *testing.T, socket, raw string) int {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("reading the status line: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		t.Fatalf("unexpected status line %q", line)
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("unexpected status line %q", line)
	}
	return code
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the fake GitHub log: %v", err)
	}
	return string(body)
}

// mintBody is the body the broker sent to the access-token endpoint, as the fake
// GitHub recorded it: the request line is followed by its BODY line.
func mintBody(t *testing.T, path string) string {
	t.Helper()
	lines := strings.Split(readLog(t, path), "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, "POST https://api.github.com/app/installations/") ||
			!strings.HasSuffix(line, "/access_tokens") {
			continue
		}
		if i+1 < len(lines) && strings.HasPrefix(lines[i+1], "BODY ") {
			return strings.TrimPrefix(lines[i+1], "BODY ")
		}
		t.Fatalf("the fake recorded no body for the mint\n%s", strings.Join(lines, "\n"))
	}
	t.Fatalf("the broker never asked for a token\n%s", strings.Join(lines, "\n"))
	return ""
}

// brokerURL is the placeholder base the socket client dials: a Unix socket has no
// host, so the name is never resolved.
func brokerURL() string {
	return "http://broker"
}

// clientOn is the legitimate caller: it dials the broker's socket, which the kernel
// admits because this process is the account that owns it.
func clientOn(socket string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: unixTransport(socket)}
}

// testPrivateKey mints a throwaway RSA key so the broker's startup validation
// passes without a vault.
func testPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

// shortTempDir is a temp directory with a short name. `sun_path` is 104 bytes on
// darwin, terminator included, and the broker refuses a longer socket path rather
// than failing inside bind; `t.TempDir()` embeds the test's name and can exceed that
// on a machine whose TMPDIR is already deep, which would make the length limit look
// like a broker bug.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// freeSocket is a path in a fresh temp directory, so each test gets a socket of its
// own. The broker replaces the old port with a socket, so there is no port to race
// for and nothing to bind before the test starts.
func freeSocket(t *testing.T) string {
	t.Helper()
	return filepath.Join(shortTempDir(t), "crew-sandbox", "broker.sock")
}

func waitForHealth(t *testing.T, socket string, stderr *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		response, err := clientOn(socket).Get(brokerURL() + "/health")
		if err == nil {
			_ = response.Body.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not start listening\n%s", socket, stderr)
}

// syncBuffer collects the broker's stderr so a failure can quote it. The test
// reads it only after the process is gone, so no lock is needed.
type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
