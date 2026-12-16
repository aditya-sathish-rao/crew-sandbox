// Package lima drives the guest VM through limactl. It is the only package that
// knows the VM exists; everything above it works in terms of "run this command
// in the guest".
//
// The VM definition is embedded rather than read from disk so a built binary
// cannot be pointed at a different definition by editing a file next to it. The
// one thing that varies per run is the workspace mount, which is applied as a
// limactl --set override so the embedded definition stays the single source of
// truth for everything else.
package lima

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed lima.yaml
var definition []byte

// ErrNotInstalled is returned when limactl is not on PATH. The caller turns this
// into an actionable message rather than a stack trace.
var ErrNotInstalled = errors.New("limactl not found on PATH")

// AgentUser is the unprivileged account inside the guest. The Lima user is the
// administration account and keeps passwordless sudo, so anything the operator
// did not write must run as AgentUser rather than as the Lima user.
const AgentUser = "agent"

// agentWrap is the sudo invocation that drops from the Lima user to AgentUser.
const agentWrap = "sudo"

// workdirScript enters $1 and runs the rest of the argv from there. It runs after the
// privilege drop, so the agent's own directories are reachable.
const workdirScript = `cd "$1" && shift && exec "$@"`

// asAgent wraps argv so the guest runs it as AgentUser instead of as the Lima user.
//
// It is unexported on purpose: Run, RunInput and RunIO wrap unconditionally, so there
// is no way for a caller to run a guest command as the administration account by
// forgetting a wrapper. That is the difference between a boundary and a convention.
//
// `sudo -n` fails closed: if the guest ever stopped permitting it, the command
// fails rather than silently running as the administration account. `-H` points
// HOME at the agent's home, so tool configuration and caches are the agent's
// rather than the admin account's.
//
// A workdir is entered inside the wrapper, not by limactl's --workdir. limactl
// applies its --workdir to the ssh session, which is the Lima user, before this
// wrapper runs; /home/agent is 0750 agent:agent, so the session cannot traverse into
// the agent's work area and the cd fails before the command ever starts. `cd ... &&
// exec` runs as AgentUser and replaces the wrapper shell, so the command keeps its
// argv, its signals and its exit status.
func asAgent(argv []string, workdir string) []string {
	if workdir != "" {
		argv = append([]string{"bash", "-c", workdirScript, "crew-sandbox-workdir", workdir}, argv...)
	}
	wrapped := make([]string, 0, len(argv)+6)
	wrapped = append(wrapped, agentWrap, "-n", "-u", AgentUser, "-H", "--")
	return append(wrapped, argv...)
}

// Guest is a handle on one Lima instance.
type Guest struct {
	// Name is the Lima instance name. It is the unit of lifecycle: one name, one
	// VM, one disk.
	Name string
	// Definition is the YAML the VM is created from. Empty means the embedded
	// definition.
	Definition []byte
	// Mounts are host directories to expose to the guest. Empty means the guest
	// sees nothing of the host, which is the default the embedded definition
	// already encodes.
	Mounts []Mount
	// CPUs, MemoryBytes and DiskBytes are the sizes this run asks for. Zero asks
	// for nothing: at creation the default applies, and on an existing instance
	// the size Lima recorded at creation stands - so a later run that asks for
	// nothing does not try to resize a guest it did not create. A non-zero size
	// is fixed at creation like a mount: Start refuses it on an instance that
	// already exists with another.
	CPUs        int
	MemoryBytes int64
	DiskBytes   int64
	// Limactl is the binary to invoke. Empty means "limactl" from PATH.
	Limactl string
	// SSH is the ssh client Attach invokes. Empty means "ssh" from PATH.
	SSH string
}

// Mount is one host directory exposed to the guest. Writable is false unless the
// caller asks for it; a read-only mount is the safe default for a workspace the
// guest only needs to read.
type Mount struct {
	Location   string
	MountPoint string
	Writable   bool
}

// Status is Lima's view of an instance.
type Status string

const (
	StatusRunning Status = "Running"
	StatusStopped Status = "Stopped"
	StatusUnknown Status = ""
)

func (g Guest) binary() string {
	if g.Limactl != "" {
		return g.Limactl
	}
	return "limactl"
}

func (g Guest) definition() []byte {
	if len(g.Definition) > 0 {
		return g.Definition
	}
	return definition
}

// Status reports whether the instance is running. A missing instance is reported
// as StatusUnknown with no error: "not created yet" is a normal state, not a
// failure. Every other failure of `limactl list` is an error, because "I could not
// ask Lima" is not the answer "the instance does not exist", and a caller that
// discarded a disk on it would skip the discard for a guest that is still there.
//
// The answer comes from listing every instance rather than from `list <name>`:
// Lima exits non-zero for a name it cannot find, and a non-zero exit is also how
// every other failure reports itself, so a named lookup cannot tell the two apart.
// Listing all and looking for the name can.
func (g Guest) Status() (Status, error) {
	info, found, err := g.instance()
	if err != nil || !found {
		return StatusUnknown, err
	}
	return Status(info.Status), nil
}

// instanceInfo is the part of one `limactl list --format json` object the
// lifecycle reads: whether the instance is there, its status, and the sizes
// Lima recorded when it was created.
type instanceInfo struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	CPUs   int    `json:"cpus"`
	Memory int64  `json:"memory"`
	Disk   int64  `json:"disk"`
}

// instance finds this instance in Lima's list. found is false, with no error,
// when it is absent; a list that cannot be read is an error, never an absence.
func (g Guest) instance() (instanceInfo, bool, error) {
	out, err := g.run("list", "--format", "json")
	if err != nil {
		if isNotInstalled(err) {
			return instanceInfo{}, false, ErrNotInstalled
		}
		return instanceInfo{}, false, fmt.Errorf("limactl list --format json: %w", err)
	}
	return parseInstance(out, g.Name)
}

// parseInstance reads what `limactl list --format json` prints: JSON lines, one
// bare object per instance. An instance that is absent from the list answers
// found=false with no error; a line that is not an object is an error, because a
// list this package cannot read must not be mistaken for an instance that is gone.
func parseInstance(out, name string) (instanceInfo, bool, error) {
	decoder := json.NewDecoder(strings.NewReader(out))
	for {
		var instance instanceInfo
		if err := decoder.Decode(&instance); err != nil {
			if errors.Is(err, io.EOF) {
				return instanceInfo{}, false, nil
			}
			return instanceInfo{}, false, fmt.Errorf("limactl list --format json: %w", err)
		}
		if instance.Name == name {
			return instance, true, nil
		}
	}
}

// ErrMountsNotApplied is returned when a mount was requested for an instance that
// already exists. Lima fixes mounts at creation time, so starting an existing
// instance cannot add one. Silently ignoring the request would run the command
// without the workspace the operator asked for, which is worse than refusing.
var ErrMountsNotApplied = errors.New("mounts cannot be added to an existing instance")

// Start creates the instance if it is missing and starts it. It is idempotent:
// starting a running instance is a no-op.
//
// A mount is only honoured when the instance is created. If mounts were requested
// and the existing instance does not already have them, Start refuses rather than
// running the command without the workspace. An instance that already carries the
// requested mount is fine: the second and later runs of the same workspace must
// work, not fail. Sizes are the same: honoured at creation, and a size asked for
// on an existing instance that was created with another is refused.
func (g Guest) Start() error {
	return g.start(true)
}

// StartForAttach starts the instance if it is stopped, without the mount check
// Start applies.
//
// Attach runs no command against a mount: it is the operator's own interactive
// session, not untrusted work. An instance created with a workspace must still be
// attachable, and refusing to start it because this run asked for no mount would
// make the one way into the VM depend on how the VM happened to be created.
func (g Guest) StartForAttach() error {
	return g.start(false)
}

func (g Guest) start(validateMounts bool) error {
	if err := g.requestedSizes().validate(); err != nil {
		return err
	}
	info, found, err := g.instance()
	if err != nil {
		return err
	}
	if !found {
		return g.create()
	}
	status := Status(info.Status)

	if validateMounts {
		if mismatch := sizeMismatch(g.requestedSizes(), Sizes{CPUs: info.CPUs, MemoryBytes: info.Memory, DiskBytes: info.Disk}); mismatch != "" {
			return fmt.Errorf(
				"%w: %s (%s); sizes are fixed when the guest is created - a disk cannot be shrunk, and growing one needs a recreate - so destroy then up to create it with the requested sizes",
				ErrSizesNotApplied, g.Name, mismatch,
			)
		}
		applied, err := g.appliedMounts()
		if err != nil {
			return err
		}
		if !mountsSatisfied(g.Mounts, applied) {
			return fmt.Errorf(
				"%w: %s was created with [%s] and this run asked for [%s]; destroy it and start it again",
				ErrMountsNotApplied, g.Name, describeMounts(applied), describeMounts(g.Mounts),
			)
		}
	}
	if status == StatusRunning {
		return nil
	}
	_, err = g.run("start", "--tty=false", g.Name)
	return err
}

// appliedMounts reads the mounts an existing instance was created with. Lima
// records them in the instance's own lima.yaml, which is the authoritative copy:
// the definition the operator passed is not what the instance is running.
func (g Guest) appliedMounts() ([]Mount, error) {
	out, err := g.run("list", g.Name, "--json")
	if err != nil {
		return nil, err
	}
	var info struct {
		Config struct {
			Mounts []struct {
				Location   string `json:"location"`
				MountPoint string `json:"mountPoint"`
				Writable   bool   `json:"writable"`
			} `json:"mounts"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return nil, fmt.Errorf("limactl list %s --json: %w", g.Name, err)
	}
	mounts := make([]Mount, 0, len(info.Config.Mounts))
	for _, m := range info.Config.Mounts {
		mounts = append(mounts, Mount{
			Location:   m.Location,
			MountPoint: m.MountPoint,
			Writable:   m.Writable,
		})
	}
	return mounts, nil
}

// describeMounts renders a mount list for an error message, so an operator can see
// which side differs: a mount they asked for and did not get, or one they did not ask
// for and already have.
func describeMounts(mounts []Mount) string {
	if len(mounts) == 0 {
		return "no mounts"
	}
	parts := make([]string, 0, len(mounts))
	for _, m := range mounts {
		mode := "ro"
		if m.Writable {
			mode = "rw"
		}
		parts = append(parts, fmt.Sprintf("%s -> %s (%s)", m.Location, m.MountPoint, mode))
	}
	return strings.Join(parts, ", ")
}

// mountsSatisfied reports whether the requested mounts and the instance's applied
// mounts are the same set.
//
// Both directions matter. A missing mount would run the command without the
// workspace the operator asked for. An *extra* mount is the more dangerous
// direction: an instance created earlier with a writable workspace carries that
// mount for its whole life, so a later run that asks for no workspace at all would
// otherwise pass this check and run against a writable host mount the operator
// believes is not there. Equality is also what makes the boundary stated in the
// README - "nothing from the host is mounted unless --workspace is given" - true of
// an existing instance rather than only of a freshly created one.
//
// A read-only request is not satisfied by a writable mount: the guest would have
// more access than asked for.
func mountsSatisfied(want, have []Mount) bool {
	if len(want) != len(have) {
		return false
	}
	matched := make([]bool, len(have))
	for _, w := range want {
		found := false
		for i, h := range have {
			if matched[i] {
				continue
			}
			if h.Location == w.Location && h.MountPoint == w.MountPoint && h.Writable == w.Writable {
				matched[i] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// create writes the definition to a temporary file and creates the instance from
// it. The mount overrides are applied with --set so the embedded definition keeps
// its "mount nothing" default and the mount is visibly a per-run decision.
//
// `limactl create` only creates; it leaves the instance stopped. Start is called
// afterwards so a first run actually runs the command instead of failing with
// "instance is stopped".
func (g Guest) create() error {
	dir, err := os.MkdirTemp("", "crew-sandbox-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	path := filepath.Join(dir, "lima.yaml")
	if err := os.WriteFile(path, g.definition(), 0o600); err != nil {
		return err
	}

	args := []string{"create", "--tty=false", "--name", g.Name}
	for _, override := range g.sizeOverrides() {
		args = append(args, "--set", override)
	}
	for _, m := range g.Mounts {
		args = append(args, "--set", mountOverride(m))
	}
	args = append(args, path)

	if _, err = g.run(args...); err != nil {
		return err
	}
	_, err = g.run("start", "--tty=false", g.Name)
	return err
}

// yqString escapes a value for the double-quoted YAML scalar mountOverride builds.
// The backslash has to be escaped before the quote, or a path ending in a backslash
// would escape the closing quote and break out of the scalar.
func yqString(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`)
}

// mountOverride renders one mount as a yq expression for limactl --set. The
// expression appends to the existing list so the definition's own mounts are
// preserved rather than replaced.
func mountOverride(m Mount) string {
	loc := yqString(m.Location)
	point := yqString(m.MountPoint)
	writable := "false"
	if m.Writable {
		writable = "true"
	}
	return fmt.Sprintf(
		`.mounts += [{"location": "%s", "mountPoint": "%s", "writable": %s}]`,
		loc, point, writable,
	)
}

// Stop stops the instance. Stopping a stopped instance is a no-op.
func (g Guest) Stop() error {
	status, err := g.Status()
	if err != nil {
		return err
	}
	if status != StatusRunning {
		return nil
	}
	_, err = g.run("stop", g.Name)
	return err
}

// Destroy deletes the instance and its disk. It is the only operation that
// discards guest state, and it has two callers: `crew-sandbox destroy`, and a
// repository-mode run in cmd/crew-sandbox, which destroys a guest that holds another
// repository before it trusts its disk again, and warns first.
func (g Guest) Destroy() error {
	_, err := g.run("delete", "--force", g.Name)
	return err
}

// shellArgs is the limactl argv that runs argv in the guest. Run, RunInput and RunIO
// all go through it so the paths cannot drift apart.
func (g Guest) shellArgs(argv []string) []string {
	return append([]string{"shell", "--tty=false", g.Name, "--"}, argv...)
}

// Run executes a command in the guest as the unprivileged `agent` account and
// returns its stdout. The command is passed as argv, never through a shell, so a
// workspace path or an argument containing spaces or quotes cannot become a second
// command.
//
// The agent wrapper is part of this call, not the caller's job: the Lima user is the
// administration account with passwordless sudo, so a guest command that ran as the
// Lima user would be one `sudo` from root.
//
// Use Run when the output is data the caller inspects; use RunIO when it is output
// a human or an orchestrator is watching.
func (g Guest) Run(argv []string, workdir string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("no command given")
	}
	return g.run(g.shellArgs(asAgent(argv, workdir))...)
}

// RunInput runs argv in the guest as the unprivileged `agent` account with input
// as its standard input, and returns its stdout.
//
// It exists for the value that has to cross the boundary without being a command
// argument and without landing on a host file: a bundle's bytes, whose guest copy
// is written by a command whose stdin is this string. Passing it through stdin
// keeps it out of every argv on both sides, where ps would show it.
func (g Guest) RunInput(argv []string, workdir, input string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("no command given")
	}
	return g.runWith(g.shellArgs(asAgent(argv, workdir)), input)
}

// RunInputBytes is RunInput for bytes that are not text: a git bundle is binary,
// and carrying it in a string would invite a caller to print, trim or re-encode
// it somewhere along the way.
func (g Guest) RunInputBytes(argv []string, workdir string, input []byte) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("no command given")
	}
	return g.runWithBytes(g.shellArgs(asAgent(argv, workdir)), input)
}

// RunBytes is Run for output that is not text, for the same reason RunInputBytes
// exists: a bundle the guest writes to its stdout comes back byte for byte.
func (g Guest) RunBytes(argv []string, workdir string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("no command given")
	}
	return g.runWithBytes(g.shellArgs(asAgent(argv, workdir)), nil)
}

// runToken names one run. It has to be unguessable enough that another process in
// the guest cannot claim a run's pidfile before the run writes it, and unique enough
// that one run can never end another's processes.
func runToken() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// guestPIDFile is where a run tells the host which guest-side process group to end
// if it is cancelled. The guest's /tmp is per-boot and cleaned by its own tmpfiles
// policy, and the token makes the name unique to the run.
func guestPIDFile(token string) string {
	return "/tmp/crew-sandbox-run-" + token + ".pid"
}

// runWrapper is the supervisor RunIO puts in front of the caller's argv in the
// guest. It starts the command in a process group of its own (set -m) and records
// that group in $1.
//
// The record is what makes cancellation reach the guest at all. `limactl shell
// --tty=false` allocates no pty, and sshd signals a session's process group when the
// connection drops only when that session owns one. A command that never writes to
// its now-closed stdout - `sleep 600` is the example - therefore survived Ctrl-C and
// kept running in the guest until it finished on its own.
//
// `set -m` does a second job here: job control is what keeps the command's stdin
// attached. POSIX assigns /dev/null as the stdin of an asynchronous list when job
// control is off, so without that line `run -- cat` would read EOF instead of what the
// operator types. It looks removable - the process group is the visible reason - so
// TestRunIODeliversStdinToTheGuestCommand holds it in place.
//
// The script has to work with stdout already gone, so it writes nothing but the
// pidfile. It reports the command's own status, so `run` keeps returning it, and it
// removes the record when the command finishes so a later run cannot inherit it.
//
// stderr is moved aside for the command and muted for the wrapper, because a shell
// with a job table announces how a background job died - "Segmentation fault: 11" -
// on the shell's own stderr. stderr in `run` belongs to the command, so the wrapper
// keeps its reports (or, mostly, the absence of them) to itself.
const runWrapper = `pidfile=$1
shift
exec 3>&2
set -m
"$@" 2>&3 3>&- &
group=$!
exec 2>/dev/null
printf '%s\n' "$group" >"$pidfile" || {
	kill -s TERM -- "-$group"
	wait "$group"
	echo "crew-sandbox: cannot record the run's process group in $pidfile" >&3
	exit 1
}
wait "$group"
status=$?
rm -f "$pidfile"
exit "$status"`

// endRunScript ends the process group a cancelled run recorded and removes the
// record. The plain pid is signalled as well as the group: the wrapper starts the
// command as a group leader, so the group is normally all there is, and the extra
// signal costs nothing when it is not.
//
// SIGTERM first and SIGKILL only for what is left, for the same reason RunIO's own
// cancellation waits: a guest command gets a chance to clean up, but a command that
// traps SIGTERM cannot outlive the run.
const endRunScript = `pidfile=$1
[ -f "$pidfile" ] || exit 0
group=$(cat "$pidfile" 2>/dev/null) || exit 0
rm -f "$pidfile"
case "$group" in ''|*[!0-9]*) exit 0 ;; esac
kill -s TERM -- "-$group" 2>/dev/null
kill -s TERM "$group" 2>/dev/null
tries=0
while [ "$tries" -lt 20 ] && kill -0 -- "-$group" 2>/dev/null; do
	sleep 0.1
	tries=$((tries + 1))
done
kill -s KILL -- "-$group" 2>/dev/null
kill -s KILL "$group" 2>/dev/null
exit 0`

// endRunTimeout bounds the second limactl invocation a cancelled run makes. It is
// a cleanup, so it must not turn a Ctrl-C into a hang.
const endRunTimeout = 15 * time.Second

// endRun ends the guest-side process group a cancelled RunIO recorded.
//
// The local SIGTERM RunIO sends is not enough on its own: the guest command is not
// a child of the local limactl, and with no pty the guest's sshd does not signal it
// either (see runWrapper). So the process group is ended through a second limactl
// invocation, which is the only channel the host has into the guest.
//
// The error is for the operator, not for the exit status: the run's own status is
// what the caller reports.
func (g Guest) endRun(pidfile string) error {
	ctx, cancel := context.WithTimeout(context.Background(), endRunTimeout)
	defer cancel()
	argv := []string{"bash", "-c", endRunScript, "crew-sandbox-run-end", pidfile}
	cmd := exec.CommandContext(ctx, g.binary(), g.shellArgs(asAgent(argv, ""))...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return fmt.Errorf("limactl shell: %w", err)
		}
		return fmt.Errorf("limactl shell: %s: %w", msg, err)
	}
	return nil
}

// RunIO runs argv in the guest as the unprivileged `agent` account, with the
// caller's streams wired straight through. Output is forwarded as it is produced
// rather than buffered until the command exits, stdin reaches the guest command, and
// stderr keeps its own stream instead of being folded into the error.
//
// The context cancels the guest command. Cancellation sends SIGTERM and only kills
// after a grace period: CommandContext's default is an immediate SIGKILL, which
// would deny a guest process the same chance to clean up that Ctrl-C in a terminal
// gives it. It then ends the guest-side process group as well, because the local
// signal reaches limactl and nothing beyond it (see runWrapper).
func (g Guest) RunIO(ctx context.Context, argv []string, workdir string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(argv) == 0 {
		return errors.New("no command given")
	}
	token, err := runToken()
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	pidfile := guestPIDFile(token)
	guest := append([]string{"bash", "-c", runWrapper, "crew-sandbox-run", pidfile}, argv...)

	cmd := exec.CommandContext(ctx, g.binary(), g.shellArgs(asAgent(guest, workdir))...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Cancel = func() error {
		// A guest command that has already exited reports ErrProcessDone; that is not
		// a cancellation failure, and propagating it would replace the exit status.
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			if kerr := g.endRun(pidfile); kerr != nil && stderr != nil {
				// Saying so is the point: an unreported failure here is the orphan this
				// path exists to prevent.
				fmt.Fprintf(stderr, "crew-sandbox: the cancelled command may still be running in the guest: %v\n", kerr)
			}
		}
		// No captured stderr: it went to the caller's stream. Wrap rather than
		// format so errors.As can still recover the guest command's exit status.
		return fmt.Errorf("limactl shell: %w", err)
	}
	return nil
}

// sshHost is the Host alias Lima writes into the instance's ssh.config. Lima
// derives it from the instance name by prefixing "lima-" and replacing dots and
// underscores with dashes, so the alias is not simply "lima-" + Name.
func (g Guest) sshHost() string {
	name := strings.ReplaceAll(g.Name, ".", "-")
	name = strings.ReplaceAll(name, "_", "-")
	return "lima-" + name
}

// sshConfigPath is the ssh config Lima writes for the instance. Lima documents it
// as a file that can be passed to `ssh -F`, which is what Attach does: it carries
// the identity file, the host key policy and the forwarded port, so none of that
// has to be re-derived here and none of it can drift from what Lima started.
func (g Guest) sshConfigPath() (string, error) {
	store := os.Getenv("LIMA_HOME")
	if store == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		store = filepath.Join(home, ".lima")
	}
	return filepath.Join(store, g.Name, "ssh.config"), nil
}

// shellQuote renders s as a single word for a POSIX shell. The remote command is
// one string that the guest's login shell parses, so every argument in it has to
// survive that parse unchanged.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("-_./:=@+,", r):
		default:
			safe = false
		}
		if !safe {
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellJoin quotes each word and joins them, producing one string a shell parses
// back into the same argv.
func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// attachScript is the command the guest runs once ssh has a pty: a login shell as
// AgentUser, in AgentUser's home, running argv if one was given.
//
// The `cd` is not decoration. The ssh session starts in the Lima user's home, which
// AgentUser cannot read, so a shell that inherited that directory would start in a
// place it has no permission to be.
//
// The command goes through `bash -lc` rather than being exec'd directly, because the
// guest's tools come from its own login profile: PATH, the proxy variables and the
// Nix profile are all set there. `attach -- herdr` has to resolve herdr the same way
// the operator would if they had typed it in the guest, and a direct exec would not.
func attachScript(argv []string, workdir string) string {
	dir := `"$HOME"`
	if workdir != "" {
		dir = shellQuote(workdir)
	}
	script := "cd " + dir + " && exec bash -l"
	if len(argv) > 0 {
		script = "cd " + dir + " && exec bash -lc " + shellQuote(shellJoin(argv))
	}
	return script
}

// Attach opens an interactive session in the guest as the unprivileged AgentUser.
//
// This is the only way to reach the guest's own terminal: Run, RunInput and RunIO
// force --tty=false because they are for commands whose output is data, so none can
// carry a full-screen program. Attach goes to ssh directly, with -tt to allocate a
// pty, and lands in a login shell as AgentUser.
//
// The ssh login itself is the Lima user, because that is the account Lima installs
// the instance key for; the session becomes AgentUser through the same sudo wrapper
// Run, RunInput and RunIO use. Attaching as the administration account would put the
// operator one `sudo` from root for no benefit, and would make the boundary depend on
// which command the operator happened to run.
//
// argv is optional. With none, the operator gets a shell; with some, the shell runs
// them, which is how `attach -- herdr` reaches a full-screen program in the guest.
// workdir is where the session starts; empty means AgentUser's home.
func (g Guest) Attach(ctx context.Context, argv []string, workdir string, stdin io.Reader, stdout, stderr io.Writer) error {
	config, err := g.sshConfigPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(config); err != nil {
		return fmt.Errorf("attach: %s: %w; start the guest first", config, err)
	}

	remote := shellJoin(asAgent([]string{"bash", "-c", attachScript(argv, workdir)}, ""))
	args := []string{
		"-F", config,
		// -tt, not -t: -t only asks for a pty when the local side has one, and the
		// point of attach is that the guest always gets one.
		"-tt",
		// Lima's own choice, for the same reason: without it ssh prints "Shared
		// connection to ... closed" over the session on exit.
		"-o", "LogLevel=ERROR",
		"--", g.sshHost(),
		remote,
	}

	ssh := g.SSH
	if ssh == "" {
		ssh = "ssh"
	}
	cmd := exec.CommandContext(ctx, ssh, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Cancel = func() error {
		// Same grace as RunIO: an interactive session gets a chance to exit cleanly
		// rather than being killed the instant the context is cancelled.
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ssh: %w", err)
	}
	return nil
}

// run invokes limactl and returns stdout. stderr is folded into the error so a
// failure carries Lima's own explanation.
func (g Guest) run(args ...string) (string, error) {
	return g.runWith(args, "")
}

// runWith is run with an optional stdin. Both output paths share it so a failure
// reads the same whether or not the command was fed something.
func (g Guest) runWith(args []string, stdin string) (string, error) {
	out, err := g.runWithBytes(args, []byte(stdin))
	return string(out), err
}

// runWithBytes is runWith for stdin and stdout that are bytes rather than text.
// An empty stdin and a nil stdin are the same thing to exec, which is why Run
// can pass nil here.
func (g Guest) runWithBytes(args []string, stdin []byte) ([]byte, error) {
	cmd := exec.Command(g.binary(), args...)
	if len(stdin) != 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// %w keeps the *exec.ExitError reachable: the caller returns the guest
		// command's own status instead of collapsing every failure to 1.
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return stdout.Bytes(), fmt.Errorf("limactl %s: %w", args[0], err)
		}
		return stdout.Bytes(), fmt.Errorf("limactl %s: %s: %w", args[0], msg, err)
	}
	return stdout.Bytes(), nil
}

func isNotInstalled(err error) bool {
	var execErr *exec.Error
	return errors.As(err, &execErr)
}
