package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/workspace"
)

// fakeLimactl puts a limactl on PATH that answers the two `list` forms the
// lifecycle uses, records every invocation, and runs the guest command locally so
// the CLI's contract is observable without a VM.
//
// It drops the `sudo -n -u agent` wrapper before executing, because the test host
// has no `agent` user. TestRunRunsAsTheAgentUser asserts on the recorded argv
// instead, which is where the wrapper actually is.
//
// create, start and delete are recorded and do nothing, because this fake has no disk
// to make, boot or discard: an instance it reports is the same instance before and
// after them. They still have to succeed, or a run that owns its guest - repository
// mode destroys a guest that holds another repository, and every run takes the
// residency lock - would fail here on a fake limitation rather than on its own
// behaviour. A test that needs the guest to persist, to hold processes, or to be gone
// after delete uses fakeVM instead.
func fakeLimactl(t *testing.T, mounts string) (logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "argv.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$FM_FAKE_LOG"
case "$1" in
  list)
    case "$2" in
      --format) printf '%s\n' '{"name":"crew-sandbox","status":"Running","cpus":4,"memory":6442450944,"disk":32212254720}' ;;
      *)
        case "$3" in
          --json) printf '%s\n' '{"config":{"mounts":[` + mounts + `]}}' ;;
          *) printf '%s\n' "Running" ;;
        esac
        ;;
    esac
    exit 0
    ;;
  shell)
    while [ "$#" -gt 0 ]; do case "$1" in --) shift; break ;; *) shift ;; esac; done
    if [ "$1" = "sudo" ]; then
      while [ "$#" -gt 0 ]; do case "$1" in --) shift; break ;; *) shift ;; esac; done
    fi
    exec "$@"
    ;;
  create|start|delete)
    exit 0
    ;;
  *)
    echo "fake limactl: unexpected subcommand $1" >&2
    exit 1
    ;;
esac
`
	path := filepath.Join(dir, "limactl")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FM_FAKE_LOG", logPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

// mountJSON renders a mount the way lima reports it, with the path resolved. The CLI
// mounts the resolved directory, so an unresolved temp path would never match.
func mountJSON(t *testing.T, dir string, writable bool) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return `{"location":"` + real + `","mountPoint":"` + real + `","writable":` + strconv.FormatBool(writable) + `}`
}

func TestRunForegroundAsksPolitelyBeforeKilling(t *testing.T) {
	// The broker and the proxy both release credentials when asked to stop - the
	// broker's tokens exist only in its memory - so a cancelled service has to get
	// SIGTERM and a grace period, not exec's default SIGKILL. The child here traps
	// TERM and exits 42: seeing 42 instead of a signal death is the proof.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c",
		`trap 'exit 42' TERM; while :; do sleep 0.02; done`)
	cmd.WaitDelay = 2 * time.Second

	done := make(chan error, 1)
	go func() { done <- runForeground(cmd) }()
	time.Sleep(300 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		var exit exitError
		if !errors.As(err, &exit) {
			t.Fatalf("runForeground returned %v, want an exit status", err)
		}
		if exit.code != 42 {
			t.Fatalf("exit code = %d, want 42: the SIGTERM handler did not run", exit.code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("runForeground did not return after the context was cancelled")
	}
}

// allowWorkspace sets the workspace allowlist for the duration of a test. A test
// that needs a workspace outside the host's default roots names its own here rather
// than depending on where the test machine keeps its code.
func allowWorkspace(t *testing.T, dirs ...string) {
	t.Helper()
	t.Setenv(workspace.RootsEnv, strings.Join(dirs, string(os.PathListSeparator)))
}

// unsetWorkspaceRoots removes the allowlist variable, so the test sees the defaults
// the way an operator who configured nothing does.
func unsetWorkspaceRoots(t *testing.T) {
	t.Helper()
	old, wasSet := os.LookupEnv(workspace.RootsEnv)
	if err := os.Unsetenv(workspace.RootsEnv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if wasSet {
			_ = os.Setenv(workspace.RootsEnv, old)
			return
		}
		_ = os.Unsetenv(workspace.RootsEnv)
	})
}

// realPath resolves a directory the way the workspace check does, so an assertion
// on a refusal message compares against the path the check actually reports.
func realPath(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}
