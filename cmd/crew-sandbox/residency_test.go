package main

// The residency lock and the guest it protects: one task at a time in the guest, and a
// guest that never holds one repository while a run sends it a bundle made for
// another.
//
// These tests run the lock in two real processes where it matters. flock(2) is
// per-process on some systems and per open file description on others, so a test that
// takes the lock twice in one process would be asking the wrong question; the answer the
// tool depends on is "two runs, two processes".

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
)

// lockTestHome moves HOME, and with it the per-user config directory the lock lives in,
// into the test. Without it every test in this file would take the operator's own lock.
func lockTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	return home
}

// TestResidencyLockHolder is the child half of the lock tests: it takes the guest's lock,
// says it has it, and then holds it until the parent kills it.
func TestResidencyLockHolder(t *testing.T) {
	if os.Getenv("FM_LOCK_HOLDER") != "1" {
		t.Skip("the lock tests run this in a child process")
	}
	lock, err := lockGuest("test", os.Getenv("FM_LOCK_GUEST"))
	if err != nil {
		t.Fatalf("the child did not take the lock: %v", err)
	}
	_ = lock
	if err := os.WriteFile(os.Getenv("FM_LOCK_READY"), []byte("held\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Hold it by not releasing it. The parent ends this process, which is the case the
	// lock has to survive: nothing in the child's exit path runs.
	time.Sleep(60 * time.Second)
}

// holdGuestLock starts the lock holder in a child process and waits until it holds the
// lock. The child is the tool's own binary because the lock lives in a real process's
// descriptor, and a goroutine sharing this one would not exercise that.
func holdGuestLock(t *testing.T, guest string) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	output := filepath.Join(dir, "child.log")
	logFile, err := os.Create(output)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })

	cmd := exec.Command(os.Args[0], "-test.run=^TestResidencyLockHolder$")
	cmd.Env = childEnv(t,
		"FM_LOCK_HOLDER=1",
		"FM_LOCK_GUEST="+guest,
		"FM_LOCK_READY="+ready,
	)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			return cmd
		}
		time.Sleep(10 * time.Millisecond)
	}
	body, _ := os.ReadFile(output)
	t.Fatalf("the child never took the lock:\n%s", body)
	return nil
}

// childEnv is this process's environment for a child of the tool: the fake limactl
// variables are dropped so the child is the tool and not another fake, and the test's own
// extras are added.
func childEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	env := make([]string, 0, len(os.Environ())+len(extra))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "FM_FAKE_") || name == "FM_LOCK_HOLDER" {
			continue
		}
		env = append(env, entry)
	}
	return append(env, extra...)
}

// endChild kills a lock holder and waits for the kernel to be finished with it, so the
// next assertion can see the lock released.
func endChild(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.ProcessState != nil {
		return
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("the lock holder did not take the signal: %v", err)
	}
	_, _ = cmd.Process.Wait()
}

// TestASecondRunIsRefusedWhileATaskIsResident is the lock itself: with another process
// holding the guest, a run is refused before it asks the broker for anything, and the
// message says who holds it and how the lock is recovered.
func TestASecondRunIsRefusedWhileATaskIsResident(t *testing.T) {
	home := lockTestHome(t)
	fakeLimactl(t, "")
	holder := holdGuestLock(t, "crew-sandbox")

	// A socket that no broker listens on: were the run to get as far as its preflight,
	// the refusal would name the broker instead of the lock, and this test would notice.
	socket := filepath.Join(home, "absent.sock")
	err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", socket, "--", "true"})
	if err == nil {
		t.Fatal("a second run was allowed to enter a guest another task is resident in")
	}
	if !strings.Contains(err.Error(), "resident in another task") {
		t.Fatalf("the refusal does not name the residency: %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("pid %d", holder.Process.Pid)) {
		t.Fatalf("the refusal does not name the process holding the lock: %v", err)
	}

	// The lock is the whole of the refusal: with the holder gone the same command gets as
	// far as the broker, which is where a run with no broker is supposed to stop.
	endChild(t, holder)
	err = run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", socket, "--", "true"})
	if err == nil || !strings.Contains(err.Error(), "not answering") {
		t.Fatalf("the run did not get past the lock once its holder was gone: %v", err)
	}
}

// TestTheResidencyLockIsReleasedWhenItsHolderDies is what recovers a stale lock: nothing.
// The lock is an flock on an open descriptor, so the kernel drops it when the process
// holding it dies, however it dies. The file stays on disk and gates nothing.
func TestTheResidencyLockIsReleasedWhenItsHolderDies(t *testing.T) {
	lockTestHome(t)
	holder := holdGuestLock(t, "crew-sandbox")

	if _, err := acquireResidency("crew-sandbox"); err == nil {
		t.Fatal("the lock was free while another process held it")
	} else if !strings.Contains(err.Error(), "resident in another task") {
		t.Fatalf("a held lock refused with the wrong message: %v", err)
	}

	// SIGKILL, so nothing in the holder's exit path runs: no deferred release, no
	// cleanup, no chance to remove the file. This is a crashed run.
	endChild(t, holder)

	lock, err := acquireResidencyUntil("crew-sandbox")
	if err != nil {
		t.Fatalf("a crashed holder left the guest locked: %v", err)
	}
	defer releaseGuest(lock)

	path, err := residencyPath("crew-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the lock file the crashed holder left is gone, so this proof is about a file that never existed: %v", err)
	}
}

// acquireResidencyUntil takes the lock, retrying while the kernel finishes tearing down a
// killed holder. The wait is the test's, not the tool's: the tool refuses at once.
func acquireResidencyUntil(guest string) (*residencyLock, error) {
	deadline := time.Now().Add(20 * time.Second)
	for {
		lock, err := acquireResidency(guest)
		if err == nil {
			return lock, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestEveryWayOutOfARunReleasesTheGuest covers the exits that do not go through the happy
// path: a command that fails, and a run refused before the guest is touched. A lock that
// survived either would be worse than no lock, because the next task could not run at all.
func TestEveryWayOutOfARunReleasesTheGuest(t *testing.T) {
	home := lockTestHome(t)
	fakeLimactl(t, "")

	// A command's own failure is the run's exit status, and the lock is already gone by
	// the time the caller sees it.
	err := run([]string{"run", "--", "sh", "-c", "exit 7"})
	var exit exitError
	if !errors.As(err, &exit) || exit.code != 7 {
		t.Fatalf("run did not return the command's exit status: %v", err)
	}
	free, err := acquireResidency("crew-sandbox")
	if err != nil {
		t.Fatalf("a failed command left the guest locked: %v", err)
	}
	releaseGuest(free)

	// A refusal before the guest is even started releases it too: the broker is the first
	// thing a repository-mode run needs, and it is missing here.
	if err := run([]string{"run", "--repository", "acme/widget", "--task", "task-1", "--broker-socket", filepath.Join(home, "absent.sock"), "--", "true"}); err == nil {
		t.Fatal("a run with no broker succeeded")
	}
	lock, err := acquireResidency("crew-sandbox")
	if err != nil {
		t.Fatalf("a refused run left the guest locked: %v", err)
	}
	releaseGuest(lock)
}

// TestTheGuestIsDestroyedWhenTheRepositoryChanges is the stopgap: the guest a run is
// about to send its bundle to holds the repository that run is for, and nothing
// else. A repeat run of the same repository keeps the guest, which is what makes it cheap.
func TestTheGuestIsDestroyedWhenTheRepositoryChanges(t *testing.T) {
	env := newGateEnv(t, "acme/widget", "acme/other")
	const guest = "delete --force crew-sandbox"

	// The first run creates the guest. There is nothing to destroy, and nothing on disk
	// to meet the bundle but the fresh image.
	if err := env.runTask(t, "acme/widget", "task-1", `printf widget >"$HOME/first-run"`); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	if destroys := env.vm.count(t, guest); destroys != 0 {
		t.Fatalf("the first run destroyed a guest that did not exist: %d destroys", destroys)
	}

	// The same repository again: the guest survives, with the first run's disk intact.
	if err := env.runTask(t, "acme/widget", "task-2", "true"); err != nil {
		t.Fatalf("the repeat run: %v", err)
	}
	if destroys := env.vm.count(t, guest); destroys != 0 {
		t.Fatalf("a repeat run of the same repository destroyed the guest: %d destroys", destroys)
	}
	if env.guestFile(t, "first-run") == "" {
		t.Fatal("the repeat run of the same repository lost the guest's disk")
	}

	// A different repository destroys the guest before the run's bundle is sent.
	if err := env.runTask(t, "acme/other", "task-3", "true"); err != nil {
		t.Fatalf("the run for another repository: %v", err)
	}
	if destroys := env.vm.count(t, guest); destroys != 1 {
		t.Fatalf("the run for another repository destroyed the guest %d times, want once:\n%s",
			destroys, env.vm.invocations(t))
	}
	if env.guestFile(t, "first-run") != "" {
		t.Fatal("state from the guest that held acme/widget survived into acme/other's run")
	}

	// And nothing else was destroyed: the repository is already the one the guest holds,
	// so a run of it does not pay for a create, a boot and a provision again.
	if err := env.runTask(t, "acme/other", "task-4", "true"); err != nil {
		t.Fatalf("the repeat run of acme/other: %v", err)
	}
	if destroys := env.vm.count(t, guest); destroys != 1 {
		t.Fatalf("a repeat run of the repository the guest holds destroyed it: %d destroys", destroys)
	}
}

// TestAnUnrecordedGuestIsDestroyed is the fail-closed half of the record: when the host
// cannot name the repository a guest holds - no record at all, or one that is not
// OWNER/NAME - the guest is unknown and is destroyed rather than trusted. `crew-sandbox
// up`, and every version of this tool before the record existed, leave guests like that.
func TestAnUnrecordedGuestIsDestroyed(t *testing.T) {
	for _, tc := range []struct{ name, record string }{
		{"no record at all", ""},
		{"a record that is not a repository name", "not a repository name\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newGateEnv(t, "acme/widget")

			// `up` creates the guest and records no repository: the disk exists, and this
			// version has no way to say whose it is.
			if err := run([]string{"up"}); err != nil {
				t.Fatalf("up: %v", err)
			}
			if err := os.WriteFile(filepath.Join(env.vm.Home(), "planted-before-run"), []byte("left on the old disk"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.record != "" {
				path, err := guestStatePath(env.vm.Name, ".repository")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.record), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if err := env.runTask(t, "acme/widget", "task-1", "true"); err != nil {
				t.Fatalf("the run over an unrecorded guest: %v", err)
			}
			if destroys := env.vm.count(t, "delete --force "+env.vm.Name); destroys != 1 {
				t.Fatalf("the unrecorded guest was destroyed %d times, want once:\n%s",
					destroys, env.vm.invocations(t))
			}
			if _, err := os.Stat(filepath.Join(env.vm.Home(), "planted-before-run")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the unrecorded guest's disk met the run's bundle: %v", err)
			}
		})
	}
}

// TestAMountedUnrecordedGuestIsDestroyedAndReplaced covers the guest `up --workspace
// ... --writable` leaves: it carries a host mount and no repository record, so a
// repository-mode run destroys it and creates a fresh unmounted guest in its place.
func TestAMountedUnrecordedGuestIsDestroyedAndReplaced(t *testing.T) {
	env := newGateEnv(t, "acme/widget")
	workspace := t.TempDir()
	allowWorkspace(t, workspace)

	if err := run([]string{"up", "--workspace", workspace, "--writable"}); err != nil {
		t.Fatalf("up with a workspace: %v", err)
	}
	unmounted := lima.Guest{Name: env.vm.Name}
	if err := unmounted.Start(); !errors.Is(err, lima.ErrMountsNotApplied) {
		t.Fatalf("the guest up created did not report its workspace mount: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.vm.Home(), "planted-before-run"), []byte("left on the old disk"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := env.runTask(t, "acme/widget", "task-1", "true"); err != nil {
		t.Fatalf("the run over the mounted guest: %v", err)
	}
	if destroys := env.vm.count(t, "delete --force "+env.vm.Name); destroys != 1 {
		t.Fatalf("the mounted guest was destroyed %d times, want once:\n%s",
			destroys, env.vm.invocations(t))
	}
	if _, err := os.Stat(filepath.Join(env.vm.Home(), "planted-before-run")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the mounted guest's disk met the run's bundle: %v", err)
	}
	if err := unmounted.Start(); err != nil {
		t.Fatalf("the guest that replaced the mounted one still carries its mount: %v", err)
	}
}

// TestADiscardedStoppedGuestIsNotBooted covers what the destroy step costs when the
// guest is stopped: the host knows which repository it holds, so it can be deleted
// without starting it, and `down` then a run for another repository pays one boot rather
// than two.
func TestADiscardedStoppedGuestIsNotBooted(t *testing.T) {
	env := newGateEnv(t, "acme/widget", "acme/other")
	const started = "start --tty=false crew-sandbox"

	if err := env.runTask(t, "acme/widget", "task-1", "true"); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	// The absent socket lives under /tmp directly, like the fake broker's: a
	// socket path longer than sun_path fails to dial at all, which would test
	// the path length rather than the missing broker.
	sockDir, err := os.MkdirTemp("/tmp", "crewb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	if err := run([]string{"down", "--broker-socket", filepath.Join(sockDir, "absent.sock")}); err != nil {
		t.Fatalf("down: %v", err)
	}
	before := env.vm.count(t, started)

	if err := env.runTask(t, "acme/other", "task-2", "true"); err != nil {
		t.Fatalf("the run for another repository: %v", err)
	}
	if boots := env.vm.count(t, started) - before; boots != 1 {
		t.Fatalf("a run for another repository against a stopped guest booted %d times, want once:\n%s",
			boots, env.vm.invocations(t))
	}
	if destroys := env.vm.count(t, "delete --force crew-sandbox"); destroys != 1 {
		t.Fatalf("the stopped guest that held another repository was destroyed %d times, want once:\n%s",
			destroys, env.vm.invocations(t))
	}
}

// TestDiscardingTheGuestRefusesWhileATaskIsResident covers the two commands that throw a
// resident task's disk away. They take the same lock a run does, so they refuse instead of
// destroying the work underneath a live task.
func TestDiscardingTheGuestRefusesWhileATaskIsResident(t *testing.T) {
	lockTestHome(t)
	logPath := fakeLimactl(t, "")
	holder := holdGuestLock(t, "crew-sandbox")
	defer endChild(t, holder)

	for _, command := range []string{"destroy", "down"} {
		err := run([]string{command})
		if err == nil {
			t.Fatalf("%s ran while a task was resident in the guest", command)
		}
		if !strings.Contains(err.Error(), "resident in another task") {
			t.Fatalf("%s refused with the wrong reason: %v", command, err)
		}
	}
	// A missing log is the strongest form of "limactl was never called": nothing was
	// recorded because nothing ran.
	logged, err := os.ReadFile(logPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"delete", "stop"} {
		if strings.Contains(string(logged), forbidden) {
			t.Fatalf("%s reached limactl while a task was resident:\n%s", forbidden, logged)
		}
	}
}
