package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
)

func TestRunReturnsTheGuestExitStatus(t *testing.T) {
	// The CLI's stated contract is that `run` returns the command's exit status. It
	// only did that if the error stayed identifiable, which it did not while the
	// lima package formatted failures as strings: every failure exited 1.
	fakeLimactl(t, "")

	err := run([]string{"run", "--", "sh", "-c", "exit 7"})
	var exit exitError
	if !errors.As(err, &exit) {
		t.Fatalf("run did not return an exit status: %v", err)
	}
	if exit.code != 7 {
		t.Fatalf("exit code = %d, want 7", exit.code)
	}
}

func TestRunSucceedsWhenTheGuestCommandSucceeds(t *testing.T) {
	fakeLimactl(t, "")
	if err := run([]string{"run", "--", "true"}); err != nil {
		t.Fatalf("run: %v", err)
	}
}

func TestRunRunsAsTheAgentUser(t *testing.T) {
	// The Lima user is the administration account and keeps passwordless sudo.
	// Running the operator's command as that account puts untrusted work one `sudo`
	// away from the guest's root, which is the boundary this tool exists to hold.
	logPath := fakeLimactl(t, "")
	if err := run([]string{"run", "--", "true"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "sudo -n -u agent -H --") {
		t.Fatalf("guest command was not wrapped as the agent user:\n%s", logged)
	}
}

func TestRunRefusesAWritableMountItDidNotAskFor(t *testing.T) {
	// An instance created earlier with --writable keeps that mount for its whole
	// life. A later run that asks for no workspace must be refused rather than run
	// against a writable host mount the operator believes is not attached.
	dir := t.TempDir()
	fakeLimactl(t, mountJSON(t, dir, true))

	err := run([]string{"run", "--", "true"})
	if !errors.Is(err, lima.ErrMountsNotApplied) {
		t.Fatalf("run accepted an unexpected writable mount: %v", err)
	}
}

func TestRunRefusesToDowngradeAWritableMountToReadOnly(t *testing.T) {
	// A read-only request against an existing writable mount is not satisfied: the
	// guest would keep write access the operator asked it not to have.
	dir := t.TempDir()
	allowWorkspace(t, dir)
	fakeLimactl(t, mountJSON(t, dir, true))

	err := run([]string{"run", "--workspace", dir, "--", "true"})
	if !errors.Is(err, lima.ErrMountsNotApplied) {
		t.Fatalf("run accepted a writable mount for a read-only request: %v", err)
	}
}

func TestRunAcceptsTheMountItAlreadyHas(t *testing.T) {
	// The same workspace on the second and later runs must work, not fail: the
	// equality check is about what is attached, not about freshness.
	dir := t.TempDir()
	allowWorkspace(t, dir)
	fakeLimactl(t, mountJSON(t, dir, true))

	if err := run([]string{"run", "--workspace", dir, "--writable", "--", "true"}); err != nil {
		t.Fatalf("run rejected a mount the instance already has: %v", err)
	}
}

func TestWorkspaceMountUsesTheResolvedPath(t *testing.T) {
	// The mount has to be the directory that was checked, not a link that could be
	// repointed after the check. The fake reports the resolved path as the mount it
	// already has, so this only passes if the resolved path is what gets mounted.
	home := t.TempDir()
	t.Setenv("HOME", home)
	real := filepath.Join(home, "work")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	allowWorkspace(t, real)
	link := filepath.Join(home, "work-link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	fakeLimactl(t, mountJSON(t, real, false))

	if err := run([]string{"run", "--workspace", link, "--", "true"}); err != nil {
		t.Fatalf("run with a symlinked workspace: %v", err)
	}
}

func TestWorkspaceDefaultsAllowTheOperatorsProjectDirectory(t *testing.T) {
	// A default that refuses the operator's own project directory would be a
	// security fix nobody can use, so the default roots are exercised the way a real
	// run reaches them rather than assumed from the list.
	home := t.TempDir()
	t.Setenv("HOME", home)
	unsetWorkspaceRoots(t)
	project := filepath.Join(home, "projects", "crew-sandbox")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeLimactl(t, mountJSON(t, project, false))

	if err := run([]string{"run", "--workspace", project, "--", "true"}); err != nil {
		t.Fatalf("run refused the default project path: %v", err)
	}
}
