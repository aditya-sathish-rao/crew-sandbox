package main

// Repository mode: the run that mounts nothing.
//
// `--workspace DIR --writable` mounts a host directory read-write, and that is host
// code execution: .git/hooks, .git/config with core.hooksPath or core.fsmonitor, a
// Makefile, an .envrc or a package.json script all run on the operator's machine the
// next time they run git, make, direnv or npm in that directory. Nothing inside the
// guest can prevent it, because the code runs outside the boundary.
//
// Repository mode removes the mount instead of guarding it. The host fetches the
// repository into a bare scratch repository it owns and sends the guest a git bundle;
// the agent works and commits in a clone made from that bundle on the guest's own
// disk; the guest returns a bundle naming exactly refs/heads/agent/<task>; and the
// host pushes that one ref, from its scratch repository, with a token the broker
// mints for exactly that repository and this tool revokes as soon as the push is
// done. No GitHub token and no credential helper is ever written inside the guest:
// the guest cannot spend a credential it never held, and a credential helper on a
// socket inside the guest would still hand the token to anyone who asked it. The
// operator reviews an ordinary pull request, so review is the way code reaches the
// host rather than one option among several.
//
// Two costs are accepted. The guest cannot fetch or push in the middle of a run -
// the bundle is the state of the repository as the host fetched it at the start of
// the run - and submodules and Git LFS objects are not carried by a bundle, so a
// repository that needs them needs extra work beyond this path (see SECURITY.md).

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
	// The host fetches the repository into its own bare scratch repository - the
	// token that authorises the fetch lives and dies on the host, inside that
	// scratch directory - and the guest is sent a bundle made from it. The fetch
	// happens before the guest starts, so a repository the host cannot fetch fails
	// here rather than after the agent has done the work.
	scratch, bundleIn, err := fetchScratch(ctx, brokerSocket, repo, task)
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch.dir)

	g, err := f.guest()
	if err != nil {
		return err
	}
	started := false
	// The bundle sent in is this run's to clean up: it runs on every path out,
	// including a Ctrl-C or a hangup in the middle of the command. The tokens are
	// the host's and are revoked inside fetchScratch and publishBundle, where each
	// was minted, so there is no guest copy to forget and nothing to revoke here.
	defer func() {
		if started {
			if _, forgetErr := g.Run([]string{"bash", "-c", forgetScript, "crew-sandbox", task}, ""); forgetErr != nil {
				fmt.Fprintf(os.Stderr, "crew-sandbox: the guest may still hold the bundle sent for %s: %v\n", task, forgetErr)
			}
		}
	}()

	if err := startGuestForRepository(g, repo); err != nil {
		return err
	}
	started = true
	if len(bundleIn) > 0 {
		if err := installBundle(g, task, bundleIn); err != nil {
			return err
		}
	}
	work, err := prepareClone(g, repo, task)
	if err != nil {
		return err
	}
	fmt.Printf("crew-sandbox: task %s: cloned %s into %s on branch agent/%s\n", task, repo, work, task)

	runErr := g.RunIO(ctx, command, work, os.Stdin, os.Stdout, os.Stderr)
	// The branch leaves even when the command failed: partial work is exactly what a
	// reviewer discards, and holding it back would hide it. The command's own exit
	// status still decides the run's.
	pushErr := publishBranch(g, brokerSocket, repo, task, work, scratch)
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
// belongs to this repository before this run's bundle is trusted in it.
//
// The guest is one VM with one disk and one home directory, and it outlives the run.
// That is what makes a repeat run of the same repository cheap, and it is also the
// exposure: state one task leaves behind - a git hook in a leftover clone, the home
// directory's own git config or login profile, a background process that outlived
// its command - is met by the next task's clone and bundle-out. The bundle path
// removes the credential from that meeting (no token is in the guest to steal,
// and the host pushes only the one ref a checked bundle names), but it does not
// remove the meeting: a hook the previous task planted would still run as the
// next task's git operates on its clone. Destroying the guest whenever the
// repository changes is the stopgap that closes the cross-repository case, and
// the bundle path and the disposable guest hold together as a pair: with a token
// in the guest the destroy was load-bearing for the credential, and without one
// it is what keeps another task's leftover code out of this task's clone.
//
// What it does not close is a second task in the same repository, because that guest
// deliberately survives a repeat run. Per-task users are the separate work that
// closes that; SECURITY.md names the gap.
//
// The record of which repository the guest holds is the host's, keyed by instance name
// in the per-user config directory. It is not the guest's, because a task runs as agent
// inside the VM and could otherwise forge the answer and keep the disk it is about to
// hand the next task's bundle to. A record that is missing, unreadable or not a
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
				"run: the guest holds %s and could not be destroyed, so this run would work on its disk and trust the bundle it returns: %w",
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
// about to send its bundle to belongs to this repository, and guessing there is the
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

// installBundle puts the fetched bundle in the guest, under this task's own
// directory. The bundle is repository history the host fetched for this run; it
// carries no credential, and the clone it seeds is made from it by prepareScript.
//
// The bytes arrive on stdin rather than in argv, so a bundle of any size never
// lands in a process list on either side.
func installBundle(g lima.Guest, task string, bundle []byte) error {
	argv := []string{"bash", "-c", installScript, "crew-sandbox", task, "incoming.bundle", "0600"}
	if _, err := g.RunInputBytes(argv, "", bundle); err != nil {
		return fmt.Errorf("run: the guest would not take the bundle: %w", err)
	}
	return nil
}

// scratchRepo is the host's bare copy of the repository for one run. It lives in a
// temporary directory the run removes on the way out, beside the credential helper
// and token file the host's own fetch and push answer git from. Both tokens are
// minted and revoked on the host, inside fetchScratch and publishBundle, and
// neither ever crosses into the guest.
type scratchRepo struct {
	dir  string
	bare string
}

// fetchScratch fetches OWNER/NAME into a new bare scratch repository on the host
// and returns it with a bundle made from it, ready to send into the guest. An
// empty repository has no bundle to make - git refuses an empty one - and answers
// with none: the guest initialises its work area instead.
//
// The fetch token is revoked before this returns, so the only token a run ever
// holds across the agent's work is none at all.
func fetchScratch(ctx context.Context, brokerSocket, repo, task string) (*scratchRepo, []byte, error) {
	dir, err := os.MkdirTemp("", "crew-sandbox-scratch-")
	if err != nil {
		return nil, nil, fmt.Errorf("run: the host scratch directory: %w", err)
	}
	scratch := &scratchRepo{dir: dir, bare: filepath.Join(dir, "scratch.git")}
	fail := func(err error) (*scratchRepo, []byte, error) {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	minted, err := broker.Mint(ctx, brokerSocket, task, repo)
	if err != nil {
		return fail(fmt.Errorf("run: the broker would not mint a token for %s: %w", repo, err))
	}
	// Revoked on every way out, immediately after the mint and exactly as
	// publishBundle does: the write below can fail too, and a token this
	// function minted must not outlive it on any path.
	defer revokeTaskToken(brokerSocket, task)
	if err := writeHostCredential(scratch, minted.Token); err != nil {
		return fail(err)
	}
	if _, err := hostGit(scratch, "", "-c", "credential.helper=", "-c", "credential.helper="+hostHelperPath(scratch), "clone", "--bare", "--quiet", repositoryURL(repo), scratch.bare); err != nil {
		return fail(fmt.Errorf("run: the host could not fetch %s into its scratch repository: %w", repo, err))
	}
	refs, err := hostGit(scratch, scratch.bare, "for-each-ref", "--format=%(refname)", "refs/heads")
	if err != nil {
		return fail(fmt.Errorf("run: the host could not read what it fetched for %s: %w", repo, err))
	}
	if strings.TrimSpace(refs) == "" {
		return scratch, nil, nil
	}
	bundlePath := filepath.Join(dir, "incoming.bundle")
	if _, err := hostGit(scratch, scratch.bare, "bundle", "create", bundlePath, "--all"); err != nil {
		return fail(fmt.Errorf("run: the host could not bundle %s for the guest: %w", repo, err))
	}
	bundle, err := os.ReadFile(bundlePath)
	if err != nil {
		return fail(fmt.Errorf("run: the bundle made for the guest: %w", err))
	}
	return scratch, bundle, nil
}

func hostHelperPath(scratch *scratchRepo) string {
	return filepath.Join(scratch.dir, "credential.sh")
}

// writeHostCredential puts this run's token and the helper that answers git from
// it in the scratch directory, on the host only. The helper is a separate file
// rather than an inline `-c` value, so the token never lands in an argv, in
// `ps`, or in the scratch repository's config.
func writeHostCredential(scratch *scratchRepo, token string) error {
	for _, file := range []struct {
		name    string
		content string
		mode    os.FileMode
	}{
		{"credential.sh", hostCredentialHelper, 0o700},
		{"token", token, 0o600},
	} {
		if err := os.WriteFile(filepath.Join(scratch.dir, file.name), []byte(file.content), file.mode); err != nil {
			return fmt.Errorf("run: the host credential file %s: %w", file.name, err)
		}
	}
	return nil
}

// revokeTaskToken gives up task's token with a fresh context and deadline, so a
// cancelled run still finishes the revoke. It reports a failure on stderr: the
// token expires on its own within the hour, and the caller has already produced
// its result, so the exit status belongs to the work rather than to the cleanup.
func revokeTaskToken(brokerSocket, task string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := broker.Revoke(ctx, brokerSocket, task); err != nil {
		fmt.Fprintf(os.Stderr, "crew-sandbox: the broker did not revoke the token for %s: %v\n", task, err)
	}
}

func repositoryURL(repo string) string {
	return "https://github.com/" + repo + ".git"
}

// hostGit runs one git command for the host's scratch repository. dir, when
// given, is the repository to run it in. The credential helper is the caller's
// to pass, explicitly, on the commands that reach the network - a fetch from a
// local bundle needs none and must not offer one. Prompts are off: there is no
// credential to ask for interactively, and a prompt would hang a run that has
// none.
func hostGit(scratch *scratchRepo, dir string, args ...string) (string, error) {
	argv := args
	if dir != "" {
		argv = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", argv...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// hostGitBare runs git in a bare repository outside a scratchRepo - a test's
// origin, where there is no credential helper to offer and none is needed.
func hostGitIn(dir string, args ...string) (string, error) {
	argv := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", argv...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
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

// stageBundle checks a bundle the guest returned before anything is pushed from
// it, and fetches its one branch into bare under a staging ref. The bundle must
// name exactly refs/heads/agent/<task> - a bundle naming any other ref, or any
// ref besides, is refused whole, because the host pushes only that one branch
// and a bundle carrying more would be a way to smuggle other refs past the
// check. It also refuses a task branch that does not contain what bare already
// has for it, which is the non-fast-forward the push would otherwise have to
// refuse - or, worse, force. bare is the host's own copy, fetched at the start
// of the run. It returns the sha the bundle names for the task branch.
func stageBundle(bare, task string, bundle []byte) (string, error) {
	branch := "refs/heads/agent/" + task
	if len(bundle) == 0 {
		return "", fmt.Errorf("run: the guest returned an empty bundle for %s, so there is nothing to check or push", branch)
	}
	tmp, err := os.CreateTemp("", "crew-sandbox-outgoing-")
	if err != nil {
		return "", fmt.Errorf("run: the bundle the guest returned: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(bundle); err != nil {
		tmp.Close()
		return "", fmt.Errorf("run: the bundle the guest returned: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("run: the bundle the guest returned: %w", err)
	}
	heads, err := hostGitIn(bare, "bundle", "list-heads", tmp.Name())
	if err != nil {
		return "", fmt.Errorf("run: the bundle the guest returned for %s is not a bundle git can read: %w", branch, err)
	}
	var refs []string
	sha := ""
	for _, line := range strings.Split(strings.TrimSpace(heads), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		refs = append(refs, fields[1])
		if fields[1] == branch {
			sha = fields[0]
		}
	}
	if len(refs) != 1 || refs[0] != branch {
		return "", fmt.Errorf("run: the bundle the guest returned names [%s], and this tool pushes only %s; refusing to push anything else", strings.Join(refs, ", "), branch)
	}
	staging := "refs/crew/incoming/" + task
	if _, err := hostGitIn(bare, "fetch", "--quiet", tmp.Name(), "+"+branch+":"+staging); err != nil {
		return "", fmt.Errorf("run: the host could not take %s from the guest's bundle into its scratch repository: %w", branch, err)
	}
	if _, err := hostGitIn(bare, "rev-parse", "--verify", "--quiet", branch); err == nil {
		if _, err := hostGitIn(bare, "merge-base", "--is-ancestor", branch, staging); err != nil {
			return "", fmt.Errorf("run: %s in the guest's bundle does not contain %s as the host fetched it, so publishing it would discard commits; refusing to push", staging, branch)
		}
	}
	return sha, nil
}

// publishBundle pushes the one branch a guest bundle was staged for, from the
// host's scratch repository, with a token minted now and revoked as soon as the
// push is done - pass or fail. The push names the staging ref on the left of the
// refspec and refs/heads/agent/<task> on the right, and nothing else: it is the
// only push this tool makes, and it never forces. A push upstream refuses - a
// branch that moved since the host fetched - fails here rather than being
// retried into a force.
func publishBundle(brokerSocket, repo, task string, scratch *scratchRepo, bundle []byte) (string, error) {
	branch := "agent/" + task
	sha, err := stageBundle(scratch.bare, task, bundle)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	minted, err := broker.Mint(ctx, brokerSocket, task, repo)
	if err != nil {
		return "", fmt.Errorf("run: the broker could not issue a credential to publish %s with: %w", repo, err)
	}
	defer revokeTaskToken(brokerSocket, task)
	expires, err := time.Parse(time.RFC3339, minted.ExpiresAt)
	if err != nil {
		return "", fmt.Errorf("run: the broker's token to publish with has no usable expiry (%q): %w", minted.ExpiresAt, err)
	}
	if !expires.After(time.Now()) {
		return "", fmt.Errorf("run: the broker issued a token for %s that had already expired at %s, so the push would be refused", repo, minted.ExpiresAt)
	}
	if err := writeHostCredential(scratch, minted.Token); err != nil {
		return "", err
	}
	staging := "refs/crew/incoming/" + task
	refspec := staging + ":refs/heads/" + branch
	if _, err := hostGit(scratch, scratch.bare, "-c", "credential.helper=", "-c", "credential.helper="+hostHelperPath(scratch), "push", "--quiet", "origin", refspec); err != nil {
		return "", fmt.Errorf("run: the host could not push %s to %s: %w", branch, repo, err)
	}
	return sha, nil
}

// publishBranch takes the task branch out of the guest as a bundle and pushes it
// from the host, then tells the operator what to review.
func publishBranch(g lima.Guest, brokerSocket, repo, task, work string, scratch *scratchRepo) error {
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
	// The branch leaves as a bundle the guest writes to its stdout, naming only
	// the task branch. The bundle is bytes the host checks before it pushes
	// anything (stageBundle), so a guest that bundles some other ref - or more
	// than one - gets the whole bundle refused rather than a filtered push.
	argv := []string{"bash", "-c", bundleOutScript, "crew-sandbox", work, task}
	bundle, err := g.RunBytes(argv, "")
	if err != nil {
		return fmt.Errorf("run: the guest could not bundle %s: %w", branch, err)
	}
	sha, err := publishBundle(brokerSocket, repo, task, scratch, bundle)
	if err != nil {
		return err
	}
	// The push is done; recording it in the clone is what lets a later run tell a
	// branch origin deleted after a merge from one that was never pushed. A
	// failure to record does not unpush anything, so it warns rather than failing
	// a run whose branch is already published.
	if _, err := guestShell(g, false, recordPushedScript, work, task, sha); err != nil {
		fmt.Fprintf(os.Stderr, "crew-sandbox: pushed %s, but the guest clone could not record the push: %v\n", branch, err)
	}
	fmt.Printf("crew-sandbox: pushed %s to %s; review it with, in a host clone:\n  gh pr create --head %s\n", branch, repo, branch)
	return nil
}

// guestShell runs one of this file's scripts in the guest as the agent account, with
// args bound to $1 and up. The scripts are constants and their arguments are
// validated, so nothing is ever assembled by interpolation.
//
// No step here needs the network any more - the bundle in and the bundle out are
// local files, carried over the limactl shell's stdin and stdout - so login is
// kept only so a guest step that one day does reach a network gets the proxy
// variables a login shell exports. The bundle out is deliberately not a login
// shell: a profile that prints to stdout would become bytes in the bundle.
func guestShell(g lima.Guest, login bool, script string, args ...string) (string, error) {
	flag := "-c"
	if login {
		flag = "-lc"
	}
	argv := append([]string{"bash", flag, script, "crew-sandbox"}, args...)
	return g.Run(argv, "")
}

// hostCredentialHelper answers git's credential protocol from the host scratch
// directory's token file and nothing else: no keychain, no host credential, no
// helper earlier in git's chain. It lives on the host, in the scratch directory
// the run removes; no copy of it is ever sent into the guest.
const hostCredentialHelper = `#!/bin/sh
case "${1:-}" in
  get)
    token="$(dirname "$0")/token"
    [ -r "$token" ] || exit 0
    printf 'username=x-access-token\npassword=%s\n' "$(cat "$token")"
    ;;
esac
`

// installScript writes one file into the guest. $1 is the task, which names the
// guest's per-task directory, $2 the file name inside it, $3 its mode, and the
// content arrives on stdin. Per task rather than per guest, because two runs
// share one guest.
const installScript = `set -eu
dir="$HOME/.crew/$1"
umask 077
mkdir -p "$dir"
chmod 0700 "$HOME/.crew" "$dir"
cat >"$dir/$2"
chmod "$3" "$dir/$2"
`

// prepareScript makes the work area a clone on the task's branch, from the bundle
// the host sent in - never from the network, and never with a credential. $1 is
// OWNER/NAME, $2 the task id, and the bundle is the file installBundle wrote at
// $HOME/.crew/$2/incoming.bundle; when the host fetched an empty repository there
// is no bundle, and a fresh work area is initialised instead. A refusal it makes
// on purpose goes back on a marked line, so the run can report it as the decision
// it is rather than as a git failure.
//
// A reused clone fetches the bundle into its remote-tracking refs, with pruning,
// so the checks below read origin as the host fetched it at the start of this
// run. The clone records which repository it is of in its own config
// (crew.repository): a task id names one work area, so a clone of another
// repository under this task id is refused rather than fetched over. A clone
// made by the pre-bundle tool has no crew.repository, only an https remote
// URL; exactly that URL for this repository is accepted as its record and
// migrated in place, so a kept guest upgrades on its first bundle run.
const prepareScript = `set -eu
repo=$1
task=$2
work="$HOME/work/$task"
bundle="$HOME/.crew/$task/incoming.bundle"
[ -s "$bundle" ] || bundle=""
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
  recorded=$(git -C "$work" config --local --get crew.repository || true)
  legacy_url=""
  if [ -z "$recorded" ]; then
    # A clone the pre-bundle tool made has no crew.repository: it cloned over
    # https with a token in the guest. Its remote URL is the only record it
    # carries, so accept exactly the URL for this repository as that record
    # and migrate the clone by writing crew.repository now - a one-time
    # upgrade, not a silent refusal on the first bundle run of a kept guest.
    legacy_url=$(git -C "$work" config --get remote.origin.url || true)
    if [ "$legacy_url" = "https://github.com/$repo.git" ]; then
      recorded=$repo
      git -C "$work" config --local crew.repository "$repo"
    fi
  fi
  if [ "$recorded" != "$repo" ]; then
    refuse "the clone in $work is of ${recorded:-${legacy_url:-no repository}}, not $repo: a task id names one work area and one branch, so run $repo with a new task id"
  fi
  pushed=$(git -C "$work" config --local --get crew.pushed || true)
  if [ -n "$bundle" ]; then
    git -C "$work" fetch --prune --quiet "$bundle" "+refs/heads/*:refs/remotes/origin/*"
  fi
  head=$(git -C "$work" symbolic-ref --quiet HEAD || true)
else
  if [ -n "$bundle" ]; then
    git clone --quiet "$bundle" "$work"
  else
    git init --quiet "$work"
  fi
  git -C "$work" config --local crew.repository "$repo"
fi
# A branch this clone published and origin no longer has was merged and had its head
# branch deleted, or dropped on purpose. Publishing it again would resurrect work origin
# already closed and offer a pull request that cannot open. It is the clone's record of
# the push that answers this, not refs/heads: the agent can rename or delete its branch.
if [ "$pushed" = "$branch" ] &&
   ! git -C "$work" rev-parse --verify --quiet "$origin_ref" >/dev/null; then
  refuse "origin no longer has $branch, so the task's work is already merged or its branch was deleted upstream; run with a new task id to continue, and if you still need what is in the guest's clone at $work, start a new task whose command copies it out and commits it: work leaves the guest only as a bundle the host stages and pushes"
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
// is also the answer that keeps bundleOutScript from being asked for a ref it cannot
// resolve.
// $1 is the work area and $2 the task id.
const pendingScript = `set -eu
if ! git -C "$1" rev-parse --verify --quiet "refs/heads/agent/$2" >/dev/null; then
  printf '0\n'
  exit 0
fi
git -C "$1" rev-list --count "refs/heads/agent/$2" --not --remotes=origin
`

// bundleOutScript writes a bundle naming only the task branch to stdout. $1 is
// the work area and $2 the task id. The host checks what the bundle names before
// it pushes anything from it (stageBundle), so this script naming one ref is the
// guest's half of a boundary the host enforces on its side.
const bundleOutScript = `set -eu
git -C "$1" bundle create - "refs/heads/agent/$2"
`

// recordPushedScript records, in the clone, that the host pushed the task branch
// at $3. A branch that origin deleted later cannot be told from a branch that
// was never pushed without that memory. $1 is the work area, $2 the task id and
// $3 the pushed sha, which the host read out of the returned bundle.
const recordPushedScript = `set -eu
git -C "$1" config --local crew.pushed "agent/$2"
git -C "$1" update-ref "refs/remotes/origin/agent/$2" "$3"
`

// forgetScript takes this task's bundle directory back out. Other tasks'
// directories and the clone are left where they are. $1 is the task id.
const forgetScript = `rm -rf "$HOME/.crew/$1"`
