package main

// A model of the guest VM for the tests that need one to persist, to hold processes,
// and to be destroyed.
//
// The rest of the suite uses fakeLimactl, which answers `list` from a canned string and
// execs the guest command locally on the test's own HOME: it has no disk and no
// processes, so it cannot tell "the guest still holds what the last task left" from
// "the guest was destroyed and re-created". This fake is the lifecycle instead:
//
//	create   makes the instance's home from the image template
//	start    marks the instance running
//	shell    runs the command as a local child with HOME pointing at the instance's
//	         home and this instance's marker in its environment
//	delete   ends every process carrying that marker and removes the instance directory
//
// Those are the four properties the code under test is allowed to rely on inside a real
// VM, and each has a real counterpart: a guest's home outlives a normal exit, a process
// one task leaves behind keeps running after that task exits, and destroy ends both. The
// disk half is literal - the guest's home is a directory on this machine, and a test
// reads it the way it reads any fixture. The process half is the model: a real destroy
// cannot leave a guest process behind, so `delete` ends every process the instance
// started and waits until they are gone.
//
// The marker is an environment variable rather than a session or a process group,
// because neither is usable here: macOS `ps` reports the session of a setsid process as
// 0, and the code under test deliberately starts a guest command in a new process group
// inside the same session (that is the cancellation path, internal/lima's runWrapper), so
// a group-shaped model would report orphans a real VM does not have. Every guest command
// and everything it starts inherits the marker, and `delete` finds them by scanning for
// it - through /proc on Linux, through `ps -E` on macOS.
//
// What the model cannot see is a guest process that deliberately scrubs its own
// environment after starting: a real destroy takes the VM's kernel with it and does not
// care. The gate's attacker does not scrub, and its comment says why.
//
// The fake is this test binary, because a shell script cannot read a process's
// environment portably - `ps` takes `-E` on macOS and reads /proc on Linux - and cannot
// answer `list` with the instance's own state. A shim named limactl on PATH re-execs the
// binary with FM_FAKE_LIMACTL set, and TestMain answers before the testing framework
// exists, so the fake's stdout carries only what limactl would print and its exit status
// is the guest command's.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// nextGitConfigEnv appends one key/value pair to the GIT_CONFIG_COUNT/
// GIT_CONFIG_KEY_<n>/GIT_CONFIG_VALUE_<n> environment list git reads, through
// set. Appending rather than assigning index 0 is the point: the environment
// this suite inherits may already carry entries (a harness hooksPath, say),
// and replacing the list would silently drop them for every git the tests run.
func nextGitConfigEnv(key, value string, set func(k, v string)) {
	n, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	if err != nil || n < 0 {
		n = 0
	}
	set("GIT_CONFIG_KEY_"+strconv.Itoa(n), key)
	set("GIT_CONFIG_VALUE_"+strconv.Itoa(n), value)
	set("GIT_CONFIG_COUNT", strconv.Itoa(n+1))
}

// appendGitConfigEnv is nextGitConfigEnv for a test: the entries are restored
// when the test ends, and the next test appends its own at the then-current
// index. Tests in this package do not run in parallel, so the shared list is
// never appended to concurrently.
func appendGitConfigEnv(t *testing.T, key, value string) {
	t.Helper()
	nextGitConfigEnv(key, value, func(k, v string) { t.Setenv(k, v) })
}

func TestMain(m *testing.M) {
	// The fake branch runs before testing.M, so no testing flag is parsed, nothing of
	// the framework's own output reaches the fake's stdout, and os.Exit is not the
	// framework's to guard.
	if os.Getenv("FM_FAKE_LIMACTL") == "1" {
		os.Exit(fakeLimactlMain(os.Args[1:]))
	}
	// No git the suite runs may detach its auto-maintenance. A push into a
	// test's temporary origin spawns `git maintenance run --auto --detach`,
	// whose repack child is still writing objects/pack when t.TempDir cleanup
	// deletes the origin - RemoveAll then fails with ENOTEMPTY and the test
	// flakes (TestPublishingNeverDiscardsCommitsOnTheTaskBranch, 6 of 10 local
	// runs). gc.auto=0 alone did not stop it; gc.autoDetach=false does, and it
	// changes no outcome any test asserts.
	nextGitConfigEnv("gc.autoDetach", "false", func(k, v string) { _ = os.Setenv(k, v) })
	// Every test that runs a command now needs a per-user config directory: the guest's
	// residency lock lives under it. A build sandbox has no home at all (HOME is
	// /homeless-shelter and read-only), and the operator's own home is the wrong place for
	// a test's lock, so the suite gets one of its own. A test that needs a specific home
	// sets it and gets this one back afterwards.
	//
	// A child of this suite is given its parent's HOME instead, and makes none of its own:
	// a lock the parent holds and a lock the child takes have to be the same file, and a
	// test's own t.Setenv("HOME", ...) is part of what it passed down.
	if os.Getenv(testHomeMarker) != "" {
		os.Exit(m.Run())
	}
	home, err := os.MkdirTemp("", "crew-sandbox-test-home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "no test home: %v\n", err)
		os.Exit(1)
	}
	_ = os.Setenv(testHomeMarker, home)
	_ = os.Setenv("HOME", home)
	_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// testHomeMarker tells a child of this suite that a home was already chosen for it.
const testHomeMarker = "FM_TEST_HOME"

// fakeVM is one instance store and the limactl that drives it.
type fakeVM struct {
	// Name is the Lima instance name every command in a test uses.
	Name string
	// Store is the instance store: one directory per instance, created and removed by
	// the fake's own lifecycle.
	Store string
	// Template is the directory a created instance's home is copied from, standing in
	// for the guest image: what provisioning puts in the agent's home before any task
	// runs, and what a destroyed and re-created guest comes back with.
	Template string
	// Log is where every limactl invocation is recorded, one line each.
	Log string
}

// Home is the guest's home directory on the instance's disk. Destroying the instance
// removes it and creating the instance makes it again, which is what the tests read to
// tell "the guest still holds it" from "the guest is gone".
func (v *fakeVM) Home() string { return filepath.Join(v.Store, v.Name, "home") }

// invocations is what limactl was asked to do, one line per call.
func (v *fakeVM) invocations(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(v.Log)
	if err != nil {
		return ""
	}
	return string(body)
}

// count is how many invocations mention substr, which is how a test asks "was the guest
// destroyed at all?"
func (v *fakeVM) count(t *testing.T, substr string) int {
	t.Helper()
	return strings.Count(v.invocations(t), substr)
}

// newFakeVM puts the fake limactl on PATH and its environment in the test, so the next
// `run` in this test drives the model. HOME is moved to a temporary directory as well:
// the tool's own host-side state - the residency lock, which lives under the per-user
// config directory - must not land in the operator's account during a test, and the
// guest's home is the instance's, not the host account's.
func newFakeVM(t *testing.T, template map[string]string) *fakeVM {
	t.Helper()
	root := t.TempDir()
	hostHome := filepath.Join(root, "host-home")
	if err := os.MkdirAll(hostHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", hostHome)
	// os.UserConfigDir prefers XDG_CONFIG_HOME on Linux, so it is set as well and the
	// lock directory stays inside the test on both systems.
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(hostHome, "config"))

	vm := &fakeVM{
		Name:     "crew-sandbox",
		Store:    filepath.Join(root, "vm"),
		Template: filepath.Join(root, "image"),
		Log:      filepath.Join(root, "limactl.log"),
	}
	if err := os.MkdirAll(vm.Template, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range template {
		path := filepath.Join(vm.Template, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	shim := "#!/bin/sh\nexec \"$FM_FAKE_TEST_BIN\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "limactl"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FM_FAKE_LIMACTL", "1")
	t.Setenv("FM_FAKE_TEST_BIN", self)
	t.Setenv("FM_FAKE_VM_STORE", vm.Store)
	t.Setenv("FM_FAKE_VM_TEMPLATE", vm.Template)
	t.Setenv("FM_FAKE_LIMACTL_LOG", vm.Log)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Whatever an aborted test left running is destroyed with the test: a leaked guest
	// process is a process on the operator's machine, which is exactly what this model
	// exists to get right.
	t.Cleanup(func() {
		_ = exec.Command(filepath.Join(bin, "limactl"), "delete", "--force", vm.Name).Run()
	})
	return vm
}

// fakeLimactlMain is the fake's entry point: it answers the subcommands the lifecycle
// uses and refuses everything else, so a change that starts calling limactl differently
// fails here rather than in a test that silently keeps passing.
func fakeLimactlMain(args []string) int {
	store := os.Getenv("FM_FAKE_VM_STORE")
	if store == "" {
		fmt.Fprintln(os.Stderr, "fake limactl: FM_FAKE_VM_STORE is not set")
		return 1
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "fake limactl: no subcommand")
		return 1
	}
	if log := os.Getenv("FM_FAKE_LIMACTL_LOG"); log != "" {
		if f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = fmt.Fprintln(f, strings.Join(args, " "))
			_ = f.Close()
		}
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return fakeList(store, rest)
	case "create":
		return fakeCreate(store, rest)
	case "start":
		return fakeStart(store, rest, true)
	case "stop":
		return fakeStart(store, rest, false)
	case "delete":
		return fakeDelete(store, rest)
	case "shell":
		return fakeShell(store, rest)
	default:
		fmt.Fprintf(os.Stderr, "fake limactl: unexpected subcommand %s\n", sub)
		return 1
	}
}

// fakeList answers the forms the lifecycle reads: the all-instance JSON list, which
// is how existence is decided, and the named status and mount forms. A named
// instance that does not exist exits non-zero, which is how Lima reports it.
func fakeList(store string, args []string) int {
	if len(args) > 0 && args[0] == "--format" {
		return fakeListAll(store)
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "fake limactl list: no instance name")
		return 1
	}
	instance := filepath.Join(store, args[0])
	if _, err := os.Stat(instance); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl list: no instance %s\n", args[0])
		return 1
	}
	for _, arg := range args[1:] {
		if arg == "--json" {
			mounts, err := os.ReadFile(filepath.Join(instance, "mounts.json"))
			if err != nil {
				mounts = []byte("[]")
			}
			fmt.Printf("{\"config\":{\"mounts\":%s}}\n", strings.TrimSpace(string(mounts)))
			return 0
		}
	}
	if _, err := os.Stat(filepath.Join(instance, "running")); err == nil {
		fmt.Println("Running")
	} else {
		fmt.Println("Stopped")
	}
	return 0
}

// fakeListAll answers `list --format json` with every instance in the store, one bare
// JSON object per line as Lima prints them, and exits zero even when the store is
// empty: "no instances" is an answer, not a failure, and the caller decides whether
// its own name is among them.
func fakeListAll(store string) int {
	type instance struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	instances := []instance{}
	entries, err := os.ReadDir(store)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "fake limactl list: %v\n", err)
		return 1
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		status := "Stopped"
		if _, err := os.Stat(filepath.Join(store, entry.Name(), "running")); err == nil {
			status = "Running"
		}
		instances = append(instances, instance{Name: entry.Name(), Status: status})
	}
	for _, instance := range instances {
		body, err := json.Marshal(instance)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fake limactl list: %v\n", err)
			return 1
		}
		fmt.Println(string(body))
	}
	return 0
}

// fakeCreate makes an instance, copies the image template into its home, and gives it
// the marker `delete` and `shell` find its processes by. It reads --name and applies
// the mount overrides the tool passes with --set, so an instance created with a
// workspace reports that mount for the rest of its life, as Lima does.
func fakeCreate(store string, args []string) int {
	name := ""
	mounts := make([]json.RawMessage, 0)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--name":
			i++
			if i < len(args) {
				name = args[i]
			}
		case "--set":
			i++
			if i < len(args) {
				set := args[i]
				if idx := strings.Index(set, "["); idx >= 0 {
					var parsed []json.RawMessage
					if err := json.Unmarshal([]byte(set[idx:]), &parsed); err != nil {
						fmt.Fprintf(os.Stderr, "fake limactl create: mount override %q: %v\n", set, err)
						return 1
					}
					mounts = append(mounts, parsed...)
				}
			}
		}
	}
	if name == "" {
		fmt.Fprintln(os.Stderr, "fake limactl create: no --name")
		return 1
	}
	instance := filepath.Join(store, name)
	if _, err := os.Stat(instance); err == nil {
		fmt.Fprintf(os.Stderr, "fake limactl create: instance %s already exists\n", name)
		return 1
	}
	home := filepath.Join(instance, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl create: %v\n", err)
		return 1
	}
	encodedMounts, err := json.Marshal(mounts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl create: %v\n", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(instance, "mounts.json"), encodedMounts, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl create: %v\n", err)
		return 1
	}
	if template := os.Getenv("FM_FAKE_VM_TEMPLATE"); template != "" {
		if err := copyTree(template, home); err != nil {
			fmt.Fprintf(os.Stderr, "fake limactl create: %v\n", err)
			return 1
		}
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl create: %v\n", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(instance, "marker"), []byte(hex.EncodeToString(token[:])), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl create: %v\n", err)
		return 1
	}
	return 0
}

// fakeStart writes or removes the running marker. Boot and provisioning are what the
// caller waits for in a real guest and this model has nothing to do, so it is instant;
// the cost of a real one is measured in the pull request, not here.
func fakeStart(store string, args []string, running bool) int {
	name := ""
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			name = arg
		}
	}
	if name == "" {
		fmt.Fprintln(os.Stderr, "fake limactl start: no instance name")
		return 1
	}
	instance := filepath.Join(store, name)
	if _, err := os.Stat(instance); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl start: no instance %s\n", name)
		return 1
	}
	marker := filepath.Join(instance, "running")
	if !running {
		_ = os.Remove(marker)
		return 0
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl start: %v\n", err)
		return 1
	}
	return 0
}

// fakeDelete destroys the instance: it ends every process the instance started and then
// removes its disk. This is the operation the gate turns on, so it does the same two
// things a real destroy does, in the same order - processes first, so nothing is left
// writing into a disk that is about to disappear.
func fakeDelete(store string, args []string) int {
	name := ""
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			name = arg
		}
	}
	if name == "" {
		fmt.Fprintln(os.Stderr, "fake limactl delete: no instance name")
		return 1
	}
	instance := filepath.Join(store, name)
	if _, err := os.Stat(instance); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl delete: no instance %s\n", name)
		return 1
	}
	if marker, err := os.ReadFile(filepath.Join(instance, "marker")); err == nil {
		endGuestProcesses(strings.TrimSpace(string(marker)))
	}
	if err := os.RemoveAll(instance); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl delete: %v\n", err)
		return 1
	}
	return 0
}

// fakeShell runs the guest command. argv is the agent wrapper and the command; the
// wrapper is stripped here because this machine has no `agent` account, and refusing
// when it is missing is what keeps the model honest about the path: every guest command
// the tool runs goes through the wrapper.
func fakeShell(store string, args []string) int {
	name, argv := "", []string(nil)
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--":
			argv = args[i+1:]
			i = len(args)
		case strings.HasPrefix(args[i], "-"):
			// --tty=false and any other flag; the name is the only other word.
		default:
			name = args[i]
		}
	}
	if name == "" || len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "fake limactl shell: want <name> -- <argv>")
		return 1
	}
	instance := filepath.Join(store, name)
	if _, err := os.Stat(filepath.Join(instance, "running")); err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl shell: instance %s is not running\n", name)
		return 1
	}
	marker, err := os.ReadFile(filepath.Join(instance, "marker"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake limactl shell: instance %s has no marker: %v\n", name, err)
		return 1
	}
	command, ok := stripAgentWrapper(argv)
	if !ok {
		fmt.Fprintf(os.Stderr, "fake limactl shell: guest command is not wrapped as the agent user: %q\n", argv)
		return 1
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = guestEnv(filepath.Join(instance, "home"), strings.TrimSpace(string(marker)))
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return 128 + int(status.Signal())
			}
			return exit.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "fake limactl shell: %v\n", err)
		return 1
	}
	return 0
}

// stripAgentWrapper removes the `sudo -n -u agent -H --` prefix the tool always puts in
// front of a guest command, and reports whether it was there.
func stripAgentWrapper(argv []string) ([]string, bool) {
	if len(argv) == 0 || argv[0] != "sudo" {
		return nil, false
	}
	for i, arg := range argv {
		if arg == "--" && i+1 < len(argv) {
			return argv[i+1:], true
		}
	}
	return nil, false
}

// guestMarker is the environment variable that marks a process as inside the instance.
// Every guest command carries it and everything a guest command starts inherits it.
const guestMarker = "FM_FAKE_GUEST"

// guestEnv is the environment a guest command gets: the model's own, except that HOME
// is the instance's home rather than the host account's, the host's system git config is
// out of the picture so the guest image is the only system config there is, and the
// instance's marker is added so `delete` can find what the guest started.
func guestEnv(home, marker string) []string {
	replaced := map[string]bool{
		"HOME":                true,
		"GIT_CONFIG_NOSYSTEM": true,
		"GIT_TERMINAL_PROMPT": true,
		guestMarker:           true,
	}
	env := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if replaced[name] {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		guestMarker+"="+marker,
	)
}

// endGuestProcesses SIGKILLs every process carrying the instance's marker and waits for
// the scan to show none left. It is the model's destroy: a VM's destroy takes the kernel
// with it, so a destroy that returned while a guest process still ran would be a model
// that produced leaks a real guest cannot.
func endGuestProcesses(marker string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		pids := guestProcesses(marker)
		if len(pids) == 0 {
			return
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// guestProcesses lists the processes whose environment carries the instance's marker.
func guestProcesses(marker string) []int {
	wanted := guestMarker + "=" + marker
	switch runtime.GOOS {
	case "linux":
		return procProcesses(wanted)
	case "darwin":
		return psProcesses(wanted)
	default:
		return nil
	}
}

// procProcesses reads the marker out of /proc, which is exact on Linux and needs no
// privileges for this account's own processes.
func procProcesses(wanted string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		env, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
		if err != nil {
			continue
		}
		if strings.Contains(string(env), wanted) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// psProcesses reads the marker out of `ps -E`, which is how BSD ps shows a process's
// environment. It is the macOS path; `ps -E` shows the environment of own-uid processes.
func psProcesses(wanted string) []int {
	ps := psBinary()
	if ps == "" {
		return nil
	}
	out, err := exec.Command(ps, "-A", "-E", "-ww", "-o", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	return pidsFromPS(out, wanted)
}

// psBinary is where `ps` is. Looking on PATH alone is not enough: a Nix build's PATH is
// the derivation's inputs and does not include the machine's own userland, while the
// model's subject is the machine. The absolute paths are the same program PATH would
// name, and they are only reached when PATH has none.
func psBinary() string {
	if path, err := exec.LookPath("ps"); err == nil {
		return path
	}
	for _, path := range []string{"/bin/ps", "/usr/bin/ps"} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// pidsFromPS picks the marked lines out of `ps ... -o pid=,command=` output, where the
// environment follows the command on the same line.
func pidsFromPS(out []byte, wanted string) []int {
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, wanted) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// guestProcessDiagnostics says what the model could see of one process, for a failure
// message. It reports whether the process was in the table at all and whether its marker
// was there - never the line itself, which carries the environment of whoever ran the
// suite.
func guestProcessDiagnostics(pid int) string {
	ps := psBinary()
	if ps == "" {
		return "ps: no ps binary was found"
	}
	out, err := exec.Command(ps, "-A", "-E", "-ww", "-o", "pid=,command=").Output()
	if err != nil {
		return fmt.Sprintf("ps: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), strconv.Itoa(pid)+" ") {
			continue
		}
		if strings.Contains(line, guestMarker+"=") {
			return "ps: the process is listed with the guest's marker"
		}
		return "ps: the process is listed without the guest's marker"
	}
	return fmt.Sprintf("ps: pid %d is not in the table at all", pid)
}

// copyTree copies the image template into a new instance's home.
func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer source.Close()
		copied, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(copied, source); err != nil {
			copied.Close()
			return err
		}
		return copied.Close()
	})
}
