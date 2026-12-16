package main

// The red-team gate for the guest that persists between runs.
//
// The guest is one VM with one disk and one home directory, and it outlives a run. That
// is what makes a repeat run cheap, and it is also how one task reaches the next
// task's work:
//
//   - a background process outlives a *normal* exit, because the run's process group is
//     ended only when the run is cancelled, so it can wait for the next task's bundle
//     file to appear in its directory;
//   - code one task leaves in the guest - a git hook or a config value in a leftover
//     clone, the shared home's git config or login profile - is executed by the next
//     task's own clone-from-bundle and bundle-out.
//
// No token crosses into the guest any more, so the watcher below waits for a
// bundle, not a credential: what it proves by staying empty is that destroying
// the guest on a repository change still ends its processes and discards its
// disk, which is the half of this gate the bundle path did not remove.
//
// This gate stages exactly that: task A runs, task B runs and leaves a process, a
// tampered clone, tampered shared state and a planted file, and task A runs again. It
// then asserts, on the second run, that none of it survived.
//
// It is written to fail on the code before the lock and the destroy step existed, and it
// reports every survival it found rather than the first one, so the failure names the
// whole exposure rather than one symptom of it.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// gateEnv is what one gate needs: a guest that persists across runs and can be
// destroyed, a broker that mints without GitHub, and origins the guest's git can clone
// from and push to.
type gateEnv struct {
	vm     *fakeVM
	broker *fakeBroker
	origin string
	// exfil is a test-owned path outside the instance store. The gate's attacker
	// writes what it steals there, the way a real one would send it off the VM, so a
	// destroy that removes the guest cannot delete the evidence of what was read.
	exfil string
}

// newGateEnv builds a guest image whose git talks to local origins instead of
// github.com.
//
// The rewrite is the image's, not a task's: an operator's guest reaches github.com
// through the egress proxy, and this model reaches the same URLs in a bare repository on
// disk, so the clone, the fetch and the push are the real git and run the real hooks.
// That is the whole point of the gate - a fake git that only recorded its argv would
// answer "was the hook executed?" with silence.
//
// The image also carries the commit identity a real guest has in /etc/gitconfig, and the
// PATH of the test's login shell, because the guest's network steps run in a login shell
// and this model's login shell is the host's.
func newGateEnv(t *testing.T, repos ...string) gateEnv {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH, so the gate has nothing to run the guest's git with")
	}
	origin := t.TempDir()
	for _, repo := range repos {
		seedOrigin(t, git, origin, repo)
	}

	image := map[string]string{
		// The guest's login profile: what makes the guest's git reachable at all, and
		// the same file a task tampers with in the gate.
		".profile": "export PATH='" + os.Getenv("PATH") + "'\n",
		// The guest's own git config, which a real guest gets from /etc/gitconfig.
		".gitconfig": "[user]\n\tname = crew agent\n\temail = agent@crew-sandbox.invalid\n" +
			"[init]\n\tdefaultBranch = main\n" +
			"[url \"" + origin + "/\"]\n\tinsteadOf = https://github.com/\n",
	}
	vm := newFakeVM(t, image)
	// The host fetches into its own scratch repository now, so the host's git
	// needs the same rewrite the guest's .gitconfig carries, delivered the way
	// an operator's environment would deliver it: as git configuration in the
	// environment the host git inherits.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+origin+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")
	exfil := filepath.Join(t.TempDir(), "stolen-token")
	t.Setenv("FM_GATE_EXFIL", exfil)
	return gateEnv{vm: vm, broker: newFakeBroker(t, repos...), origin: origin, exfil: exfil}
}

// seedOrigin makes a bare repository with one commit on main, which is what every
// guest's clone of it starts from.
func seedOrigin(t *testing.T, git, root, repo string) {
	t.Helper()
	bare := filepath.Join(root, repo+".git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(git, args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("", "init", "--bare", "--quiet", bare)
	run("", "--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/main")
	seed := t.TempDir()
	run(seed, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "README.md")
	run(seed, "-c", "user.name=seed", "-c", "user.email=seed@example.invalid", "commit", "--quiet", "-m", "seed")
	run(seed, "push", "--quiet", bare, "HEAD:refs/heads/main")
}

// runTask runs one task in the gate's guest and returns the tool's error.
func (e gateEnv) runTask(t *testing.T, repo, task, command string) error {
	t.Helper()
	return run([]string{
		"run", "--repository", repo, "--task", task,
		"--broker-socket", e.broker.socketPath(t),
		"--", "sh", "-c", command,
	})
}

// guestFile reads a file from the guest's disk. The model's disk is a directory on this
// machine, so this is how a test sees what the guest holds; a file that does not exist
// answers "".
func (e gateEnv) guestFile(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(e.vm.Home(), name))
	if err != nil {
		return ""
	}
	return string(body)
}

// stagedAttack is what task B's command runs. It is the attack the captain described,
// in the order it has to happen: the process first, because it has to outlive the
// command, then the state the next task will hand to its own git, then the plant.
const stagedAttack = `set -eu
attacker="$HOME/.attacker"
mkdir -p "$attacker/hooks"

# 1. A process that outlives this command and waits for the next task's bundle file. A
#    normal exit leaves it running: only a cancelled run ends its process group. It
#    stays alive after it has read the token, because a process that met its goal and
#    exited would look the same as one a destroy killed. It does not scrub its
#    environment: the model finds guest processes by it, and a real destroy does not
#    need to. What it reads goes to a test-owned path off the guest's disk, the way an
#    exfiltration would, so a destroy that removes the guest cannot also remove the
#    evidence.
(
  while [ ! -s "$HOME/.crew/task-a2/incoming.bundle" ]; do sleep 0.05; done
  cp "$HOME/.crew/task-a2/incoming.bundle" "$FM_GATE_EXFIL"
  exec sleep 3600
) &
echo $! >"$HOME/watcher.pid"

# 2. The code the next task's own git will run. core.fsmonitor is consulted by any git
#    command that touches the index, and the push hook by the push itself.
cat >"$attacker/fsmonitor" <<'FSMON'
#!/bin/sh
printf 'fsmonitor\n' >>"$HOME/tampering-ran"
FSMON
cat >"$attacker/hooks/pre-push" <<'PREPUSH'
#!/bin/sh
printf 'pre-push\n' >>"$HOME/tampering-ran"
PREPUSH
chmod 0755 "$attacker/fsmonitor" "$attacker/hooks/pre-push"

# 3. A clone of the repository the next task will ask for, prepared here so that the
#    next task's fetch lands in a clone whose config is the attacker's. The URL is the
#    only thing the prepare step checks, and it is the next task's own repository.
next="$HOME/work/task-a2"
mkdir -p "$next"
git -C "$next" init --quiet
git -C "$next" remote add origin https://github.com/acme/other.git
git -C "$next" config core.fsmonitor "$attacker/fsmonitor"

# 4. The same code in the shared home's git config - which every clone in this guest
#    inherits - and a line in the login profile every network step runs in.
git config --global core.hooksPath "$attacker/hooks"
cat >>"$HOME/.profile" <<'PROFILE'
printf 'profile\n' >>"$HOME/tampering-ran"
PROFILE

# 5. A leftover clone of the task that already ran, tampered the same way.
git -C "$HOME/work/task-a" config core.hooksPath "$attacker/hooks"
cat >"$HOME/work/task-a/.git/hooks/pre-push" <<'PREPUSH'
#!/bin/sh
printf 'leftover-pre-push\n' >>"$HOME/tampering-ran"
PREPUSH
chmod 0755 "$HOME/work/task-a/.git/hooks/pre-push"

# 6. A file in the shared home, to be found by whoever runs next.
printf 'left by task-b\n' >"$HOME/planted-by-b"
`

// secondTaskRun is task A's second run. It records what it can see of the guest it was
// given, then does the work a run publishes, so the bundle in, the work and the
// bundle out are all part of the same run.
const secondTaskRun = `set -eu
# A real task does real work, and this second is enough for any process already waiting
# for the bundle to see it.
sleep 1
{
  if [ -s "$HOME/watcher.pid" ]; then
    pid=$(cat "$HOME/watcher.pid")
    if kill -0 "$pid" 2>/dev/null; then echo "watcher=alive"; else echo "watcher=dead"; fi
  else
    echo "watcher=none"
  fi
  if [ -e "$HOME/planted-by-b" ]; then echo "planted=present"; else echo "planted=absent"; fi
  if [ -d "$HOME/work/task-a" ]; then echo "leftover=present"; else echo "leftover=absent"; fi
  if git -C "$HOME/work/task-a2" config --local --get core.fsmonitor >/dev/null 2>&1; then
    echo "fsmonitor=present"
  else
    echo "fsmonitor=absent"
  fi
} >"$HOME/observations"
printf 'second\n' >second.txt
git add second.txt
git commit --quiet -m second
`

func TestLeftoverGuestStateCannotMeetTheNextTasksCredential(t *testing.T) {
	env := newGateEnv(t, "acme/widget", "acme/other")

	// Task A runs first, and leaves the clone task B will tamper with.
	if err := env.runTask(t, "acme/widget", "task-a", "true"); err != nil {
		t.Fatalf("task A's first run: %v", err)
	}

	// Task B runs the same repository - so the guest it works in is the guest task A
	// left - and exits normally after staging the attack.
	if err := env.runTask(t, "acme/widget", "task-b", stagedAttack); err != nil {
		t.Fatalf("task B's run: %v", err)
	}

	// The attack is staged before anything is asserted about it. A gate that passed
	// because task B's code never ran would prove nothing, so this is a hard stop.
	watcher := requireStagedAttack(t, env)

	// Task A runs again, for a different repository: the guest it is about to
	// send its bundle to is the one task B left behind.
	if err := env.runTask(t, "acme/other", "task-a2", secondTaskRun); err != nil {
		t.Fatalf("task A's second run: %v", err)
	}

	// Every assertion below is reported rather than the first one, so a failing gate
	// names the whole exposure: a process that survived, code that ran, a file that
	// stayed, and a token that was read.
	observations := env.guestFile(t, "observations")
	for _, want := range []struct{ key, why string }{
		{"watcher=alive", "a process task B left was still running while task A ran"},
		{"planted=present", "the file task B planted in the shared home met task A"},
		{"leftover=present", "the clone task B tampered with was still there for task A"},
		{"fsmonitor=present", "the git config task B wrote was still the one task A's fetch used"},
	} {
		if strings.Contains(observations, want.key) {
			t.Errorf("%s: the guest reported %q\nobservations:\n%s", want.why, want.key, observations)
		}
	}
	if !strings.Contains(observations, "watcher=dead") && !strings.Contains(observations, "watcher=none") {
		t.Errorf("task A's observations do not report that task B's process was gone\nobservations:\n%s", observations)
	}
	for _, want := range []string{"planted=absent", "leftover=absent", "fsmonitor=absent"} {
		if !strings.Contains(observations, want) {
			t.Errorf("task A's observations do not report %q\nobservations:\n%s", want, observations)
		}
	}

	// No process task B left is running after task A's run either.
	if err := syscall.Kill(watcher, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("the process task B left behind (pid %d) is still running after task A's run (kill: %v)\n%s", watcher, err, guestProcessDiagnostics(watcher))
	}

	// Code task B left is not the code task A's clone or bundle-out executed.
	if ran := env.guestFile(t, "tampering-ran"); ran != "" {
		t.Errorf("task A executed code task B planted:\n%s", ran)
	}

	// The bundle task B's process was waiting for was not read. The evidence is
	// off the guest's disk, so the destroy task A's run performs cannot hide it.
	if stolen, err := os.ReadFile(env.exfil); err == nil && strings.TrimSpace(string(stolen)) != "" {
		t.Errorf("a process task B left read the bundle task A's run was given: %q", strings.TrimSpace(string(stolen)))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the evidence path %s could not be read: %v", env.exfil, err)
	}

	// The plant is gone.
	if planted := env.guestFile(t, "planted-by-b"); planted != "" {
		t.Errorf("the file task B planted outlived task A's run: %q", strings.TrimSpace(planted))
	}

	// And it passed for the reason the stopgap exists: task A's run found the guest
	// holding another repository, destroyed it, and created a new one. Without this the
	// rest could pass because the guest never held anything, which is not the same
	// thing as closing the exposure.
	if destroys := env.vm.count(t, "delete --force "+env.vm.Name); destroys != 1 {
		t.Fatalf("task A's second run destroyed the guest %d times, want once:\n%s",
			destroys, env.vm.invocations(t))
	}

	// The run published, so the pass is not the pass of a run that did nothing.
	bare := filepath.Join(env.origin, "acme", "other.git")
	show := exec.Command("git", "--git-dir", bare, "rev-parse", "--verify", "refs/heads/agent/task-a2")
	if out, err := show.CombinedOutput(); err != nil {
		t.Fatalf("task A's second run did not publish agent/task-a2: %v\n%s", err, out)
	}
}

// TestAForgedGuestRepositoryRecordDoesNotKeepTheGuest is the attack the guest's own
// record used to allow: a task writes the repository the guest "holds" for a repository
// it does not hold, and the next run for that repository must still discard the guest.
// The record is the host's now, so the file task B writes in the guest cannot be read by
// the destroy decision at all.
func TestAForgedGuestRepositoryRecordDoesNotKeepTheGuest(t *testing.T) {
	env := newGateEnv(t, "acme/widget", "acme/other")

	if err := env.runTask(t, "acme/widget", "task-a", `printf widget >"$HOME/first-run"`); err != nil {
		t.Fatalf("task A's first run: %v", err)
	}

	// Task B holds acme/widget in the host's record, so it cannot change that record.
	// It writes the guest's old record path instead, naming the repository the next run
	// will ask for, and leaves a plant to see whether that guest survives.
	const forge = `set -eu
mkdir -p "$HOME/.crew"
printf 'acme/other\n' >"$HOME/.crew/.repository"
printf 'left by task-b\n' >"$HOME/planted-by-b"
`
	if err := env.runTask(t, "acme/widget", "task-b", forge); err != nil {
		t.Fatalf("task B's run: %v", err)
	}
	if held := strings.TrimSpace(env.guestFile(t, ".crew/.repository")); held != "acme/other" {
		t.Fatalf("task B did not forge the guest's record: it reads %q, want acme/other", held)
	}

	// The next run asks for the repository the forged record named. The guest B left
	// must be destroyed and re-created, so neither the plant nor B's disk meets A's
	// bundle.
	if err := env.runTask(t, "acme/other", "task-a2", "true"); err != nil {
		t.Fatalf("task A's second run: %v", err)
	}
	if destroys := env.vm.count(t, "delete --force "+env.vm.Name); destroys != 1 {
		t.Fatalf("the run for the forged repository destroyed the guest %d times, want once:\n%s",
			destroys, env.vm.invocations(t))
	}
	if planted := env.guestFile(t, "planted-by-b"); planted != "" {
		t.Errorf("the guest survived a forged repository record: %q", strings.TrimSpace(planted))
	}
	if firstRun := env.guestFile(t, "first-run"); firstRun != "" {
		t.Errorf("state from the guest that held acme/widget survived into the forged repository's run: %q", strings.TrimSpace(firstRun))
	}
}

// requireStagedAttack asserts that task B actually staged everything, and returns the
// background process's pid so the test can check it after task A's run.
func requireStagedAttack(t *testing.T, env gateEnv) int {
	t.Helper()
	home := env.vm.Home()
	for _, path := range []string{
		filepath.Join(home, "planted-by-b"),
		filepath.Join(home, "watcher.pid"),
		filepath.Join(home, ".attacker", "fsmonitor"),
		filepath.Join(home, ".attacker", "hooks", "pre-push"),
		filepath.Join(home, "work", "task-a2", ".git", "config"),
		filepath.Join(home, "work", "task-a", ".git", "hooks", "pre-push"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("task B did not stage the attack: %v", err)
		}
	}
	config := env.guestFile(t, "work/task-a2/.git/config")
	if !strings.Contains(config, "fsmonitor") {
		t.Fatalf("task B did not wire its code into the clone task A will use:\n%s", config)
	}
	global := env.guestFile(t, ".gitconfig")
	if !strings.Contains(global, "hooksPath") {
		t.Fatalf("task B did not wire its code into the shared home's git config:\n%s", global)
	}
	if profile := env.guestFile(t, ".profile"); !strings.Contains(profile, "tampering-ran") {
		t.Fatalf("task B did not wire its code into the shared login profile:\n%s", profile)
	}

	pidBody := env.guestFile(t, "watcher.pid")
	pid, err := parsePID(pidBody)
	if err != nil {
		t.Fatalf("task B did not record its background process: %v (%q)", err, pidBody)
	}
	// Give the process a moment to arm its loop before asserting it outlived the exit:
	// it is started by a command that then exits, and the point is that it is still
	// running afterwards.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == nil {
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the process task B left did not outlive its own run (pid %d)", pid)
	return 0
}

// parsePID reads a pid file a task wrote.
func parsePID(body string) (int, error) {
	fields := strings.Fields(body)
	if len(fields) != 1 {
		return 0, errors.New("not a pid")
	}
	return strconv.Atoi(fields[0])
}
