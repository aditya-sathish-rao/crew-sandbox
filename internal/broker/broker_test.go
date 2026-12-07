package broker

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

	port := freePort(t)
	_, stderr := startBroker(t, port)

	// `GET // HTTP/1.1` is scheme-relative, so Node cannot resolve it against a base
	// and `new URL` throws before any route is matched.
	raw := "GET // HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n"
	if status := rawStatus(t, port, raw); status != http.StatusBadRequest {
		t.Fatalf("GET // = %d, want 400\n%s", status, stderr.String())
	}

	// %C0%AF is a well-formed escape sequence that decodes to an overlong UTF-8
	// encoding, which decodeURIComponent rejects. Go's URL parser accepts it, so the
	// request reaches the handler and throws there.
	request, err := http.NewRequest(http.MethodDelete, baseURL(port)+"/token/%C0%AF", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := testHTTPClient.Do(request)
	if err != nil {
		t.Fatalf("DELETE malformed revoke path: %v\n%s", err, stderr.String())
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed revoke path = %d, want 400\n%s", response.StatusCode, stderr.String())
	}

	// The process must still be serving: a dead broker refuses the connection.
	response, err = testHTTPClient.Get(baseURL(port) + "/health")
	if err != nil {
		t.Fatalf("the broker died on a bad request: %v\n%s", err, stderr.String())
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("health after a bad request = %d, want 200", response.StatusCode)
	}
}

// A fatal rejection must not take the tokens with it. They live only in the broker's
// memory, so a death that does not revoke leaves credentials nobody can invalidate.
func TestFatalErrorRevokesTokensBeforeExit(t *testing.T) {
	b := startFatalBroker(t, "")
	mint(t, b.port, "fatal-revoke")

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

// The cap is what stops a dying broker from living forever on a GitHub call that never
// answers. Without it this test never returns.
func TestFatalErrorExitsWhenTheRevokeHangs(t *testing.T) {
	b := startFatalBroker(t, "1")
	mint(t, b.port, "fatal-hang")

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

// fatalBroker is a running broker whose GitHub is testdata/fake-github.mjs: it answers
// the mint and the revoke, records every request in log, and delivers the unhandled
// rejection once a token is in the broker's map. That preload is the only way to watch
// what the broker does on the way out without real credentials.
type fatalBroker struct {
	process *Process
	stderr  *syncBuffer
	log     string
	port    int
}

// startFatalBroker launches the broker with the fake GitHub preloaded. hang == "1"
// makes the fake revoke never settle, so the test can prove the broker's own cap ends
// the process.
func startFatalBroker(t *testing.T, hang string) *fatalBroker {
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
	if hang != "" {
		t.Setenv("CREW_TEST_GITHUB_HANG", hang)
	}

	port := freePort(t)
	p, stderr := startBroker(t, port, "--import="+harness)
	return &fatalBroker{process: p, stderr: stderr, log: logPath, port: port}
}

// startBroker launches the real broker on port and waits for its health route. The
// nodeFlags are spliced in ahead of the script. It returns the process and its stderr.
func startBroker(t *testing.T, port int, nodeFlags ...string) (*Process, *syncBuffer) {
	t.Helper()
	p, err := Command(context.Background(), Config{
		AppID:          "12345",
		PrivateKey:     testPrivateKey(t),
		Repos:          []byte("aditya-sathish-rao/crew-sandbox\n"),
		Port:           port,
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
	waitForHealth(t, baseURL(port)+"/health", &stderr)
	return p, &stderr
}

// mint asks the broker for one token. A fatal-path test only needs the broker to be
// holding a token it must revoke on the way out.
func mint(t *testing.T, port int, task string) {
	t.Helper()
	body := strings.NewReader(
		fmt.Sprintf(`{"task":%q,"repo":"aditya-sathish-rao/crew-sandbox"}`, task),
	)
	response, err := testHTTPClient.Post(baseURL(port)+"/token", "application/json", body)
	if err != nil {
		t.Fatalf("mint %s: %v", task, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		t.Fatalf("mint %s = %d: %s", task, response.StatusCode, payload)
	}
}

// rawStatus writes bytes straight to a socket, so a request Go's client would refuse
// to build still reaches the server. It returns the status code.
func rawStatus(t *testing.T, port int, raw string) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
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

func baseURL(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d", port)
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

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func waitForHealth(t *testing.T, url string, stderr *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		response, err := testHTTPClient.Get(url)
		if err == nil {
			_ = response.Body.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not start listening\n%s", url, stderr)
}

var testHTTPClient = &http.Client{Timeout: 5 * time.Second}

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
