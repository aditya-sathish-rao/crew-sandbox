package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
)

// testToken is what the fake broker mints. It is a distinctive string so a test can
// look for it anywhere it must not appear.
const testToken = "ghs_repository_mode_test_token"

// brokerRequest is one request the fake broker saw, in the order it arrived.
type brokerRequest struct {
	Method string
	Path   string
	Body   string
}

// fakeBroker answers the three routes a repository-mode run uses and records
// everything it was asked, so the test can assert on the conversation rather than on
// the run's own report of it. It listens on a Unix socket, like the real broker: the
// socket is what authenticates a caller, so a fake on a TCP port would not exercise
// the transport the run actually uses.
type fakeBroker struct {
	server *http.Server
	socket string
	repos  []string
	// mintStatus, when set, makes POST /token fail with that status and a message, so
	// a refusal can be tested without a real GitHub App. mintFailAfter lets that many
	// mints succeed first, so a test can break the credential a publish needs without
	// breaking the one the clone got.
	mintStatus    int
	mintMessage   string
	mintFailAfter int
	// cloneExpired makes the first token report an expiry in the past, which is what a
	// command that ran longer than the token's hour leaves behind.
	cloneExpired bool

	mu       sync.Mutex
	mints    int
	requests []brokerRequest
	// held is the token handed out for a task and not yet replaced or revoked, the way
	// the real broker's table works: a mint for a task that still holds one is refused
	// unless it presents that token.
	held map[string]string
	// revoked records the tokens the broker gave up, in order: the ones a replacement
	// superseded and the ones revoked by DELETE.
	revoked []string
}

// tokenFor names the token the nth mint hands out. The clone's is the distinctive
// constant the other tests look for; later ones are marked, so a test can tell which
// credential a push presented.
func (b *fakeBroker) tokenFor(mint int) string {
	if mint <= 1 {
		return testToken
	}
	return fmt.Sprintf("%s-%d", testToken, mint)
}

func newFakeBroker(t *testing.T, repos ...string) *fakeBroker {
	t.Helper()
	b := &fakeBroker{repos: repos, held: map[string]string{}}
	// `sun_path` is 104 bytes on darwin, so the socket lives directly under the
	// shortest temp root the test can use rather than under its own long temp path.
	dir, err := os.MkdirTemp("/tmp", "crewb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	b.socket = filepath.Join(dir, "b.sock")
	listener, err := net.Listen("unix", b.socket)
	if err != nil {
		t.Fatal(err)
	}
	b.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.requests = append(b.requests, brokerRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		b.mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "issued": 0, "repos": b.repos})
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			var mintBody struct {
				Task       string `json:"task"`
				Supersedes string `json:"supersedes"`
			}
			_ = json.Unmarshal(body, &mintBody)
			b.mu.Lock()
			b.mints++
			mint := b.mints
			held, holding := b.held[mintBody.Task]
			b.mu.Unlock()
			if b.mintStatus != 0 && (b.mintFailAfter == 0 || mint > b.mintFailAfter) {
				w.WriteHeader(b.mintStatus)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": b.mintMessage})
				return
			}
			if holding && mintBody.Supersedes != held {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error": mintBody.Task + " already holds a token; a task is one run at a time",
				})
				return
			}
			expires := time.Now().Add(time.Hour)
			if mint == 1 && b.cloneExpired {
				expires = time.Now().Add(-time.Hour)
			}
			token := b.tokenFor(mint)
			b.mu.Lock()
			b.held[mintBody.Task] = token
			if holding {
				b.revoked = append(b.revoked, held)
			}
			b.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{
				"token":      token,
				"expires_at": expires.UTC().Format(time.RFC3339),
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/token/"):
			b.mu.Lock()
			task := strings.TrimPrefix(r.URL.Path, "/token/")
			if held := b.held[task]; held != "" {
				b.revoked = append(b.revoked, held)
			}
			delete(b.held, task)
			b.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = b.server.Serve(listener) }()
	t.Cleanup(func() { _ = b.server.Close() })
	return b
}

func (b *fakeBroker) socketPath(t *testing.T) string {
	t.Helper()
	return b.socket
}

func (b *fakeBroker) seen() []brokerRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]brokerRequest(nil), b.requests...)
}

// hold records a token the fake broker has already handed out, so a test can model a run
// that is still live.
func (b *fakeBroker) hold(task, token string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held[task] = token
}

func (b *fakeBroker) holding(task string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held[task]
}

// revokedTokens is every token the broker gave up, in the order it did.
func (b *fakeBroker) revokedTokens() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.revoked...)
}

// fakeGit puts a git on PATH that records its argv and answers the questions both
// sides of the bundle path ask: on the host, the bare clone, the bundle made for
// the guest, the bundle read back and the one push; in the guest, the clone made
// from the bundle, the branch created on it, no remote-tracking ref of that
// name, no stash, nothing dirty, one commit to publish, and a bundle naming the
// task branch written to stdout. It returns the directory holding it.
//
// The credential a host clone or push presents is read from the token file beside
// the helper named in argv - the helper lives in the host's scratch directory, so
// what is recorded proves the push ran on the host with the host's token, and a
// guest git, which is never given a helper, records nothing.
func fakeGit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$FM_FAKE_GIT_LOG"
presented=""
for a in "$@"; do
  case "$a" in credential.helper=*) helper=${a#credential.helper=} ;; esac
done
if [ -n "${helper:-}" ] && [ -r "$(dirname "$helper")/token" ]; then
  presented=$(cat "$(dirname "$helper")/token")
fi
case " $* " in
  *" clone "*)
    # Real git creates the clone directory (the host's bare scratch, or the
    # guest's work area); the run then works in it, so the fake has to leave
    # the same directory behind.
    eval "target=\${$#}"
    mkdir -p "$target"
    if [ -n "$presented" ]; then
      printf '%s\n' "$presented" >> "$FM_FAKE_GIT_LOG.token-clone"
    fi
    ;;
  *" bundle create "*)
    prev=""
    for a in "$@"; do
      if [ "$prev" = "create" ]; then target=$a; fi
      prev=$a
    done
    eval "last=\${$#}"
    if [ "$target" = "-" ]; then
      printf 'fake-bundle %s' "$last"
    else
      printf 'fake-bundle' > "$target"
    fi
    ;;
  *" bundle list-heads "*)
    eval "last=\${$#}"
    case "$(cat "$last" 2>/dev/null)" in
      *refs/heads/*) printf '0123456789abcdef0123456789abcdef01234567 %s\n' "$(cat "$last" | cut -d' ' -f2-)" ;;
      *) printf '0123456789abcdef0123456789abcdef01234567 refs/heads/agent/task-1\n' ;;
    esac
    ;;
  *" symbolic-ref "*) printf 'refs/heads/agent/%s\n' "${2##*/}" ;;
  *" switch "*" --create "*) : > "$FM_FAKE_GIT_LOG.created" ;;
  *" rev-parse "*" refs/remotes/"*) exit 1 ;;
  *" rev-parse "*" refs/stash"*) exit 1 ;;
  *" rev-parse "*) [ -e "$FM_FAKE_GIT_LOG.created" ] || exit 1 ;;
  *" rev-list "*) printf '1\n' ;;
  *" for-each-ref "*)
    # Only the host's scratch check is answered: in the guest, listing local
    # branches must answer nothing extra, or the unpublished-work report
    # would invent a branch the clone does not have.
    case " $* " in *scratch.git*) printf 'refs/heads/main\n' ;; esac
    ;;
  *" merge-base "*) exit 0 ;;
  *" push "*)
    printf '%s\n' "$presented" >> "$FM_FAKE_GIT_LOG.token"
    attempts=$(( $(cat "$FM_FAKE_GIT_LOG.attempts" 2>/dev/null || echo 0) + 1 ))
    echo "$attempts" > "$FM_FAKE_GIT_LOG.attempts"
    if [ "${FM_FAKE_GIT_FAIL_PUSHES:-0}" -ge "$attempts" ]; then
      exit 1
    fi
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FM_FAKE_GIT_LOG", filepath.Join(dir, "git.log"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// repositoryRunEnv is the state one repository-mode run needs from the test: no VM
// (a fake limactl), a guest home the run may write to, and a git that records instead
// of reaching a network.
type repositoryRunEnv struct {
	home       string
	gitLog     string
	limactlLog string
}

func newRepositoryRunEnv(t *testing.T, mounts string) repositoryRunEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	gitBin := fakeGit(t)
	// The clone and the push run in a login shell, because that is where the guest
	// exports its egress proxy. A login shell rebuilds PATH before the command runs, so
	// the fake git also has to be reachable the way a login shell reaches it - through
	// the profile this HOME owns. Without this the tests would either use the host's
	// real git or, on a machine without one, fail on a login shell's PATH rather than on
	// the code under test.
	// The banner is on purpose: a guest's login shell may print something of its own
	// (a consumer's home-manager activation can add profile scripts), and the clone's
	// path has to survive that rather than becoming the first line of it.
	profile := "echo 'crew-sandbox test login shell'\nexport PATH='" + gitBin + "':\"$PATH\"\n"
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	return repositoryRunEnv{
		home:       home,
		gitLog:     filepath.Join(gitBin, "git.log"),
		limactlLog: fakeLimactl(t, mounts),
	}
}

func (e repositoryRunEnv) gitArgv(t *testing.T) string {
	t.Helper()
	logged, err := os.ReadFile(e.gitLog)
	if err != nil {
		t.Fatal(err)
	}
	return string(logged)
}

// gitTokens is the credential each push presented, one per line, in order.
func (e repositoryRunEnv) gitTokens(t *testing.T) []string {
	t.Helper()
	presented, err := os.ReadFile(e.gitLog + ".token")
	if err != nil {
		t.Fatalf("git recorded no credential at push time: %v", err)
	}
	return strings.Fields(string(presented))
}

// gitCloneTokens is the credential each host clone presented, one per line.
func (e repositoryRunEnv) gitCloneTokens(t *testing.T) []string {
	t.Helper()
	presented, err := os.ReadFile(e.gitLog + ".token-clone")
	if err != nil {
		t.Fatalf("git recorded no credential at clone time: %v", err)
	}
	return strings.Fields(string(presented))
}

func TestRepositoryModeClonesAndPushesWithoutAHostMount(t *testing.T) {
	// The whole point: the guest gets a clone on its own disk, and the change leaves
	// as a branch. Nothing from the host is mounted, so nothing the agent plants can
	// run on the operator's machine.
	env := newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")

	// The command records where it started: the clone, not the guest's home and not a
	// host directory.
	if err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "sh", "-c", `pwd -P > "$HOME/cwd"`}); err != nil {
		t.Fatalf("run: %v", err)
	}

	mounts, err := os.ReadFile(env.limactlLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mounts), "mounts +=") {
		t.Fatalf("repository mode asked limactl for a mount:\n%s", mounts)
	}
	cwd, err := os.ReadFile(filepath.Join(env.home, "cwd"))
	if err != nil {
		t.Fatalf("the command never ran: %v", err)
	}
	work, err := filepath.EvalSymlinks(filepath.Join(env.home, "work", "task-1"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(cwd)) != work {
		t.Fatalf("the command ran in %q, want the guest's clone at %q", strings.TrimSpace(string(cwd)), work)
	}

	git := env.gitArgv(t)
	for _, want := range []string{
		// The host fetches into its bare scratch repository...
		"clone --bare --quiet https://github.com/acme/widget.git",
		// ...sends a bundle, from which the guest clones...
		"clone --quiet",
		"incoming.bundle",
		"switch --quiet --create agent/task-1",
		// ...and the host alone pushes, naming only the task branch, from its
		// staging ref. No git in the guest is ever asked to push.
		"push --quiet origin refs/crew/incoming/task-1:refs/heads/agent/task-1",
	} {
		if !strings.Contains(git, want) {
			t.Fatalf("git never ran %q; git argv was:\n%s", want, git)
		}
	}
	if strings.Contains(git, "push --quiet origin refs/heads/agent/task-1") {
		t.Fatalf("a push named the task branch as its source, which only a guest-side push would do:\n%s", git)
	}
}

func TestRepositoryModeReturnsTheGuestExitStatus(t *testing.T) {
	// The contract is the same as the mount path's: the command's own exit status decides
	// the run's. Wrapping it in a generic failure would tell an orchestrator that the run
	// broke rather than that the command said no.
	newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")

	err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "sh", "-c", "exit 7"})
	var exit exitError
	if !errors.As(err, &exit) {
		t.Fatalf("repository mode did not return an exit status: %v", err)
	}
	if exit.code != 7 {
		t.Fatalf("exit code = %d, want 7", exit.code)
	}
}

func TestRepositoryModeKeepsTheTokenOutOfEveryArgvAndTheGuest(t *testing.T) {
	// The token never crosses into the guest at all, in any form: not in an argv
	// on either side (an argument is visible to every process that can see it),
	// not in a file in the guest's home, and not in the bundle that seeds the
	// clone. It exists only in the host scratch directory's 0600 token file,
	// which the run removes.
	env := newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")

	if err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "true"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Contains(env.gitArgv(t), testToken) {
		t.Fatalf("the token appeared in a git argument:\n%s", env.gitArgv(t))
	}
	limactl, err := os.ReadFile(env.limactlLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(limactl), testToken) {
		t.Fatalf("the token appeared in a limactl argument:\n%s", limactl)
	}
	// And the step that carries the bundle into the guest is the agent wrapper,
	// like every other guest command.
	if !strings.Contains(string(limactl), "sudo -n -u agent -H -- bash -c") {
		t.Fatalf("the bundle was written as some other account:\n%s", limactl)
	}
	// Nothing the guest held at any point observable after the run - its home,
	// the clone included - contains the token.
	leaked := ""
	_ = filepath.Walk(env.home, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		body, readErr := os.ReadFile(path)
		if readErr == nil && strings.Contains(string(body), testToken) {
			leaked = path
		}
		return nil
	})
	if leaked != "" {
		t.Fatalf("the guest held the token in %s", leaked)
	}
}

func TestRepositoryModeNeverHandsATokenToTheGuest(t *testing.T) {
	// While the command runs, the guest holds the bundle it was sent and no token
	// and no credential helper; afterwards neither side holds a token. The broker
	// is asked twice - once to fetch on the host before the guest starts, once to
	// push on the host after it finishes - and both tokens are revoked, so at no
	// point in the run does a live token exist inside the guest.
	env := newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")

	observed := filepath.Join(env.home, "observed-bundle")
	command := "test ! -e \"$HOME/.crew/task-1/token\" && test ! -e \"$HOME/.crew/task-1/credential.sh\" && cp \"$HOME/.crew/task-1/incoming.bundle\" " + observed
	if err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "sh", "-c", command}); err != nil {
		t.Fatalf("run: %v", err)
	}

	got, err := os.ReadFile(observed)
	if err != nil {
		t.Fatalf("the guest never saw the bundle: %v", err)
	}
	if !strings.HasPrefix(string(got), "fake-bundle") || strings.Contains(string(got), testToken) {
		t.Fatalf("the guest saw %q, want the bundle and no token", got)
	}
	if _, err := os.Stat(filepath.Join(env.home, ".crew", "task-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the bundle directory outlived the run: %v", err)
	}

	mints := 0
	for _, request := range broker.seen() {
		if request.Method == http.MethodPost && request.Path == "/token" {
			mints++
			var body map[string]string
			if err := json.Unmarshal([]byte(request.Body), &body); err != nil {
				t.Fatalf("the mint body was not json: %v", err)
			}
			if body["task"] != "task-1" || body["repo"] != "acme/widget" {
				t.Fatalf("minted for %+v, want task-1 of acme/widget", body)
			}
		}
	}
	if mints != 2 {
		t.Fatalf("the broker minted %d tokens, want the fetch token and the push token", mints)
	}
	if revoked := broker.revokedTokens(); len(revoked) != 2 {
		t.Fatalf("the broker revoked %v, want both tokens", revoked)
	}
	if held := broker.holding("task-1"); held != "" {
		t.Fatalf("a token is still live after the run: %q", held)
	}
}

// TestRepositoryRunTearsDownOnAHangup covers the exit a long run actually takes: a
// terminal tab closes or an ssh session drops, and the process gets SIGHUP. The teardown
// is not best effort - it takes the guest's copy out and revokes the token - so a hangup
// has to run it the way Ctrl-C does instead of dying on the signal's default disposition.
func TestRepositoryRunTearsDownOnAHangup(t *testing.T) {
	env := newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")

	cmd := exec.Command(os.Args[0], "-test.run=^TestRepositoryRunThatBlocksInTheGuest$")
	cmd.Env = append(os.Environ(),
		"FM_HANGUP_HELPER=1",
		"FM_HANGUP_SOCKET="+broker.socketPath(t),
	)
	// The child's output goes to a file rather than a pipe: os/exec Wait does not return
	// while a pipe a grandchild inherited is still open, and the guest command under test
	// is exactly such a grandchild.
	logPath := filepath.Join(t.TempDir(), "run.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	output := func() string {
		body, _ := os.ReadFile(logPath)
		return string(body)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	finished := false
	t.Cleanup(func() {
		if !finished {
			_ = cmd.Process.Kill()
		}
	})

	// The guest command is running - its argv is in the limactl log - when the hangup
	// arrives, so the signal lands on the run rather than on its startup.
	waitForFileContents(t, env.limactlLog, "sleep 30", output)
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("the run was already gone before the hangup: %v\n%s", err, output())
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		finished = true
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		finished = true
		t.Fatalf("the run did not stop after a hangup\n%s", output())
	}

	// The teardown's guest half: the bundle directory the run sent in is gone.
	// There is no token for the broker to revoke on this path - the fetch token
	// was revoked before the command started, and the publish that follows the
	// cancelled command mints and revokes its own - so nothing is live in the
	// broker either.
	if _, err := os.Stat(filepath.Join(env.home, ".crew", "task-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the bundle directory outlived a hangup: %v\n%s", err, output())
	}
	if held := broker.holding("task-1"); held != "" {
		t.Fatalf("a token outlived a hangup: %q (broker saw %+v)\n%s", held, broker.seen(), output())
	}
}

// TestRepositoryRunThatBlocksInTheGuest is the child half of
// TestRepositoryRunTearsDownOnAHangup: it runs the real CLI, so the signal arrives at a
// real process rather than at a context the test cancelled itself.
func TestRepositoryRunThatBlocksInTheGuest(t *testing.T) {
	if os.Getenv("FM_HANGUP_HELPER") != "1" {
		t.Skip("the hangup test runs this in a child process")
	}
	_ = run([]string{
		"run", "--repository", "acme/widget", "--task", "task-1",
		"--broker-socket", os.Getenv("FM_HANGUP_SOCKET"),
		"--", "sleep", "30",
	})
}

// waitForFileContents waits until path contains substr, so a test can act at a point in
// another process's run rather than racing it.
func waitForFileContents(t *testing.T, path, substr string, output func() string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if body, err := os.ReadFile(path); err == nil && strings.Contains(string(body), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never contained %q\n%s", path, substr, output())
}

func TestPublishMintsItsOwnTokenOnTheHost(t *testing.T) {
	// Two tokens cross the broker in a run and neither is the other's replacement:
	// one mints to fetch on the host before the guest starts and is revoked as
	// soon as the fetch lands, and one mints to push on the host after the guest
	// finishes and is revoked as soon as the push is done. Neither is ever handed
	// to the guest, so a run of any length has no credential in the guest to
	// expire, refresh or take back.
	env := newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")

	if err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "true"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(env.gitArgv(t), "push --quiet origin refs/crew/incoming/task-1:refs/heads/agent/task-1") {
		t.Fatalf("the run did not publish:\n%s", env.gitArgv(t))
	}
	if presented := env.gitCloneTokens(t); len(presented) != 1 || presented[0] != testToken {
		t.Fatalf("the host fetch presented %v, want the first minted token %s", presented, testToken)
	}
	if presented := env.gitTokens(t); len(presented) != 1 || presented[0] != testToken+"-2" {
		t.Fatalf("the host push presented %v, want the second minted token %s", presented, testToken+"-2")
	}

	var order []string
	for _, request := range broker.seen() {
		if strings.HasPrefix(request.Path, "/token") {
			order = append(order, request.Method+" "+request.Path)
		}
	}
	want := []string{
		"POST /token",
		"DELETE /token/task-1",
		"POST /token",
		"DELETE /token/task-1",
	}
	if strings.Join(order, ", ") != strings.Join(want, ", ") {
		t.Fatalf("the run asked the broker for %v, want %v", order, want)
	}
	for _, request := range broker.seen() {
		if request.Method == http.MethodPost && strings.Contains(request.Body, "supersedes") {
			t.Fatalf("a mint presented a superseded token this design no longer has: %s", request.Body)
		}
	}
}

func TestASecondRunOfATaskIsRefusedInsteadOfTakingTheLiveToken(t *testing.T) {
	// A task is one run at a time. The broker will not hand out a token for a task that
	// still holds one, so a second run of the same --task fails at the mint: it never
	// touches the clone and never revokes the credential the live run is using.
	env := newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")
	broker.hold("task-1", testToken)

	err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "true"})
	if err == nil {
		t.Fatal("a second run of the same task took over the live one")
	}
	if !strings.Contains(err.Error(), "already holds a token") {
		t.Fatalf("the refusal does not name the held token: %v", err)
	}
	if _, statErr := os.Stat(env.gitLog); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the refused run worked in the task's clone: %v", statErr)
	}
	for _, request := range broker.seen() {
		if request.Method == http.MethodDelete {
			t.Fatalf("the refused run revoked the live run's token: %+v", broker.seen())
		}
	}
	if held := broker.holding("task-1"); held != testToken {
		t.Fatalf("the live run's token is now %q, want %s", held, testToken)
	}
}

func TestAPushTheHostRefusesIsNotRetriedOrForced(t *testing.T) {
	// The host push is made once, with a token minted seconds before it, and it
	// never forces: a refusal is the remote saying no - most often a branch that
	// moved since the host fetched - and a fresh token would not change that
	// answer. Retrying or forcing would only risk replacing commits upstream.
	// The token is still revoked, so nothing is left live by the failure.
	env := newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")
	t.Setenv("FM_FAKE_GIT_FAIL_PUSHES", "9")

	err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "true"})
	if err == nil {
		t.Fatal("the run reported a publish that never happened")
	}
	if !strings.Contains(err.Error(), "host could not push agent/task-1") {
		t.Fatalf("the failure does not name the host push: %v", err)
	}
	argv := env.gitArgv(t)
	if pushes := strings.Count(argv, "push --quiet origin refs/crew/incoming/task-1:refs/heads/agent/task-1"); pushes != 1 {
		t.Fatalf("the host pushed %d times, want exactly once:\n%s", pushes, argv)
	}
	if strings.Contains(argv, "--force") {
		t.Fatalf("a git push was forced:\n%s", argv)
	}
	if presented := env.gitTokens(t); len(presented) != 1 || presented[0] != testToken+"-2" {
		t.Fatalf("the push presented %v, want the token minted for it", presented)
	}
	if held := broker.holding("task-1"); held != "" {
		t.Fatalf("the failed push left a token live: %q", held)
	}
}

func TestPublishSaysWhenTheBrokerCannotIssueACredential(t *testing.T) {
	// A publish whose credential cannot be minted has to fail as that, not as a
	// push error: the operator can act on the first and not on the second. The
	// fetch token was already revoked when its fetch landed, so a publish mint
	// that fails leaves the broker holding nothing for this task.
	newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")
	broker.mintStatus = http.StatusBadGateway
	broker.mintMessage = "the App could not mint a token"
	broker.mintFailAfter = 1

	err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "true"})
	if err == nil {
		t.Fatal("the run published without a credential for the push")
	}
	if !strings.Contains(err.Error(), "could not issue a credential") {
		t.Fatalf("the failure does not name the broker: %v", err)
	}
	if revoked := broker.revokedTokens(); len(revoked) != 1 || revoked[0] != testToken {
		t.Fatalf("the broker revoked %v, want only the fetch token %s", revoked, testToken)
	}
	if held := broker.holding("task-1"); held != "" {
		t.Fatalf("the run's token is still held after the failure: %q", held)
	}
}

func TestRepositoryModeRefusesAnUnreachableBroker(t *testing.T) {
	// A run that cannot publish leaves nothing to review, so the missing broker has to
	// fail the run before the agent starts rather than at the push.
	t.Setenv("HOME", t.TempDir())
	fakeLimactl(t, "")
	// A socket path nothing is listening on: a directory the test owns, with no
	// listener created.
	dir, err := os.MkdirTemp("/tmp", "crewb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	port := filepath.Join(dir, "b.sock")

	err = run([]string{"run", "--repository", "acme/widget", "--broker-socket", port, "--", "true"})
	if err == nil {
		t.Fatal("repository mode started with no broker running")
	}
	if !strings.Contains(err.Error(), "not answering") {
		t.Fatalf("the refusal does not name the broker: %v", err)
	}
}

func TestRepositoryModeRefusesARepositoryTheBrokerWillNotMintFor(t *testing.T) {
	newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")

	err := run([]string{"run", "--repository", "someone/else", "--broker-socket", broker.socketPath(t), "--", "true"})
	if err == nil {
		t.Fatal("repository mode started for a repository outside the allowlist")
	}
	if !strings.Contains(err.Error(), "allowlist") || !strings.Contains(err.Error(), "someone/else") {
		t.Fatalf("the refusal does not name the repository and the allowlist: %v", err)
	}
	// The failure is the operator's chance to learn the required form, so it names it.
	if !strings.Contains(err.Error(), "OWNER/NAME") {
		t.Fatalf("the refusal does not say how an allowlist entry is spelled: %v", err)
	}
}

func TestRepositoryModeRefusesAMintTheBrokerRejects(t *testing.T) {
	// The broker's own explanation has to survive: it is what tells the operator which
	// lock refused, and a bare status code would hide it.
	newRepositoryRunEnv(t, "")
	broker := newFakeBroker(t, "acme/widget")
	broker.mintStatus = http.StatusConflict
	broker.mintMessage = "task-1 holds a token for acme/widget, not acme/gadget; a task takes one repository"

	err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", broker.socketPath(t), "--", "true"})
	if err == nil {
		t.Fatal("repository mode started after the broker refused to mint")
	}
	if !strings.Contains(err.Error(), "holds a token for") {
		t.Fatalf("the broker's refusal was lost: %v", err)
	}
}

func TestRepositoryModeRefusesAnInstanceWithAMount(t *testing.T) {
	// An instance created with a workspace keeps that mount for its whole life, so
	// repository mode must refuse rather than run with a host directory still attached.
	// The host records that it belongs to this repository, so the guest is kept and the
	// mount check is what refuses it rather than the destroy-and-replace path.
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	fakeGit(t)
	logPath := fakeLimactl(t, mountJSON(t, dir, false))
	broker := newFakeBroker(t, "acme/widget")
	record, err := guestStatePath("crew-sandbox", ".repository")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte("acme/widget\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	err = run([]string{"run", "--repository", "acme/widget", "--broker-socket", broker.socketPath(t), "--", "true"})
	if !errors.Is(err, lima.ErrMountsNotApplied) {
		t.Fatalf("repository mode ran against an instance with a mount: %v", err)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	if strings.Contains(string(logged), "delete") {
		t.Fatalf("a guest recorded as holding this repository was destroyed instead of refused:\n%s", logged)
	}
}

func TestRepositoryModeRefusesAFlagItWouldIgnore(t *testing.T) {
	// Each of these would otherwise run a different run than the operator described:
	// a mount they believe is gone, a writable mount that was never applied, a command
	// run somewhere other than the clone.
	t.Setenv("HOME", t.TempDir())
	broker := newFakeBroker(t, "acme/widget")
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "a workspace alongside a repository",
			args: []string{"--workspace", t.TempDir()},
			want: "--repository and --workspace are exclusive",
		},
		{
			name: "writable without a mount",
			args: []string{"--writable"},
			want: "--writable makes --workspace writable",
		},
		{
			name: "a workdir other than the clone",
			args: []string{"--workdir", "/tmp"},
			want: "--workdir is not used with --repository",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string{"run", "--repository", "acme/widget", "--broker-socket", broker.socketPath(t)}, c.args...)
			args = append(args, "--", "true")
			err := run(args)
			if err == nil {
				t.Fatalf("run accepted %s", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the refusal does not say %q: %v", c.want, err)
			}
		})
	}
}

func TestRepositoryModeRefusesASecondRepository(t *testing.T) {
	// One token, one repository, one branch. A second repository has nowhere to go, so
	// the refusal names both rather than silently taking the last one.
	t.Setenv("HOME", t.TempDir())
	broker := newFakeBroker(t, "acme/widget", "acme/gadget")
	for _, value := range []struct {
		name string
		args []string
	}{
		{"two flags", []string{"--repository", "acme/widget", "--repository", "acme/gadget"}},
		{"one comma-separated value", []string{"--repository", "acme/widget,acme/gadget"}},
	} {
		t.Run(value.name, func(t *testing.T) {
			args := append([]string{"run"}, value.args...)
			args = append(args, "--broker-socket", broker.socketPath(t), "--", "true")
			err := run(args)
			if err == nil {
				t.Fatal("run accepted two repositories")
			}
			if !strings.Contains(err.Error(), "one token, one repository, one branch") {
				t.Fatalf("the refusal does not name the decision: %v", err)
			}
		})
	}
}

func TestRepositoryModeRefusesANameItCannotUse(t *testing.T) {
	// A refusal has to name the rule the id broke: one that lists fewer rules than the
	// check enforces tells the operator to fix something that is not wrong.
	t.Setenv("HOME", t.TempDir())
	broker := newFakeBroker(t, "acme/widget")
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"a repository without an owner", []string{"--repository", "widget"}, "is not OWNER/NAME"},
		{"a task that climbs out of the work area", []string{"--repository", "acme/widget", "--task", ".."}, "may not contain '..'"},
		{"a task ending in a dot, which git refuses as a ref", []string{"--repository", "acme/widget", "--task", "task."}, "end in a dot"},
		{"a task ending in .lock, which git refuses as a ref", []string{"--repository", "acme/widget", "--task", "deploy.lock"}, "end in '.lock'"},
		{"a task longer than the ref allows", []string{"--repository", "acme/widget", "--task", strings.Repeat("x", 129)}, "128 characters"},
		{"a task with a slash", []string{"--repository", "acme/widget", "--task", "a/b"}, "use only A-Z, a-z, 0-9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string{"run"}, c.args...)
			args = append(args, "--broker-socket", broker.socketPath(t), "--", "true")
			err := run(args)
			if err == nil {
				t.Fatalf("run accepted %s", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the refusal does not say %q: %v", c.want, err)
			}
		})
	}
}

func TestRunRefusesARepositoryFlagWithoutARepository(t *testing.T) {
	// --task and --broker-socket name things that only exist in repository mode.
	// Ignoring them would run a different run than the operator described.
	fakeLimactl(t, "")
	for _, args := range [][]string{
		{"run", "--task", "task-1", "--", "true"},
		{"run", "--broker-socket", "/tmp/crew-broker.sock", "--", "true"},
	} {
		err := run(args)
		if err == nil {
			t.Fatalf("run accepted %v", args)
		}
		if !strings.Contains(err.Error(), "pass --repository too") {
			t.Fatalf("the refusal does not name the missing flag: %v", err)
		}
	}
}

func TestValidTask(t *testing.T) {
	for _, task := range []string{"crew-7f3a", "task_1", "a", "A1.b-c_d"} {
		if !validTask(task) {
			t.Errorf("validTask(%q) = false, want true", task)
		}
	}
	for _, task := range []string{"", ".", "..", ".hidden", "task.", "a..b", "a/b", "a b", "deploy.lock", strings.Repeat("x", 129)} {
		if validTask(task) {
			t.Errorf("validTask(%q) = true, want false", task)
		}
	}
}

func TestRepositoryListRefusesASecondRepository(t *testing.T) {
	var list repositoryList
	if err := list.Set("acme/widget"); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0] != "acme/widget" {
		t.Fatalf("Set left %v", list)
	}
	// Repeating the same repository is the same ask, so it is not a second one.
	if err := list.Set("acme/widget"); err != nil {
		t.Fatalf("a duplicate repository was refused: %v", err)
	}
	if err := list.Set("acme/gadget"); err == nil {
		t.Fatal("a second repository was accepted")
	}
	if err := list.Set(""); err == nil {
		t.Fatal("an empty value was accepted")
	}
}

func TestNewTaskIsUsableAndDistinct(t *testing.T) {
	seen := map[string]bool{}
	for range 20 {
		task, err := newTask()
		if err != nil {
			t.Fatal(err)
		}
		if !validTask(task) {
			t.Fatalf("newTask produced %q, which validTask refuses", task)
		}
		if seen[task] {
			t.Fatalf("newTask produced %q twice", task)
		}
		seen[task] = true
	}
}

// TestGuestScriptsUseGitTheWayGitWorks runs the scripts that talk to git against a
// real repository. The fake git in the other tests checks what this tool asks for;
// this one checks that git accepts the ask - the branch creation, the count that
// decides whether anything leaves, the refspec, and the credential helper's answer.
func TestGuestScriptsUseGitTheWayGitWorks(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the guest scripts have nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")

	work := filepath.Join(home, "work", "task-1")
	gitIn(t, gitBin, "", "clone", "--quiet", origin, work)
	gitIn(t, gitBin, work, "switch", "--quiet", "--create", "agent/task-1")
	// A tag whose name is also a branch name: `%(refname:short)` and `--short HEAD` then
	// hand back a `heads/`-prefixed name, which a script that pastes it into a ref path
	// turns into refs/heads/heads/... and git refuses.
	gitIn(t, gitBin, work, "tag", "agent/task-1")

	if dirty := bashScript(t, statusScript, work); strings.TrimSpace(dirty) != "" {
		t.Fatalf("a clean clone reported changes: %q", dirty)
	}
	if err := os.WriteFile(filepath.Join(work, "change.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if dirty := bashScript(t, statusScript, work); strings.TrimSpace(dirty) == "" {
		t.Fatal("status --porcelain did not report an uncommitted file")
	}
	gitIn(t, gitBin, work, "add", "change.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "work")

	// One commit is waiting to leave, the push carries it, and afterwards nothing is.
	if pending := bashScript(t, pendingScript, work, "task-1"); strings.TrimSpace(pending) != "1" {
		t.Fatalf("pending count = %q, want 1", pending)
	}
	publishViaBundle(t, gitBin, work, "task-1", origin)
	if pending := bashScript(t, pendingScript, work, "task-1"); strings.TrimSpace(pending) != "0" {
		t.Fatalf("pending count after push = %q, want 0", pending)
	}

	pushed := strings.TrimSpace(gitIn(t, gitBin, origin, "rev-parse", "refs/heads/agent/task-1"))
	if pushed != strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "HEAD")) {
		t.Fatalf("origin has %s on agent/task-1, the clone has %s", pushed, gitIn(t, gitBin, work, "rev-parse", "HEAD"))
	}

	// Publishing the same tip again is a fast-forward that changes nothing, and the count
	// must not claim there is something to push when there is not.
	publishViaBundle(t, gitBin, work, "task-1", origin)

	// Committed work that agent/task-1 does not carry has to be reported, or the run
	// prints "nothing to push" while the only exit for that work goes unused.
	if report := strings.TrimSpace(bashScript(t, unpublishedScript, work, "task-1")); report != "" {
		t.Fatalf("a clone on agent/task-1 with everything pushed reported unpublished work: %q", report)
	}
	// Where HEAD sits is not the question; whether it holds work the task branch does
	// not is. A branch that is only another name for the task tip has nothing to report.
	gitIn(t, gitBin, work, "switch", "--quiet", "--create", "look")
	if report := strings.TrimSpace(bashScript(t, unpublishedScript, work, "task-1")); report != "" {
		t.Fatalf("a branch at the task tip with nothing unpublished was reported as %q", report)
	}
	gitIn(t, gitBin, work, "switch", "--quiet", "agent/task-1")
	gitIn(t, gitBin, work, "branch", "--quiet", "--delete", "look")
	gitIn(t, gitBin, work, "switch", "--quiet", "--create", "fix")
	if err := os.WriteFile(filepath.Join(work, "elsewhere.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "elsewhere.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "elsewhere")
	report := bashScript(t, unpublishedScript, work, "task-1")
	if !strings.Contains(report, "HEAD is fix") || !strings.Contains(report, "fix holds 1 commit") {
		t.Fatalf("a commit on another branch was reported as %q", report)
	}
	// The report is the wire between the script and the run: the same bytes have to
	// become the refusal, or a rename on either side leaves the run publishing work it
	// was about to drop.
	refusal := unpublishedRefusal("agent/task-1", work, report)
	if refusal == nil {
		t.Fatalf("the report did not become the run's refusal: %q", report)
	}
	if !strings.Contains(refusal.Error(), "fix holds 1 commit") {
		t.Fatalf("the refusal dropped the report: %v", refusal)
	}
	// Switching back to the task branch does not make the commit on fix disappear, and
	// the task branch itself is clean and up to date at this point.
	gitIn(t, gitBin, work, "switch", "--quiet", "agent/task-1")
	if report := bashScript(t, unpublishedScript, work, "task-1"); !strings.Contains(report, "fix holds 1 commit") {
		t.Fatalf("a commit left on another branch was not reported from the task branch: %q", report)
	}
	gitIn(t, gitBin, work, "checkout", "--quiet", "--detach")
	if report := bashScript(t, unpublishedScript, work, "task-1"); strings.Contains(report, "detached") {
		t.Fatalf("a detached HEAD at the task tip was reported as %q", report)
	}
	if err := os.WriteFile(filepath.Join(work, "detached.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "detached.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "detached")
	if report := bashScript(t, unpublishedScript, work, "task-1"); !strings.Contains(report, "detached") {
		t.Fatalf("a detached HEAD with a new commit was reported as %q", report)
	}
	gitIn(t, gitBin, work, "switch", "--quiet", "agent/task-1")

	// Once fix is merged into the task branch its commit leaves with it, so nothing is
	// stranded any more and the run must not refuse to publish.
	gitIn(t, gitBin, work, "merge", "--ff-only", "--quiet", "fix")
	if report := bashScript(t, unpublishedScript, work, "task-1"); strings.TrimSpace(report) != "" {
		t.Fatalf("a side branch merged into agent/task-1 was reported as unpublished: %q", report)
	}

	// A commit origin already has is not work the run would drop. The agent detaching at
	// origin's advanced main while the merged work is still only on the task branch must
	// publish it rather than refuse because HEAD is somewhere else.
	if err := os.WriteFile(filepath.Join(seed, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "later.txt")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "later")
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, work, "fetch", "--quiet", "origin")
	gitIn(t, gitBin, work, "checkout", "--quiet", "--detach", "origin/main")
	if report := strings.TrimSpace(bashScript(t, unpublishedScript, work, "task-1")); report != "" {
		t.Fatalf("a detached HEAD on a commit origin already has was reported as %q", report)
	}
	gitIn(t, gitBin, work, "switch", "--quiet", "agent/task-1")

	if pending := bashScript(t, pendingScript, work, "task-1"); strings.TrimSpace(pending) != "1" {
		t.Fatalf("pending count after merging fix = %q, want 1", pending)
	}
	publishViaBundle(t, gitBin, work, "task-1", origin)
	if pushed := strings.TrimSpace(gitIn(t, gitBin, origin, "rev-parse", "refs/heads/agent/task-1")); pushed != strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "HEAD")) {
		t.Fatalf("the merged commit did not reach origin: origin has %s, the clone has %s", pushed, gitIn(t, gitBin, work, "rev-parse", "HEAD"))
	}

	// An orphan branch holds no commits, so nothing on it would be dropped either.
	gitIn(t, gitBin, work, "switch", "--quiet", "--orphan", "empty")
	if report := bashScript(t, unpublishedScript, work, "task-1"); strings.TrimSpace(report) != "" {
		t.Fatalf("an orphan branch with no commits was reported as unpublished: %q", report)
	}
}

// TestGuestScriptsHandleAMissingTaskBranch covers the two ways refs/heads/agent/<task>
// is absent: a clone of an empty repository, whose branch is unborn, and a clone where
// the agent deleted the branch it was given and committed somewhere else. Both are
// ordinary states of a clone the agent owns, and neither may turn the publish step into
// git's exit status 128 instead of an answer about what the branch would carry.
func TestGuestScriptsHandleAMissingTaskBranch(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the guest scripts have nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	work := filepath.Join(home, "work", "task-1")
	gitIn(t, gitBin, "", "clone", "--quiet", origin, work)
	gitIn(t, gitBin, work, "switch", "--quiet", "--create", "agent/task-1")

	// Nothing committed on an unborn task branch: nothing to name and nothing to push.
	if report := strings.TrimSpace(bashScript(t, unpublishedScript, work, "task-1")); report != "" {
		t.Fatalf("an unborn task branch with nothing committed was reported as %q", report)
	}
	if pending := strings.TrimSpace(bashScript(t, pendingScript, work, "task-1")); pending != "0" {
		t.Fatalf("pending count on an unborn task branch = %q, want 0", pending)
	}

	// The agent commits on another branch, which leaves the task branch absent: the work
	// has to be named and the push has to be skipped, not failed.
	gitIn(t, gitBin, work, "switch", "--quiet", "--create", "fix")
	if err := os.WriteFile(filepath.Join(work, "fix.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "fix.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "fix")
	if report := strings.TrimSpace(bashScript(t, unpublishedScript, work, "task-1")); !strings.Contains(report, "fix holds 1 commit") {
		t.Fatalf("work the task branch does not have was reported as %q", report)
	}
	if pending := strings.TrimSpace(bashScript(t, pendingScript, work, "task-1")); pending != "0" {
		t.Fatalf("pending count with the task branch absent = %q, want 0", pending)
	}
}

// TestPublishingNeverDiscardsCommitsOnTheTaskBranch covers a branch that moved on origin
// after the guest last pushed it. A clone that is only behind takes the new tip and
// publishes on top of it; a clone that also holds a commit of its own is refused, and the
// push itself refuses too, because replacing the branch would drop what someone else
// published.
func TestPublishingNeverDiscardsCommitsOnTheTaskBranch(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the guest scripts have nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	// The script clones https://github.com/OWNER/NAME, so insteadOf points that at the
	// local repository and the shipped script runs unmodified.
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")

	commit := func(dir, name string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, gitBin, dir, "add", name)
		gitIn(t, gitBin, dir, "-c", "user.name=writer", "-c", "user.email=writer@example.com", "commit", "--quiet", "-m", name)
		return strings.TrimSpace(gitIn(t, gitBin, dir, "rev-parse", "HEAD"))
	}

	guestBundle(t, gitBin, origin, "task-1")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript failed: %v\n%s", err, out)
	}
	work := filepath.Join(home, "work", "task-1")
	commit(work, "a.txt")
	publishViaBundle(t, gitBin, work, "task-1", origin)

	// Somebody else pushes a fixup on top of what the guest published.
	reviewer := filepath.Join(t.TempDir(), "reviewer")
	gitIn(t, gitBin, "", "clone", "--quiet", origin, reviewer)
	gitIn(t, gitBin, reviewer, "switch", "--quiet", "agent/task-1")
	fixup := commit(reviewer, "b.txt")
	gitIn(t, gitBin, reviewer, "push", "--quiet", "origin", "agent/task-1")

	// A clone that is only behind starts from the new tip and publishes on top of it.
	guestBundle(t, gitBin, origin, "task-1")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript refused a clone that was only behind: %v\n%s", err, out)
	}
	if head := strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "HEAD")); head != fixup {
		t.Fatalf("the reused clone is at %s, want origin's tip %s", head, fixup)
	}
	pushed := commit(work, "c.txt")
	publishViaBundle(t, gitBin, work, "task-1", origin)
	if tip := strings.TrimSpace(gitIn(t, gitBin, origin, "rev-parse", "refs/heads/agent/task-1")); tip != pushed {
		t.Fatalf("origin's agent/task-1 is %s, want the pushed commit %s", tip, pushed)
	}

	// The reviewer pushes again while the guest holds a commit of its own on the old tip:
	// neither side contains the other, so publishing has to stop rather than replace.
	gitIn(t, gitBin, reviewer, "fetch", "--quiet", "origin")
	gitIn(t, gitBin, reviewer, "merge", "--ff-only", "--quiet", "origin/agent/task-1")
	later := commit(reviewer, "d.txt")
	gitIn(t, gitBin, reviewer, "push", "--quiet", "origin", "agent/task-1")
	commit(work, "e.txt")
	guestBundle(t, gitBin, origin, "task-1")

	out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1")
	if err == nil {
		t.Fatalf("prepareScript replaced a branch that origin moved: %s", out)
	}
	if !strings.Contains(out, "agent/task-1") || !strings.Contains(out, "discard") {
		t.Fatalf("the refusal does not name the branch and what it would lose: %s", out)
	}
	// The host-side half refuses too: staging the guest's bundle into the bare
	// repository fails because the bundle's branch does not contain the tip
	// origin moved to, and origin is untouched.
	bundle := bashScriptBytes(t, bundleOutScript, work, "task-1")
	if _, stageErr := stageBundle(origin, "task-1", bundle); stageErr == nil {
		t.Fatal("staging replaced a branch that origin moved")
	} else if !strings.Contains(stageErr.Error(), "discard") {
		t.Fatalf("the staging refusal does not name what publishing would lose: %v", stageErr)
	}
	if tip := strings.TrimSpace(gitIn(t, gitBin, origin, "rev-parse", "refs/heads/agent/task-1")); tip != later {
		t.Fatalf("origin's agent/task-1 moved from %s to %s", later, tip)
	}
}

// TestPrepareScriptRefusesADetachedHeadWithUnpublishedCommits covers a clone left on a
// detached HEAD holding a commit that no branch and no ref on origin carries: switching
// back to the task branch would leave it reachable only from the reflog, and the guest
// takes that with it on destroy. A detached HEAD at the tip loses nothing and is reused,
// and a worktree the guest cannot read is a refusal rather than a clean one.
func TestPrepareScriptRefusesADetachedHeadWithUnpublishedCommits(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the clone script has nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")

	guestBundle(t, gitBin, origin, "task-1")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript failed: %v\n%s", err, out)
	}
	work := filepath.Join(home, "work", "task-1")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "a.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "a")
	publishViaBundle(t, gitBin, work, "task-1", origin)

	// A detached HEAD at the tip carries nothing the branch does not, so reuse is safe.
	// The bundle is refreshed first: as on a real run, the host fetches again, so
	// the bundle now contains the branch the publish put on origin.
	guestBundle(t, gitBin, origin, "task-1")
	gitIn(t, gitBin, work, "switch", "--quiet", "--detach")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript refused a detached HEAD at the task tip: %v\n%s", err, out)
	}

	// A worktree the guest cannot read is not a clean one: a failing git status has to
	// stop the run, not read as "nothing to overwrite".
	gitIn(t, gitBin, work, "switch", "--quiet", "--detach")
	broken := t.TempDir()
	wrapper := fmt.Sprintf("#!/bin/sh\nif [ \"$3\" = status ]; then\n  echo 'fatal: worktree unreadable' >&2\n  exit 128\nfi\nexec %s \"$@\"\n", gitBin)
	if err := os.WriteFile(filepath.Join(broken, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", broken+string(os.PathListSeparator)+path)
	out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1")
	if err == nil {
		t.Fatalf("prepareScript treated an unreadable worktree as clean: %s", out)
	}
	if !strings.Contains(out, "could not read the state") {
		t.Fatalf("the refusal does not name the unreadable worktree: %s", out)
	}
	t.Setenv("PATH", path)

	// A commit made on the detached HEAD reaches no ref once the switch moves HEAD.
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "b.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "b")
	detached := strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "HEAD"))

	out, err = bashScriptErr(t, prepareScript, "acme/widget", "task-1")
	if err == nil {
		t.Fatalf("prepareScript switched over a detached commit: %s", out)
	}
	for _, want := range []string{"detached HEAD", detached[:7], "would leave them behind", "commit them on agent/task-1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the refusal does not say %q: %s", want, out)
		}
	}
	if head := strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "HEAD")); head != detached {
		t.Fatalf("prepareScript moved HEAD from %s to %s", detached, head)
	}
}

// TestUnpublishedRefusalNamesAStash runs the report script against a real clone holding a
// stash and then reads it the way publishBranch does. A stash is neither HEAD nor a local
// branch, so it is the one representation the branch checks cannot see, and the guest
// takes it with it on destroy: a run that published over it would lose the work without a
// word.
func TestUnpublishedRefusalNamesAStash(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the guest scripts have nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")

	guestBundle(t, gitBin, origin, "task-1")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript failed: %v\n%s", err, out)
	}
	work := filepath.Join(home, "work", "task-1")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "a.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "a")
	publishViaBundle(t, gitBin, work, "task-1", origin)

	// A stash of an agent's own change, with a clean worktree and nothing unpublished.
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("stashed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "stash", "push", "--quiet", "-m", "wip")

	report := bashScript(t, unpublishedScript, work, "task-1")
	if !strings.Contains(report, stashMarker) {
		t.Fatalf("the report does not name the stash: %q", report)
	}
	refusal := unpublishedRefusal("agent/task-1", work, report)
	if refusal == nil {
		t.Fatal("a clone holding a stash published anyway")
	}
	for _, want := range []string{"stash", "agent/task-1", work, "pop it in the guest"} {
		if !strings.Contains(refusal.Error(), want) {
			t.Fatalf("the refusal does not say %q: %v", want, refusal)
		}
	}
	// The stash is still there: nothing in the tool may drop or pop it.
	if report := bashScript(t, unpublishedScript, work, "task-1"); !strings.Contains(report, stashMarker) {
		t.Fatalf("the stash was dropped: %q", report)
	}
}

// TestUnpublishedRefusalCoversEachKindOfWork covers the three reports the script can
// produce: commits the task branch could take with a commit, a stash, and both.
func TestUnpublishedRefusalCoversEachKindOfWork(t *testing.T) {
	const work = "/home/agent/work/task-1"
	cases := []struct {
		name   string
		report string
		want   []string
	}{
		{
			name:   "nothing to name",
			report: "",
		},
		{
			name:   "a branch the task branch does not have",
			report: unpublishedMarker + "fix holds 1 commit(s) agent/task-1 does not have\n",
			want:   []string{"fix holds 1 commit(s)", "commit the work on agent/task-1"},
		},
		{
			name:   "a stash",
			report: stashMarker + "\n",
			want:   []string{"cannot carry the stash", work, "pop it in the guest", "export it as a patch"},
		},
		{
			name:   "a branch and a stash",
			report: unpublishedMarker + "fix holds 1 commit(s) agent/task-1 does not have\n" + stashMarker + "\n",
			want:   []string{"fix holds 1 commit(s)", "and a stash", "pop the stash"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			refusal := unpublishedRefusal("agent/task-1", work, c.report)
			if c.want == nil {
				if refusal != nil {
					t.Fatalf("a clone holding nothing the branch would drop was refused: %v", refusal)
				}
				return
			}
			if refusal == nil {
				t.Fatal("the report produced no refusal")
			}
			for _, want := range c.want {
				if !strings.Contains(refusal.Error(), want) {
					t.Fatalf("the refusal does not say %q: %v", want, refusal)
				}
			}
		})
	}
	if got := unpublishedRefusal("agent/task-1", work, unpublishedMarker+"a holds 1 commit(s) agent/task-1 does not have\n"); strings.Contains(got.Error(), "stash") {
		t.Fatalf("a report without a stash mentions one: %v", got)
	}
}

// TestPrepareScriptRefusesADirtyCloneRatherThanOverwritingIt covers the two ways the
// kept clone has to move underneath uncommitted work: switching back to the task branch,
// and fast-forwarding to what origin pushed. Neither may go ahead, and neither may reach
// git's own checkout or merge error: the run names the task and the files, and the work
// is still there afterwards.
func TestPrepareScriptRefusesADirtyCloneRatherThanOverwritingIt(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the guest scripts have nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")

	guestBundle(t, gitBin, origin, "task-1")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript failed: %v\n%s", err, out)
	}
	work := filepath.Join(home, "work", "task-1")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "a.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "a")
	tip := strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "HEAD"))
	publishViaBundle(t, gitBin, work, "task-1", origin)
	// Refreshed as a real next run would fetch it: the published branch is on
	// origin now, so the bundle carries it.
	guestBundle(t, gitBin, origin, "task-1")

	// The clone sits on another branch that holds a different copy of a.txt, so returning
	// to agent/task-1 is a checkout git would refuse over the uncommitted change.
	gitIn(t, gitBin, work, "switch", "--quiet", "--create", "side")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "a.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "side")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1")
	if err == nil {
		t.Fatalf("prepareScript switched over uncommitted changes: %s", out)
	}
	if !strings.Contains(out, "crew-refusal=") {
		t.Fatalf("the refusal is not reported as one: %s", out)
	}
	if !strings.Contains(out, "uncommitted changes") || !strings.Contains(out, "a.txt") || !strings.Contains(out, "agent/task-1") {
		t.Fatalf("the refusal does not name the task and the dirty file: %s", out)
	}
	if got, err := os.ReadFile(filepath.Join(work, "a.txt")); err != nil || string(got) != "agent edit\n" {
		t.Fatalf("the refusal discarded the uncommitted change: %q, %v", got, err)
	}
	if branch := strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "--abbrev-ref", "HEAD")); branch != "side" {
		t.Fatalf("prepareScript left the clone on %q, want side", branch)
	}

	// Origin moved ahead, so prepare would fast-forward, and the worktree is dirty again.
	gitIn(t, gitBin, work, "checkout", "--quiet", "--", "a.txt")
	gitIn(t, gitBin, work, "switch", "--quiet", "agent/task-1")
	reviewer := filepath.Join(t.TempDir(), "reviewer")
	gitIn(t, gitBin, "", "clone", "--quiet", origin, reviewer)
	gitIn(t, gitBin, reviewer, "switch", "--quiet", "agent/task-1")
	if err := os.WriteFile(filepath.Join(reviewer, "a.txt"), []byte("fixup\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, reviewer, "add", "a.txt")
	gitIn(t, gitBin, reviewer, "-c", "user.name=reviewer", "-c", "user.email=reviewer@example.com", "commit", "--quiet", "-m", "fixup")
	gitIn(t, gitBin, reviewer, "push", "--quiet", "origin", "agent/task-1")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	guestBundle(t, gitBin, origin, "task-1")
	out, err = bashScriptErr(t, prepareScript, "acme/widget", "task-1")
	if err == nil {
		t.Fatalf("prepareScript fast-forwarded over uncommitted changes: %s", out)
	}
	if !strings.Contains(out, "uncommitted changes") || !strings.Contains(out, "a.txt") || !strings.Contains(out, "agent/task-1") {
		t.Fatalf("the refusal does not name the task and the dirty file: %s", out)
	}
	if got, err := os.ReadFile(filepath.Join(work, "a.txt")); err != nil || string(got) != "agent edit\n" {
		t.Fatalf("the refusal discarded the uncommitted change: %q, %v", got, err)
	}
	if head := strings.TrimSpace(gitIn(t, gitBin, work, "rev-parse", "HEAD")); head != tip {
		t.Fatalf("prepareScript moved the clone to %s, want the old tip %s", head, tip)
	}
}

// TestPrepareCloneReportsARefusalAsTheRunsOwnDecision covers the wrapper: a refusal
// prepareScript makes on purpose has to reach the operator as `run: <refusal>`, not as a
// clone failure with limactl's error around it.
func TestPrepareCloneReportsARefusalAsTheRunsOwnDecision(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the clone script has nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	// prepareClone reaches the guest through a login shell, which rebuilds PATH, so the
	// profile this HOME owns has to keep the real git reachable.
	profile := "export PATH='" + filepath.Dir(gitBin) + "':\"$PATH\"\n"
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeLimactl(t, "")

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")

	guestBundle(t, gitBin, origin, "task-1")
	if _, err := prepareClone(lima.Guest{}, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareClone failed: %v", err)
	}
	// The same task id against another repository is a refusal the script decides on.
	_, err = prepareClone(lima.Guest{}, "acme/other", "task-1")
	if err == nil {
		t.Fatal("prepareClone worked in another repository's clone")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "run: the clone in ") || !strings.Contains(msg, "acme/other") {
		t.Fatalf("the refusal did not reach the operator as itself: %q", msg)
	}
	for _, unwanted := range []string{"could not clone", "limactl", "exit status"} {
		if strings.Contains(msg, unwanted) {
			t.Fatalf("the refusal reads as a clone failure (%q in %q)", unwanted, msg)
		}
	}
}

// TestPrepareCloneKeepsTheBranchOnOrigin covers the two ways a reused --task can meet
// a branch that is already on origin: reuse the clone that holds it, and refuse when
// the clone does not, rather than creating the branch from the default branch and
// replacing what was pushed.
func TestPrepareCloneKeepsTheBranchOnOrigin(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the clone script has nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	mainSha := strings.TrimSpace(gitIn(t, gitBin, origin, "rev-parse", "refs/heads/main"))
	gitIn(t, gitBin, seed, "switch", "--quiet", "--create", "agent/task-1")
	if err := os.WriteFile(filepath.Join(seed, "pushed.txt"), []byte("pushed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "pushed.txt")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "pushed")
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "agent/task-1")
	pushed := strings.TrimSpace(gitIn(t, gitBin, origin, "rev-parse", "refs/heads/agent/task-1"))

	// The script clones https://github.com/OWNER/NAME, so git's url.<base>.insteadOf
	// points that at the local repository and the script runs unmodified.
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")

	// agent/task-1 is on origin and this clone does not have it. Creating the branch
	// here would start it at main, and the push would then replace the pushed commit.
	guestBundle(t, gitBin, origin, "task-1")
	out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1")
	if err == nil {
		t.Fatalf("prepareScript made agent/task-1 while origin already had it: %s", out)
	}
	if !strings.Contains(out, "agent/task-1") || !strings.Contains(out, "origin already has") {
		t.Fatalf("the refusal does not name the branch on origin: %s", out)
	}
	work := filepath.Join(home, "work", "task-1")
	if local, err := exec.Command(gitBin, "-C", work, "rev-parse", "--verify", "--quiet", "refs/heads/agent/task-1").CombinedOutput(); err == nil {
		t.Fatalf("the refused clone has its own agent/task-1 at %s", local)
	}

	// A task origin does not have yet clones and creates its branch at origin's tip.
	guestBundle(t, gitBin, origin, "task-2")
	out, err = bashScriptErr(t, prepareScript, "acme/widget", "task-2")
	if err != nil {
		t.Fatalf("prepareScript refused a task origin does not have: %v\n%s", err, out)
	}
	work2 := filepath.Join(home, "work", "task-2")
	if !strings.Contains(out, "crew-work-path="+work2) {
		t.Fatalf("prepareScript reported %q, want the work path %s", out, work2)
	}
	if branch := strings.TrimSpace(gitIn(t, gitBin, work2, "rev-parse", "--abbrev-ref", "HEAD")); branch != "agent/task-2" {
		t.Fatalf("a new task cloned onto %s, want agent/task-2", branch)
	}
	if head := strings.TrimSpace(gitIn(t, gitBin, work2, "rev-parse", "HEAD")); head != mainSha {
		t.Fatalf("agent/task-2 started at %s, want origin's main %s", head, mainSha)
	}

	// Reusing the task picks its clone up again instead of starting over.
	if err := os.WriteFile(filepath.Join(work2, "kept.txt"), []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-2"); err != nil {
		t.Fatalf("prepareScript refused a task whose clone it already made: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(work2, "kept.txt")); err != nil {
		t.Fatalf("reusing the task dropped the clone's work: %v", err)
	}
	if got := strings.TrimSpace(gitIn(t, gitBin, origin, "rev-parse", "refs/heads/agent/task-1")); got != pushed {
		t.Fatalf("origin's agent/task-1 moved from %s to %s", pushed, got)
	}

	// A task id names one work area as well as one branch: reusing it for another
	// repository must refuse before the command runs, not work in the wrong clone under
	// a token minted for a different repository. The insteadOf makes the wrong clone
	// reachable, so a prepare step that skips the check would succeed here.
	gitIn(t, gitBin, "", "config", "--global", "--add", "url."+origin+".insteadOf", "https://github.com/acme/other.git")
	out, err = bashScriptErr(t, prepareScript, "acme/other", "task-2")
	if err == nil {
		t.Fatalf("prepareScript reused a clone of acme/widget for acme/other: %s", out)
	}
	if !strings.Contains(out, "acme/widget") || !strings.Contains(out, "acme/other") {
		t.Fatalf("the refusal does not name the clone's repository and the requested one: %s", out)
	}
}

// gitIn runs git in dir and returns its output, failing the test on a non-zero exit.
func gitIn(t *testing.T, gitBin, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// bashScript runs one of the guest scripts with its arguments, as the guest would.
func bashScript(t *testing.T, script string, args ...string) string {
	t.Helper()
	out, err := bashScriptErr(t, script, args...)
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	return out
}

// bashScriptErr is bashScript for the scripts that must refuse: it returns the
// output and the failure instead of ending the test.
func bashScriptErr(t *testing.T, script string, args ...string) (string, error) {
	t.Helper()
	argv := append([]string{"-c", script, "crew-sandbox"}, args...)
	cmd := exec.Command("bash", argv...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// bashScriptBytes is bashScript for a script whose stdout is data rather than
// text: bundleOutScript writes a bundle there, so stderr stays separate and the
// bytes come back exactly as git wrote them.
func bashScriptBytes(t *testing.T, script string, args ...string) []byte {
	t.Helper()
	argv := append([]string{"-c", script, "crew-sandbox"}, args...)
	cmd := exec.Command("bash", argv...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("script failed: %v", err)
	}
	return out
}

// guestBundle makes a bundle of origin's refs and installs it at
// $HOME/.crew/<task>/incoming.bundle through the shipped installScript, exactly
// as installBundle does through the guest. Call it again after origin moves: a
// reused clone reads origin only from the bundle in front of it.
func guestBundle(t *testing.T, gitBin, origin, task string) {
	t.Helper()
	bundlePath := filepath.Join(t.TempDir(), "incoming.bundle")
	gitIn(t, gitBin, origin, "bundle", "create", bundlePath, "--all")
	bundle, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{"-c", installScript, "crew-sandbox", task, "incoming.bundle", "0600"}
	cmd := exec.Command("bash", argv...)
	cmd.Stdin = strings.NewReader(string(bundle))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("installing the guest bundle: %v\n%s", err, out)
	}
}

// publishViaBundle is the host's publish step, at test scale: bundle the task
// branch out of the guest clone, stage it into the bare origin through
// stageBundle - the ref check and the discard refusal included - push the
// staging ref to the task branch, and record the push in the clone the way
// publishBranch does after a real push.
func publishViaBundle(t *testing.T, gitBin, work, task, origin string) {
	t.Helper()
	bundle := bashScriptBytes(t, bundleOutScript, work, task)
	sha, err := stageBundle(origin, task, bundle)
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, origin, "push", "--quiet", origin, "refs/crew/incoming/"+task+":refs/heads/agent/"+task)
	gitIn(t, gitBin, work, "config", "--local", "crew.pushed", "agent/"+task)
	gitIn(t, gitBin, work, "update-ref", "refs/remotes/origin/agent/"+task, sha)
}

// TestStageBundleRefusesRefsOutsideTheTaskBranch is the host's half of the
// boundary: whatever bundle the guest returns, the host pushes only
// refs/heads/agent/<task> from it. A bundle naming another ref, or the task
// branch beside another, is refused whole - and nothing is staged - because
// filtering a bundle down to the one ref would let a guest decide what else
// travelled with it.
func TestStageBundleRefusesRefsOutsideTheTaskBranch(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so staging has nothing to run against")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	gitIn(t, gitBin, "", "config", "--global", "user.name", "tester")
	gitIn(t, gitBin, "", "config", "--global", "user.email", "tester@example.com")
	gitIn(t, gitBin, "", "config", "--global", "init.defaultBranch", "main")

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, seed, "switch", "--quiet", "--create", "agent/task-1")
	if err := os.WriteFile(filepath.Join(seed, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "work.txt")
	gitIn(t, gitBin, seed, "commit", "--quiet", "-m", "work")

	bundleOf := func(refs ...string) []byte {
		t.Helper()
		path := filepath.Join(t.TempDir(), "out.bundle")
		args := append([]string{"bundle", "create", path}, refs...)
		gitIn(t, gitBin, seed, args...)
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	bare := filepath.Join(t.TempDir(), "scratch.git")
	gitIn(t, gitBin, "", "clone", "--quiet", "--bare", origin, bare)

	for _, tc := range []struct {
		name  string
		refs  []string
		check string
	}{
		{"the default branch alone", []string{"refs/heads/main"}, "refs/heads/main"},
		{"the task branch beside the default branch", []string{"refs/heads/agent/task-1", "refs/heads/main"}, "refs/heads/main"},
		{"another task's branch", []string{"refs/heads/agent/task-1"}, ""},
	} {
		bundle := bundleOf(tc.refs...)
		if tc.name == "another task's branch" {
			// The one ref is a task branch, but not this task's: staging for
			// task-1 must refuse a bundle naming only agent/task-2.
			gitIn(t, gitBin, seed, "switch", "--quiet", "--create", "agent/task-2")
			bundle = bundleOf("refs/heads/agent/task-2")
			gitIn(t, gitBin, seed, "switch", "--quiet", "agent/task-1")
		}
		_, err := stageBundle(bare, "task-1", bundle)
		if err == nil {
			t.Fatalf("%s: a bundle naming %v was staged for agent/task-1", tc.name, tc.refs)
		}
		if !strings.Contains(err.Error(), "pushes only refs/heads/agent/task-1") {
			t.Fatalf("%s: the refusal does not name the one branch that may leave: %v", tc.name, err)
		}
		if tc.check != "" && !strings.Contains(err.Error(), tc.check) {
			t.Fatalf("%s: the refusal does not name the offending ref %s: %v", tc.name, tc.check, err)
		}
		if _, err := exec.Command(gitBin, "-C", bare, "rev-parse", "--verify", "--quiet", "refs/heads/agent/task-1").CombinedOutput(); err == nil {
			t.Fatalf("%s: the refused bundle left agent/task-1 in the host's bare repository", tc.name)
		}
	}
	if _, err := stageBundle(bare, "task-1", nil); err == nil {
		t.Fatal("an empty bundle was staged")
	}

	// The bundle this tool asks the guest for stages cleanly, at the pushed sha.
	sha, err := stageBundle(bare, "task-1", bundleOf("refs/heads/agent/task-1"))
	if err != nil {
		t.Fatalf("the task bundle was refused: %v", err)
	}
	want := strings.TrimSpace(gitIn(t, gitBin, seed, "rev-parse", "refs/heads/agent/task-1"))
	if sha != want {
		t.Fatalf("staged sha = %s, want the task branch tip %s", sha, want)
	}
	staged := strings.TrimSpace(gitIn(t, gitBin, bare, "rev-parse", "refs/crew/incoming/task-1"))
	if staged != want {
		t.Fatalf("the staging ref is %s, want %s", staged, want)
	}
}

// TestPrepareScriptRefusesToRecreateABranchOriginDeleted covers a task whose branch was
// merged and had its head branch deleted upstream. Publishing it again would resurrect
// work origin already closed and offer a pull request that cannot open, so a branch this
// clone published and origin no longer has is refused. A branch that was never pushed
// stays reusable: that retry is why a task id exists.
func TestPrepareScriptRefusesToRecreateABranchOriginDeleted(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the clone script has nothing to talk to")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.com", "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")

	guestBundle(t, gitBin, origin, "task-1")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript failed: %v\n%s", err, out)
	}
	work := filepath.Join(home, "work", "task-1")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "a.txt")
	gitIn(t, gitBin, work, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "--quiet", "-m", "a")
	publishViaBundle(t, gitBin, work, "task-1", origin)

	// The operator merges the pull request, and GitHub deletes the head branch.
	gitIn(t, gitBin, origin, "update-ref", "-d", "refs/heads/agent/task-1")

	refusal := func() string {
		t.Helper()
		guestBundle(t, gitBin, origin, "task-1")
		out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1")
		if err == nil {
			t.Fatalf("prepareScript recreated a branch origin deleted: %s", out)
		}
		for _, want := range []string{
			"origin no longer has agent/task-1",
			"already merged",
			"new task id",
			"copies it out and commits it",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("the refusal does not say %q: %s", want, out)
			}
		}
		return out
	}
	refusal()
	if put, err := exec.Command(gitBin, "-C", origin, "rev-parse", "--verify", "--quiet", "refs/heads/agent/task-1").CombinedOutput(); err == nil {
		t.Fatalf("origin has agent/task-1 again at %s", put)
	}

	// The agent can rename or delete its own branch, which leaves no local ref for the
	// guard to hang on: the clone's record of the push is what answers it.
	gitIn(t, gitBin, work, "switch", "--quiet", "--detach")
	gitIn(t, gitBin, work, "branch", "--quiet", "--delete", "agent/task-1")
	refusal()

	// A clone whose branch was never published is still reusable.
	guestBundle(t, gitBin, origin, "task-2")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-2"); err != nil {
		t.Fatalf("prepareScript failed: %v\n%s", err, out)
	}
	work2 := filepath.Join(home, "work", "task-2")
	if err := os.WriteFile(filepath.Join(work2, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-2"); err != nil {
		t.Fatalf("prepareScript refused a clone that never published: %v\n%s", err, out)
	}
}

// TestHostCredentialAnswersGit covers the one credential helper this tool still
// ships: it lives in the host's scratch directory, beside the token it reads,
// and answers git's credential protocol with them. What it must never do is
// exist in the guest - TestRepositoryModeNeverHandsATokenToTheGuest asserts no
// copy is sent there.
func TestHostCredentialAnswersGit(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the credential helper has nothing to talk to")
	}
	scratch := &scratchRepo{dir: t.TempDir()}
	if err := writeHostCredential(scratch, testToken); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(gitBin, "-c", "credential.helper=", "-c", "credential.helper="+hostHelperPath(scratch), "credential", "fill")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	answer, err := cmd.Output()
	if err != nil {
		t.Fatalf("git credential fill failed: %v", err)
	}
	for _, want := range []string{"username=x-access-token", "password=" + testToken} {
		if !strings.Contains(string(answer), want) {
			t.Fatalf("the helper answered %q, which does not contain %q", answer, want)
		}
	}
}

// TestBundleDirectoryIsPerTask covers two runs sharing one guest: each task's
// bundle sits in its own directory, and forgetting one run's directory - the
// teardown every run performs - must not take the other's bundle away.
func TestBundleDirectoryIsPerTask(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	install := func(task, content string) {
		t.Helper()
		argv := []string{"-c", installScript, "crew-sandbox", task, "incoming.bundle", "0600"}
		cmd := exec.Command("bash", argv...)
		cmd.Stdin = strings.NewReader(content)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("installing %s's bundle: %v\n%s", task, err, out)
		}
	}
	install("task-a", "bundle-a")
	install("task-b", "bundle-b")

	if out, err := bashScriptErr(t, forgetScript, "task-a"); err != nil {
		t.Fatalf("forgetScript failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".crew", "task-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("task-a's bundle directory outlived its run: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(home, ".crew", "task-b", "incoming.bundle"))
	if err != nil || string(got) != "bundle-b" {
		t.Fatalf("forgetting task-a took task-b's bundle: %q, %v", got, err)
	}
}

// TestPrepareScriptInitializesAnEmptyRepository covers the bundle-less run: the
// host fetched an empty repository, so there was no bundle to make or send, and
// the work area starts as an initialised repository on the task branch instead
// of a clone. The first commit the agent makes is then the branch's first.
func TestPrepareScriptInitializesAnEmptyRepository(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the prepare script has nothing to run against")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	gitIn(t, gitBin, "", "config", "--global", "user.name", "tester")
	gitIn(t, gitBin, "", "config", "--global", "user.email", "tester@example.com")
	gitIn(t, gitBin, "", "config", "--global", "init.defaultBranch", "main")
	// No bundle at $HOME/.crew/task-1/incoming.bundle: that absence is the case.
	out, err := bashScriptErr(t, prepareScript, "acme/empty", "task-1")
	if err != nil {
		t.Fatalf("prepareScript refused an empty repository: %v\n%s", err, out)
	}
	work := filepath.Join(home, "work", "task-1")
	if !strings.Contains(out, "crew-work-path="+work) {
		t.Fatalf("prepareScript reported %q, want the work path %s", out, work)
	}
	// symbolic-ref, not rev-parse: the branch is unborn, so HEAD names no commit
	// yet, but the ref it points at is the assertion.
	if branch := strings.TrimSpace(gitIn(t, gitBin, work, "symbolic-ref", "--short", "HEAD")); branch != "agent/task-1" {
		t.Fatalf("an empty repository cloned onto %s, want agent/task-1", branch)
	}
	if err := os.WriteFile(filepath.Join(work, "first.txt"), []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, work, "add", "first.txt")
	gitIn(t, gitBin, work, "commit", "--quiet", "-m", "first")
	if pending := bashScript(t, pendingScript, work, "task-1"); strings.TrimSpace(pending) != "1" {
		t.Fatalf("pending count = %q, want the first commit waiting to leave", pending)
	}
	bundle := bashScriptBytes(t, bundleOutScript, work, "task-1")
	bare := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", bare)
	sha, err := stageBundle(bare, "task-1", bundle)
	if err != nil {
		t.Fatalf("the first commit's bundle was refused: %v", err)
	}
	gitIn(t, gitBin, bare, "push", "--quiet", bare, "refs/crew/incoming/task-1:refs/heads/agent/task-1")
	if got := strings.TrimSpace(gitIn(t, gitBin, bare, "rev-parse", "refs/heads/agent/task-1")); got != sha {
		t.Fatalf("origin has agent/task-1 at %s, want the staged %s", got, sha)
	}
}

// TestPrepareScriptAcceptsALegacyCloneFromTheTokenPath covers the upgrade of a
// guest a pre-bundle version left behind: its clone has no crew.repository
// config, only the https remote URL it cloned with a token in the guest. That
// exact URL for this repository is accepted as the clone's record and migrated
// by writing crew.repository, so a kept guest upgrades on its first bundle run
// instead of refusing its own clone as foreign. A legacy clone of another
// repository is still refused, naming the URL it carries.
func TestPrepareScriptAcceptsALegacyCloneFromTheTokenPath(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the prepare script has nothing to run against")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	gitIn(t, gitBin, "", "config", "--global", "user.name", "tester")
	gitIn(t, gitBin, "", "config", "--global", "user.email", "tester@example.com")
	gitIn(t, gitBin, "", "config", "--global", "init.defaultBranch", "main")

	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, gitBin, "", "init", "--quiet", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gitIn(t, gitBin, seed, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, gitBin, seed, "add", "README.md")
	gitIn(t, gitBin, seed, "commit", "--quiet", "-m", "seed")
	gitIn(t, gitBin, seed, "remote", "add", "origin", origin)
	gitIn(t, gitBin, seed, "push", "--quiet", "origin", "main")
	gitIn(t, gitBin, "", "config", "--global", "url."+origin+".insteadOf", "https://github.com/acme/widget.git")
	gitIn(t, gitBin, "", "config", "--global", "--add", "url."+origin+".insteadOf", "https://github.com/acme/other.git")

	// The legacy shapes: cloned over https (the stored URL is the https one,
	// insteadOf only rewrites the transport) and no crew.repository anywhere.
	work := filepath.Join(home, "work", "task-1")
	gitIn(t, gitBin, "", "clone", "--quiet", "https://github.com/acme/widget.git", work)
	if got := strings.TrimSpace(gitIn(t, gitBin, work, "config", "--get", "remote.origin.url")); got != "https://github.com/acme/widget.git" {
		t.Fatalf("the legacy clone's origin is %q, want the https URL the old tool cloned", got)
	}
	// git config exits 1 for a missing key, which gitIn would treat as a
	// failure, so this probe runs the command itself: a legacy clone answers
	// with failure and no value.
	probe := exec.Command(gitBin, "-C", work, "config", "--local", "--get", "crew.repository")
	if out, err := probe.CombinedOutput(); err == nil {
		t.Fatalf("the legacy clone already has crew.repository %q", strings.TrimSpace(string(out)))
	}

	guestBundle(t, gitBin, origin, "task-1")
	if out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-1"); err != nil {
		t.Fatalf("prepareScript refused a legacy clone of this repository: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(gitIn(t, gitBin, work, "config", "--local", "--get", "crew.repository")); got != "acme/widget" {
		t.Fatalf("the legacy clone was not migrated: crew.repository = %q, want acme/widget", got)
	}

	// A legacy clone of another repository under a different task id is refused
	// by its URL, the only record it carries.
	other := filepath.Join(home, "work", "task-2")
	gitIn(t, gitBin, "", "clone", "--quiet", "https://github.com/acme/other.git", other)
	guestBundle(t, gitBin, origin, "task-2")
	out, err := bashScriptErr(t, prepareScript, "acme/widget", "task-2")
	if err == nil {
		t.Fatalf("prepareScript reused a legacy clone of acme/other for acme/widget: %s", out)
	}
	if !strings.Contains(out, "https://github.com/acme/other.git") || !strings.Contains(out, "acme/widget") {
		t.Fatalf("the refusal does not name the legacy URL and the requested repository: %s", out)
	}
}

func TestCheckRefusesTwoModesAtOnce(t *testing.T) {
	// The guest phase asserts on one setup or the other. Being told both would let a
	// gate run that proves neither, so the refusal comes before any gate is staged.
	err := run([]string{"check", "guest", "--repository", "acme/widget", "--workspace", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "exclusive") {
		t.Fatalf("check accepted a repository and a workspace: %v", err)
	}
	if err := run([]string{"check", "guest", "--repository", "widget"}); err == nil {
		t.Fatal("check accepted a repository that is not OWNER/NAME")
	}
}
