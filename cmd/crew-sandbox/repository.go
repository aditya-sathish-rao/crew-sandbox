package main

// Repository mode: the run that mounts nothing.
//
// `--workspace DIR --writable` mounts a host directory read-write, and that is host
// code execution: .git/hooks, .git/config with core.hooksPath or core.fsmonitor, a
// Makefile, an .envrc or a package.json script all run on the operator's machine the
// next time they run git, make, direnv or npm in that directory. Nothing inside the
// guest can prevent it, because the code runs outside the boundary.
//
// Repository mode removes the mount instead of guarding it. The guest clones the
// repository onto its own disk, the agent works and commits there, and the branch
// leaves as refs/heads/agent/<task> through a push made with a token the broker mints
// for exactly that repository and this tool revokes at teardown. The operator reviews
// an ordinary pull request, so review is the way code reaches the host rather than
// one option among several.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/broker"
	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
)

// repositoryPattern is OWNER/NAME as the clone URL and the broker allowlist spell
// it. It is narrow on purpose: the value reaches a URL and a guest command, so a
// character that means something to either has no business in it. The allowlist
// comparison is exact, so this is also the only spelling an entry may take.
var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

// taskPattern is the alphabet a task id may use. The id becomes a directory name and
// a ref component, so it starts alphanumeric: "." and ".." would otherwise name the
// directory above the work area.
var taskPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// validTask is the task-id rule at the CLI boundary. It is the broker's
// [A-Za-z0-9._-]{1,128} narrowed to what a path component and a git ref allow:
// git refuses a ref with ".." in it, one ending in a dot, and one ending in .lock.
func validTask(task string) bool {
	return taskPattern.MatchString(task) &&
		!strings.Contains(task, "..") &&
		!strings.HasSuffix(task, ".") &&
		!strings.HasSuffix(task, ".lock")
}

// repositoryList is the --repository flag. It refuses a second repository rather
// than taking the last one: one token is scoped to one repository and the branch
// leaves as one ref, so a task naming two repositories has nowhere to put the
// second, and refusing is the whole decision rather than a deferred surprise at the
// push.
type repositoryList []string

func (l *repositoryList) String() string { return strings.Join(*l, ",") }

func (l *repositoryList) Set(value string) error {
	named := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	if len(named) == 0 {
		return errors.New("want OWNER/NAME")
	}
	for _, repo := range named {
		if !repositoryPattern.MatchString(repo) {
			return fmt.Errorf("%s is not OWNER/NAME", repo)
		}
		if slices.Contains(*l, repo) {
			continue
		}
		if len(*l) == 1 {
			return fmt.Errorf(
				"one task takes one repository, got %s and %s: one token, one repository, one branch",
				(*l)[0], repo,
			)
		}
		*l = append(*l, repo)
	}
	return nil
}

// newTask names a run the operator did not name. The id is short and random because
// it is also the ref component and the directory, and because two concurrent tasks
// must not collide.
func newTask() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("run: no task id and no randomness to make one: %w", err)
	}
	return "crew-" + hex.EncodeToString(b[:]), nil
}

// runInRepository is `run --repository OWNER/NAME`. The command runs in the guest's
// clone, as the agent account, with no host directory mounted.
func runInRepository(
	ctx context.Context,
	f guestFlags,
	repositories repositoryList,
	task string,
	brokerSocket string,
	command []string,
) error {
	// Each of these would otherwise be a quiet lie: a mount the operator believes is
	// gone, a writable mount that was never applied, or a command run somewhere other
	// than the clone they asked for.
	if f.workspace != "" {
		return errors.New("run: --repository and --workspace are exclusive; --repository replaces the host mount with a clone inside the guest")
	}
	if f.writable {
		return errors.New("run: --writable makes --workspace writable; repository mode mounts nothing, so there is nothing to make writable")
	}
	if f.workdir != "" {
		return errors.New("run: --workdir is not used with --repository; the command runs in the guest's clone")
	}
	if task == "" {
		named, err := newTask()
		if err != nil {
			return err
		}
		task = named
	}
	if !validTask(task) {
		return fmt.Errorf("run: --task %q must be 128 characters at most, start with a letter or digit, and use only A-Z, a-z, 0-9, '.', '_' and '-'; it may not contain '..', end in a dot, or end in '.lock'", task)
	}
	repo := repositories[0]

	// Preflight before the guest starts: a run that cannot publish leaves the operator
	// with nothing to review, so a broker that is down or a repository it will not
	// mint for fails here rather than after the agent has done the work.
	if err := requireRepository(ctx, brokerSocket, repo); err != nil {
		return err
	}
	minted, err := broker.Mint(ctx, brokerSocket, task, repo)
	if err != nil {
		return fmt.Errorf("run: the broker would not mint a token for %s: %w", repo, err)
	}

	g, err := f.guest()
	if err != nil {
		return err
	}
	started := false
	// The token is the guest's for the length of this run only, so taking it back is
	// not a best-effort cleanup: it runs on every path out, including a Ctrl-C or a
	// hangup in the middle of the command. The guest gives its copy up first; the revoke
	// is what makes the token unusable, and it runs even when the guest will not
	// cooperate.
	defer func() {
		if started {
			if _, forgetErr := g.Run([]string{"bash", "-c", forgetScript, "crew-sandbox", task}, ""); forgetErr != nil {
				fmt.Fprintf(os.Stderr, "crew-sandbox: the guest may still hold the token file: %v\n", forgetErr)
			}
		}
		revokeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if revokeErr := broker.Revoke(revokeCtx, brokerSocket, task); revokeErr != nil {
			fmt.Fprintf(os.Stderr, "crew-sandbox: the broker did not revoke the token for %s: %v\n", task, revokeErr)
		}
	}()

	if err := startGuestForRepository(g, repo); err != nil {
		return err
	}
	started = true
	if err := installCredential(g, task, minted.Token); err != nil {
		return err
	}
	work, err := prepareClone(g, repo, task)
	if err != nil {
		return err
	}
	fmt.Printf("crew-sandbox: task %s: cloned %s into %s on branch agent/%s\n", task, repo, work, task)

	runErr := g.RunIO(ctx, command, work, os.Stdin, os.Stdout, os.Stderr)
	// The clone's token lives one hour, so a command that ran longer leaves it spent. A
	// publish mints its own, and this is the only warning the operator gets.
	if expired, parseErr := tokenExpiry(minted.ExpiresAt); parseErr == nil && !expired.After(time.Now()) {
		fmt.Fprintf(os.Stderr, "crew-sandbox: the token minted for the clone expired at %s; a publish mints a fresh one\n", minted.ExpiresAt)
	}
	// The branch leaves even when the command failed: partial work is exactly what a
	// reviewer discards, and holding it back would hide it. The command's own exit
	// status still decides the run's.
	pushErr := publishBranch(g, brokerSocket, repo, task, work, minted.Token)
	var exitErr *exec.ExitError
	switch {
	case errors.As(runErr, &exitErr):
		if pushErr != nil {
			fmt.Fprintf(os.Stderr, "crew-sandbox: %v\n", pushErr)
		}
		return exitError{code: exitErr.ExitCode()}
	case runErr != nil:
		return errors.Join(runErr, pushErr)
	default:
		return pushErr
	}
}

// startGuestForRepository starts the guest, and makes sure everything on its disk
// belongs to this repository before this run's credential is handed to it.
//
// The guest is one VM with one disk and one home directory, and it outlives the run.
// That is what makes a repeat run of the same repository cheap, and it is also the
// exposure: state one task leaves behind - a git hook or a credential helper in a
// leftover clone, the home directory's own git config or login profile, a background
// process that outlived its command - is met by the next task's fetch and push, with
// that task's fresh token already on disk. Destroying the guest whenever the repository
// changes is the stopgap that closes it: the guest that held the other repository, its
// disk and every process in it are gone before this run's token reaches the guest.
//
// What it does not close is a second task in the same repository, because that guest
// deliberately survives a repeat run. Per-task users and the bundle-based transfer close
// that, and are separate work; SECURITY.md names the gap.
//
// The record of which repository the guest holds is the host's, keyed by instance name
// in the per-user config directory. It is not the guest's, because a task runs as agent
// inside the VM and could otherwise forge the answer and keep the disk it is about to
// hand the next task's credential to. A record that is missing, unreadable or not a
// repository name is unknown, and an unknown guest is destroyed rather than trusted:
// a guest created by `up` or by an older version of this tool holds state whose owner
// this version cannot name. A guest that does not exist yet is fresh by definition and
// is not destroyed, and a stopped guest that holds another repository is deleted
// without being booted first, so a repository change costs one boot, not two. The cost
// is one create, boot and provision the first time a repository is used, and nothing on
// a repeat run of the same repository.
func startGuestForRepository(g lima.Guest, repo string) error {
	held, err := readGuestRepository(g.Name)
	if err != nil {
		return err
	}
	// Read the status before Start: an instance that did not exist has not been created
	// yet, and whether the guest exists decides whether there is a disk to discard.
	// A list failure is an error rather than "missing", because skipping the discard for
	// a guest that is still there is exactly the exposure this function closes.
	status, err := g.Status()
	if err != nil {
		return fmt.Errorf(
			"run: the guest %s could not be inspected, so this run cannot tell whether its disk belongs to %s: %w",
			g.Name, repo, err,
		)
	}
	if held == repo {
		return g.Start()
	}
	if status != lima.StatusUnknown {
		// Said before it happens, because this discards a disk: a clone of the other
		// repository and anything in it that was never pushed go with it.
		fmt.Fprintf(os.Stderr,
			"crew-sandbox: destroying the guest: it held %s and this run is for %s, so its disk, its clones and any unpushed work in them go with it\n",
			describeHeldRepository(held), repo,
		)
		if err := g.Destroy(); err != nil {
			return fmt.Errorf(
				"run: the guest holds %s and could not be destroyed, so this run would meet its state with a fresh credential: %w",
				describeHeldRepository(held), err,
			)
		}
		if err := clearGuestRepository(g.Name); err != nil {
			return err
		}
	}
	if err := g.Start(); err != nil {
		return err
	}
	return recordGuestRepository(g.Name, repo)
}

// describeHeldRepository renders what the host records for a message. A guest with no
// record is not one that held nothing; it is one whose state has no owner this version
// can name, and saying so is more honest than reporting it empty.
func describeHeldRepository(held string) string {
	if held == "" {
		return "no recorded repository"
	}
	return held
}

// readGuestRepository is the repository the guest's disk belongs to, or "" when the
// host records none. The record is the host's, never the guest's: a task runs as agent
// inside the VM and cannot write this file, so it cannot turn the destroy guard off for
// a repository it does not hold. A record that is missing, unreadable or not a
// repository name is unknown, and unknown is destroyed rather than trusted.
func readGuestRepository(name string) (string, error) {
	path, err := guestStatePath(name, ".repository")
	if err != nil {
		return "", err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	held := strings.TrimSpace(string(body))
	if !repositoryPattern.MatchString(held) {
		return "", nil
	}
	return held, nil
}

// recordGuestRepository records the repository the guest holds. A run that cannot
// record it is refused: the next run would have no way to tell whether the disk it is
// about to hand a credential to belongs to this repository, and guessing there is the
// exposure this file exists to close.
func recordGuestRepository(name, repo string) error {
	path, err := guestStatePath(name, ".repository")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("run: the host directory for the guest's repository record: %w", err)
	}
	if err := os.WriteFile(path, []byte(repo+"\n"), 0o600); err != nil {
		return fmt.Errorf("run: the host file %s could not record that the guest holds %s, so the next run could not tell what its disk belongs to: %w", path, repo, err)
	}
	return nil
}

// clearGuestRepository forgets which repository the guest held, for when the guest has
// been destroyed.
func clearGuestRepository(name string) error {
	path, err := guestStatePath(name, ".repository")
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the guest's repository record %s: %w", path, err)
	}
	return nil
}

// requireRepository refuses a run whose broker is unreachable or whose repository it
// will not mint for. The broker's health route names the allowlist it is enforcing,
// which is the policy the operator actually started rather than one this tool reads
// from disk.
func requireRepository(ctx context.Context, brokerSocket, repo string) error {
	repos, err := broker.Repos(ctx, brokerSocket)
	if err != nil {
		return fmt.Errorf(
			"run: the token broker at %s is not answering: %w; start it with `crew-sandbox broker` and pass --broker-socket if it listens elsewhere",
			brokerSocket, err,
		)
	}
	for _, allowed := range repos {
		if allowed == repo {
			return nil
		}
	}
	return fmt.Errorf(
		"run: %s is not on the broker's repository allowlist [%s]; entries are spelled OWNER/NAME and compared exactly, and the broker will not mint a token for anything else",
		repo, strings.Join(repos, ", "),
	)
}

// installCredential puts the task's token, and the helper that answers git from it,
// in the guest. Only the agent account can read either.
//
// The token arrives on stdin rather than in argv or a host file, and the helper is a
// separate file rather than an inline `-c` value, so the token never lands in the
// clone's .git/config, in `ps`, or on the operator's disk.
func installCredential(g lima.Guest, task, token string) error {
	for _, file := range []struct{ name, content, mode string }{
		{"credential.sh", credentialHelper, "0700"},
		{"token", token, "0600"},
	} {
		argv := []string{"bash", "-c", installScript, "crew-sandbox", task, file.name, file.mode}
		if _, err := g.RunInput(argv, "", file.content); err != nil {
			return fmt.Errorf("run: the guest would not take the credential file: %w", err)
		}
	}
	return nil
}

// prepareClone makes the guest's work area a clone of the repository on the task's
// branch and returns its path. Re-running a task fetches into the clone that is
// already there and switches back to its branch, so earlier work is not thrown away.
func prepareClone(g lima.Guest, repo, task string) (string, error) {
	out, err := guestShell(g, true, prepareScript, repo, task)
	// The path and a refusal each come back on a marked line rather than as the whole of
	// stdout: the scripts run in a login shell, and anything a profile prints to stdout
	// would otherwise become the directory the command runs in.
	const (
		workMarker    = "crew-work-path="
		refusalMarker = "crew-refusal="
	)
	work, refusal := "", ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if msg, ok := strings.CutPrefix(line, refusalMarker); ok {
			refusal = msg
		} else if path, ok := strings.CutPrefix(line, workMarker); ok {
			work = path
		}
	}
	if refusal != "" {
		return "", fmt.Errorf("run: %s", refusal)
	}
	if err != nil {
		return "", fmt.Errorf("run: the guest could not clone %s: %w", repo, err)
	}
	if work == "" {
		return "", fmt.Errorf("run: the guest did not report the clone's path in %q", strings.TrimSpace(out))
	}
	return work, nil
}

// publishBranch pushes the task branch and tells the operator what to review.
func publishBranch(g lima.Guest, brokerSocket, repo, task, work, credential string) error {
	branch := "agent/" + task
	out, err := guestShell(g, false, unpublishedScript, work, task)
	if err != nil {
		return fmt.Errorf("run: the guest could not tell what %s holds: %w", work, err)
	}
	if refusal := unpublishedRefusal(branch, work, out); refusal != nil {
		return refusal
	}
	dirty, err := guestShell(g, false, statusScript, work)
	if err != nil {
		return fmt.Errorf("run: the guest could not inspect %s: %w", work, err)
	}
	if strings.TrimSpace(dirty) != "" {
		// Committing is the agent's job, not this tool's: an automatic commit would put
		// whatever a failed build left behind into the branch under a message nobody
		// wrote. Saying so is what keeps the operator from believing the branch holds
		// everything that was in the clone.
		fmt.Fprintf(os.Stderr,
			"crew-sandbox: %s has uncommitted changes; they are not in agent/%s (commit inside the guest to publish them)\n",
			work, task,
		)
	}

	out, err = guestShell(g, false, pendingScript, work, task)
	if err != nil {
		return fmt.Errorf("run: the guest could not read the branch to push: %w", err)
	}
	pending, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return fmt.Errorf("run: the guest's commit count for agent/%s is not a number (%q)", task, strings.TrimSpace(out))
	}
	if pending == 0 {
		fmt.Printf("crew-sandbox: agent/%s holds nothing %s does not already have; nothing to push\n", task, repo)
		return nil
	}
	// The push does not use the token that cloned: that one is an hour old at best, and a
	// run can be longer than that. Each refresh hands back the credential it replaced, so
	// the next replacement can present it.
	credential, err = refreshCredential(g, brokerSocket, task, repo, credential)
	if err != nil {
		return err
	}
	if _, err := guestShell(g, true, pushScript, work, task); err != nil {
		// A refused push gets one more credential and exactly one more attempt: the token
		// it just used was minted seconds before, so the refusal is about that credential,
		// and the commits are on the guest's disk either way.
		credential, err = refreshCredential(g, brokerSocket, task, repo, credential)
		if err != nil {
			return err
		}
		if _, retryErr := guestShell(g, true, pushScript, work, task); retryErr != nil {
			return fmt.Errorf("run: the guest could not push agent/%s to %s: %w", task, repo, retryErr)
		}
	}
	fmt.Printf("crew-sandbox: pushed agent/%s to %s; review it with, in a host clone:\n  gh pr create --head agent/%s\n", task, repo, task)
	return nil
}

// refreshCredential replaces the task's token with one minted now, for the same task and
// the same repository, and hands it to the guest. The token that cloned lives one hour, so
// a longer run would otherwise reach the push with a credential GitHub has already
// expired. It presents the token it is replacing, so the broker hands it a new one only
// for this run's own credential, and revokes the superseded token in the same request.
func refreshCredential(g lima.Guest, brokerSocket, task, repo, supersedes string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	minted, err := broker.Replace(ctx, brokerSocket, task, repo, supersedes)
	if err != nil {
		return "", fmt.Errorf("run: the broker could not issue a credential to publish %s with: %w", repo, err)
	}
	expires, err := tokenExpiry(minted.ExpiresAt)
	if err != nil {
		return "", fmt.Errorf("run: the broker's token to publish with has no usable expiry (%q): %w", minted.ExpiresAt, err)
	}
	if !expires.After(time.Now()) {
		return "", fmt.Errorf("run: the broker issued a token for %s that had already expired at %s, so the push would be refused", repo, minted.ExpiresAt)
	}
	if err := installCredential(g, task, minted.Token); err != nil {
		return "", err
	}
	return minted.Token, nil
}

// tokenExpiry is the expiry the broker reports for a token, as GitHub states it.
func tokenExpiry(expiresAt string) (time.Time, error) {
	return time.Parse(time.RFC3339, expiresAt)
}

// guestShell runs one of this file's scripts in the guest as the agent account, with
// args bound to $1 and up. The scripts are constants and their arguments are
// validated, so nothing is ever assembled by interpolation.
//
// login is for the steps that use the network. The guest's firewall opens the egress
// proxy port and nothing else, and the proxy is exported to login shells only, so a
// clone or a push outside one goes to a closed port.
func guestShell(g lima.Guest, login bool, script string, args ...string) (string, error) {
	flag := "-c"
	if login {
		flag = "-lc"
	}
	argv := append([]string{"bash", flag, script, "crew-sandbox"}, args...)
	return g.Run(argv, "")
}

// credentialHelper answers git's credential protocol from the task token file and
// nothing else: no keychain, no host credential, no helper earlier in git's chain.
const credentialHelper = `#!/bin/sh
case "${1:-}" in
  get)
    token="$(dirname "$0")/token"
    [ -r "$token" ] || exit 0
    printf 'username=x-access-token\npassword=%s\n' "$(cat "$token")"
    ;;
esac
`

// installScript writes one credential file. $1 is the task, which names the guest's
// credential directory, $2 the file name inside it, $3 its mode, and the content
// arrives on stdin. Per task rather than per guest, because two runs share one guest.
const installScript = `set -eu
dir="$HOME/.crew/$1"
umask 077
mkdir -p "$dir"
chmod 0700 "$HOME/.crew" "$dir"
cat >"$dir/$2"
chmod "$3" "$dir/$2"
`

// prepareScript makes the work area a clone on the task's branch. $1 is OWNER/NAME
// and $2 the task id. A refusal it makes on purpose goes back on a marked line, so the
// run can report it as the decision it is rather than as a git failure.
const prepareScript = `set -eu
repo=$1
task=$2
work="$HOME/work/$task"
helper="$HOME/.crew/$task/credential.sh"
branch="agent/$task"
ref="refs/heads/$branch"
origin_ref="refs/remotes/origin/$branch"
refuse() { printf 'crew-refusal=%s\n' "$*"; exit 1; }
mkdir -p "$HOME/work"
exists=0
behind=""
head=""
pushed=""
if [ -d "$work/.git" ]; then
  url=$(git -C "$work" config --get remote.origin.url || true)
  if [ "$url" != "https://github.com/$repo.git" ]; then
    refuse "the clone in $work is of ${url:-no repository}, not $repo: a task id names one work area and one branch, so run $repo with a new task id"
  fi
  pushed=$(git -C "$work" config --local --get crew.pushed || true)
  git -C "$work" -c credential.helper="$helper" fetch --prune --quiet origin
  head=$(git -C "$work" symbolic-ref --quiet HEAD || true)
else
  git -c credential.helper="$helper" clone --quiet "https://github.com/$repo.git" "$work"
fi
# A branch this clone published and origin no longer has was merged and had its head
# branch deleted, or dropped on purpose. Publishing it again would resurrect work origin
# already closed and offer a pull request that cannot open. It is the clone's record of
# the push that answers this, not refs/heads: the agent can rename or delete its branch.
if [ "$pushed" = "$branch" ] &&
   ! git -C "$work" rev-parse --verify --quiet "$origin_ref" >/dev/null; then
  refuse "origin no longer has $branch, so the task's work is already merged or its branch was deleted upstream; run with a new task id to continue, and if you still need what is in the guest's clone at $work, start a new task whose command copies it out and commits it, because the guest holds no credential between runs"
fi
if git -C "$work" rev-parse --verify --quiet "$ref" >/dev/null; then
  exists=1
  # What origin holds now is the starting point: a branch that only moved ahead is
  # taken as it is, and one that also holds commits this clone does not is refused
  # instead of replaced by a push.
  if git -C "$work" rev-parse --verify --quiet "$origin_ref" >/dev/null &&
     ! git -C "$work" merge-base --is-ancestor "$origin_ref" "$ref"; then
    if git -C "$work" merge-base --is-ancestor "$ref" "$origin_ref"; then
      behind=$origin_ref
    else
      refuse "origin has commits on $branch that this clone does not, so publishing it would discard them; run with a new task id, or move $branch on origin first"
    fi
  fi
elif git -C "$work" rev-parse --verify --quiet "$origin_ref" >/dev/null; then
  refuse "origin already has $branch and this clone does not, so creating it here would replace the branch on origin with work that does not contain what was pushed; reuse the guest clone that holds it, or run with a new task id"
fi
# Work the agent has not committed, and commits parked on a detached HEAD, would be
# left behind by the switch or the fast-forward: it is never stashed or thrown away, and
# a detached commit reaches no ref at all once the switch moves HEAD, so it would go
# with the guest on destroy.
if [ "$exists" -eq 1 ] && { [ "$head" != "$ref" ] || [ -n "$behind" ]; }; then
  if [ -z "$head" ] && git -C "$work" rev-parse --verify --quiet HEAD >/dev/null &&
     [ "$(git -C "$work" rev-list --count HEAD --not --remotes=origin "$ref")" -gt 0 ]; then
    refuse "the clone in $work has a detached HEAD at $(git -C "$work" rev-parse --short HEAD) with commits $branch and origin do not have, and switching to $branch would leave them behind; commit them on $branch in the guest, then run the task again"
  fi
  if ! status=$(git -C "$work" status --porcelain); then
    refuse "the guest could not read the state of $work, so the run would not know what switching to $branch would leave behind"
  fi
  if [ -n "$status" ]; then
    refuse "the clone in $work has uncommitted changes ($(printf '%s\n' "$status" | cut -c4- | tr '\n' ' ')) and moving it to $branch would overwrite them; commit or discard them in the guest, then run the task again"
  fi
fi
if [ "$exists" -eq 1 ]; then
  git -C "$work" switch --quiet "$branch"
  if [ -n "$behind" ]; then
    git -C "$work" merge --ff-only --quiet "$behind"
  fi
else
  git -C "$work" switch --quiet --create "$branch"
fi
printf 'crew-work-path=%s\n' "$work"
`

// statusScript lists what the clone holds that no commit does. $1 is the work area.
const statusScript = `git -C "$1" status --porcelain`

// unpublishedScript names the committed work in the clone that neither origin nor
// agent/<task> would carry: HEAD, any other local branch, and the stash, each holding
// commits the task branch does not have and no ref on origin has. A commit origin already
// has is not work the run would drop. $1 is the work area and $2 the task id.
//
// Each finding carries its marker: a stash cannot be committed onto the branch the way
// those commits can, so the run has to tell the two apart to say what to do about them.
//
// Refs are spelled out in full: a short name is disambiguated with a `heads/` prefix when
// a tag shares it, which would turn refs/heads/<name> into refs/heads/heads/<name>.
const unpublishedScript = `set -eu
work=$1
branch="agent/$2"
ref="refs/heads/$branch"
# The task branch may not exist yet: a clone of an empty repository starts on an unborn
# branch, and the agent can delete or rename the branch it was given. A ref that is not
# there excludes nothing, and passing it to --not would abort the count instead.
not=(--remotes=origin)
if git -C "$work" rev-parse --verify --quiet "$ref" >/dev/null; then
  not+=("$ref")
fi
if ! head=$(git -C "$work" symbolic-ref --quiet HEAD); then
  head="detached at $(git -C "$work" rev-parse --short HEAD)"
fi
if [ "$head" != "$ref" ] && git -C "$work" rev-parse --verify --quiet HEAD >/dev/null &&
   [ "$(git -C "$work" rev-list --count HEAD --not "${not[@]}")" -gt 0 ]; then
  printf 'crew-unpublished=HEAD is %s, not %s\n' "${head#refs/heads/}" "$branch"
fi
for other in $(git -C "$work" for-each-ref --format='%(refname)' refs/heads); do
  if [ "$other" = "$ref" ]; then
    continue
  fi
  count=$(git -C "$work" rev-list --count "$other" --not "${not[@]}")
  if [ "$count" -gt 0 ]; then
    printf 'crew-unpublished=%s holds %s commit(s) %s does not have\n' "${other#refs/heads/}" "$count" "$branch"
  fi
done
if git -C "$work" rev-parse --verify --quiet refs/stash >/dev/null 2>&1; then
  printf 'crew-stash\n'
fi
`

// The markers unpublishedScript prints: one for committing work the task branch does not
// have, and one for a stash, which only popping or exporting can keep.
const (
	unpublishedMarker = "crew-unpublished="
	stashMarker       = "crew-stash"
)

// unpublishedRefusal is the run's refusal to publish a clone whose work the task branch
// would leave behind, or nil when there is nothing to name. Only the task branch leaves
// the guest, so work anywhere else would be dropped without a word once the guest is
// destroyed.
func unpublishedRefusal(branch, work, report string) error {
	var unpublished []string
	stashed := false
	for _, line := range strings.Split(report, "\n") {
		line = strings.TrimSpace(line)
		if msg, ok := strings.CutPrefix(line, unpublishedMarker); ok {
			unpublished = append(unpublished, msg)
		} else if line == stashMarker {
			stashed = true
		}
	}
	switch {
	case len(unpublished) > 0 && stashed:
		return fmt.Errorf(
			"run: %s does not hold everything in %s (%s, and a stash); commit the work on %s so it can leave the guest, and re-run the same task to pop the stash before the guest goes away",
			branch, work, strings.Join(unpublished, "; "), branch,
		)
	case len(unpublished) > 0:
		return fmt.Errorf(
			"run: %s does not hold everything in %s (%s); commit the work on %s so it can leave the guest",
			branch, work, strings.Join(unpublished, "; "), branch,
		)
	case stashed:
		return fmt.Errorf(
			"run: %s cannot carry the stash in %s; re-run the same task and pop it in the guest, or export it as a patch before the guest goes away",
			branch, work,
		)
	}
	return nil
}

// pendingScript counts the commits the task branch has that no ref on origin has, and
// nothing when the branch does not exist - an unborn branch has nothing to push, and it
// is also the answer that keeps pushScript from being asked for a ref it cannot resolve.
// $1 is the work area and $2 the task id.
const pendingScript = `set -eu
if ! git -C "$1" rev-parse --verify --quiet "refs/heads/agent/$2" >/dev/null; then
  printf '0\n'
  exit 0
fi
git -C "$1" rev-list --count "refs/heads/agent/$2" --not --remotes=origin
`

// pushScript publishes the task branch. It never forces: the prepare step has already
// made this clone contain what origin's branch holds, so the push is a fast-forward, and
// a branch that moved since then fails here instead of losing the commits it gained.
// The push is also recorded in the clone, because a branch that origin deleted later
// cannot be told from a branch that was never pushed without that memory.
// $1 is the work area and $2 the task id.
const pushScript = `set -eu
git -C "$1" -c credential.helper="$HOME/.crew/$2/credential.sh" \
  push --quiet origin "refs/heads/agent/$2:refs/heads/agent/$2"
git -C "$1" config --local crew.pushed "agent/$2"
`

// forgetScript takes this task's copy of the token, and the helper that reads it, back
// out. Other tasks' directories and the clone are left where they are. $1 is the task id.
const forgetScript = `rm -rf "$HOME/.crew/$1"`
