# Guest-local clone instead of a host mount

Status: implemented for the branch-push path, through the bundle transfer.
`crew-sandbox run --repository OWNER/NAME -- COMMAND` mounts nothing; the host
fetches the repository into a bare scratch repository it owns and sends the guest a
git bundle; the guest clones that bundle, works, and returns a bundle naming only
`refs/heads/agent/<task>`; and the host pushes only that ref from its scratch
repository. No GitHub token and no credential helper is ever written inside the
guest. The patch route (`POST /workspace/<task>/patch`) and anything for
repositories the agent cannot push to are deliberately not built; see "What this
does not cover yet". Retiring `--writable` is a separate decision and is not part
of this change.

## The problem it removes

`--workspace DIR --writable` mounts a host directory into the guest read-write. The
agent can then write into it, and that is host code execution: `.git/hooks/*`,
`.git/config` (`core.fsmonitor`, `core.hooksPath`), a `Makefile`, an `.envrc`, or a
`package.json` script all execute on the operator's machine the next time the
operator runs `git`, `make`, `direnv` or `npm` in that directory. Nothing in the
guest boundary can prevent it, because the code runs outside the boundary.

Read-only mounts are unaffected by this: the guest cannot write, so it cannot plant
anything. That is why the red team's plant-in-workspace test passes today - it is
testing a read-only mount.

## What this design does

The agent never gets a host directory. It gets a clone inside the guest, and changes
leave through the broker, which already holds a repository-scoped token.

```
host                                   guest
------------------------------------   ---------------------------------------
operator                               agent
  | crew-sandbox run --repository         |
  |   OWNER/NAME -- sh -c "..."          |
  | mint a token, fetch OWNER/NAME       |
  |   into a bare scratch repository,    |
  |   revoke the token                   |
  |-------------------------------------->| git bundle of the fetch, on stdin
  |                                       clone the bundle into
  |                                       /home/agent/work/<task>
  |                                       work, commit on agent/<task>
  |<--------------------------------------| git bundle naming only
  |   (over the shell's stdout)          |   refs/heads/agent/<task>
  | check the refs the bundle names,     |
  |   stage that one branch, mint a      |
  |   token, push it, revoke the token   |
  | operator reviews agent/<task>, merges or discards
```

Three ways to bring work out, in order of preference:

1. **A branch pushed to the same repository**, `agent/<task>`, pushed by the host
   from the bundle the guest returned, with a token the broker mints for the
   push. The operator reviews a normal PR. This needs no new credential: the
   broker's tokens are already repository-scoped and already refused the
   default branch. This is the one that is built.
2. **A patch sent to the broker**, `POST /workspace/<task>/patch`, for repositories
   the agent cannot push to. The broker writes it to a host directory the operator
   names at startup - never a directory the guest chose. Not built.
3. **Read-only inspection** of an existing working tree, which is what
   `--workspace` without `--writable` already does, and is safe as it stands.
   Unchanged.

## Why the broker is the right seam

It already exists, already authenticates to GitHub as the App, already scopes a
token to one repository, and already refuses to let a token touch the default
branch. Fetching and pushing a branch are exactly the operations it was built to
authorize, and it keeps the "the guest holds no credential at all" property: both
tokens a run mints - one to fetch, one to push - live and die on the host, inside
the scratch directory, and are revoked where they were minted.

The mint calls are the CLI's, over the broker's Unix socket, as the operator. The
guest never talks to the broker and has no route to its socket - there is no TCP
listener at all - so nothing about repository mode weakens the default-deny egress
rule or the broker's caller authentication. The guest also never reaches GitHub
for this work: an earlier form of this design cloned and pushed from inside the
guest through the egress proxy with a token file and a credential helper, and a
helper on a socket in the guest still hands the token to whoever in the guest
asks it. The bundle removes the token from the guest rather than guarding it
differently, at two accepted costs: the guest cannot fetch or push mid-run (the
bundle is the repository as the host fetched it when the run started), and a
bundle does not carry submodules or Git LFS objects.

The alternative - mounting the host's working tree read-only and letting the agent
copy it in - keeps the review step but drags the entire host tree through the
mount. It also leaks the contents of whatever else the operator has in that
checkout (untracked files, `.env`). A bundle of a host fetch carries only what
GitHub holds.

## Changes by file

| File | Change |
| --- | --- |
| `cmd/crew-sandbox/main.go` | `--repository OWNER/NAME`, `--task NAME` and `--broker-socket PATH` alongside `--workspace`; with `--repository` no host mount is created at all and the command runs in `/home/agent/work/<task>`. `--workspace --writable` keeps working, and keeps printing the host-code-execution warning it now prints. `check` takes `--repository` so the guest phase can assert the repository-mode case. |
| `cmd/crew-sandbox/repository.go` | The mode itself: repository and task validation, the broker preflight, the host fetch into the bare scratch repository and the bundle made from it, the bundle sent in and the clone made from it, the bundle taken back out, the check that it names only `refs/heads/agent/<task>`, the staging and the one host push, and the revokes. It also decides whether the guest must be destroyed before this run's bundle is trusted in it, from the host's record of what the guest holds. |
| `cmd/crew-sandbox/residency.go` | One task at a time and one repository per disk: the guest lock that `run`, `down` and `destroy` take, and the host-side record of which repository the guest holds. SECURITY.md 3.9 owns the invariant. |
| `internal/broker/client.go` | `Repos`, `Mint` and `Revoke`: the allowlist a run checks, the token it fetches with, the token it mints for the push, and the revokes. |
| `internal/broker/broker.mjs` | The token table the fetch and push depend on: one live token per task (a second mint refused, or a replacement only when the request presents the exact token it supersedes - a broker capability repository mode no longer uses, since its two tokens never overlap), an in-flight mint that reserves the task, a lapsed entry treated as absent and kept for the sweep, and a superseded token whose revoke did not confirm kept for `/revoke-all`. An allowlist entry not spelled `OWNER/NAME` is refused at startup. `internal/broker/README.md` owns the mechanism. |
| `internal/lima/lima.go` | `RunInputBytes` and `RunBytes`, so a bundle crosses into the guest on stdin and back out on stdout, byte for byte, never in an argv or a host file. The mount model is unchanged: mounts are already optional and exact-matched, so repository mode simply asks for none, and a guest the host records as holding this repository that still carries one is refused. A guest with no usable host record is destroyed and re-created instead, so it cannot keep the mount either. |
| `internal/lima/lima.yaml` | `git` and `ca-certificates` in the provisioned toolchain, and a guest-wide commit identity so `git commit` works without per-task git identity work. |
| `verify/gates/` | `guest` gains a repository-mode case: no host mount, the work area is the guest's own disk, and the guest has `git`. `broker` gains a real fetch and push of an agent branch with a minted token - the operations the host's scratch fetch and push perform - checked against the ref produced. |
| `README.md`, `SECURITY.md` | The repository-mode workflow and what `down` versus `destroy` does to the clone; the statement that review is where the boundary ends and that an agent's branch is still code. |

## What the operator experiences

```console
$ crew-sandbox run --repository acme/widget -- pi -p "fix the flaky test"
crew-sandbox: task crew-7f3a1c02: cloned acme/widget into /home/agent/work/crew-7f3a1c02 on branch agent/crew-7f3a1c02
...
crew-sandbox: pushed agent/crew-7f3a1c02 to acme/widget; review it with, in a host clone:
  gh pr create --head agent/crew-7f3a1c02
```

The task id is validated (128 characters in total: a letter or digit first, then up to 127
more from `[A-Za-z0-9._-]`, no `..`, not ending in a dot or `.lock`), so it can be used
directly as a ref component and a directory name.

`--task NAME` reuses the work area an earlier run of the same task left behind: the
prepare step fetches the new bundle into the existing clone and switches back to
`agent/<task>`. A task
id names one work area as well as one branch, so a clone that is of a different
repository is refused rather than worked in. Publishing
never replaces commits already on the branch: the prepare step fast-forwards the clone
when origin's `agent/<task>` has moved ahead, so a re-run carries on from what is already
published, and it refuses when origin's branch also holds a commit the clone does not -
someone pushed to it, or the agent rewrote its own history - rather than force-replacing
what is there. The push itself is never forced, and the token still cannot touch the
default branch. A branch this clone published and origin no longer has is not recreated: a
task whose branch was merged and deleted upstream is refused, because publishing it again
would resurrect work origin already closed and offer a pull request that cannot open.
Uncommitted work in the kept clone is never stashed or thrown away: when it is in the way
of switching back to `agent/<task>` or taking what origin pushed, the prepare step refuses
and names the files, so the operator has to commit or discard them in the guest and run
the task again. A detached HEAD holding commits that `agent/<task>` and origin do not have
stops it the same way, because the switch would leave them reachable only from the reflog.

These situations stop the run instead of guessing, because only `agent/<task>` leaves
the guest. If the clone holds commits on another branch, or on a detached HEAD, that
neither `agent/<task>` nor origin already has, the run names where that work is and
refuses to publish. A stash stops it too: it is neither HEAD nor a branch, so nothing
but popping it or exporting it as a patch keeps that work, and the run never does either
on the agent's behalf. Where HEAD happens to sit is not the test: a HEAD whose commit is
already on `agent/<task>` or on origin has nothing to hold back. And if a clone does not
hold `agent/<task>` while origin already does, the prepare step refuses rather than
create the branch from the default branch and replace what was pushed: reuse the clone
that holds it, or run with a new task id. The reverse is refused too: a clone that has
published `agent/<task>` while origin no longer has it is a task whose branch was merged
or deleted upstream, so the prepare step stops and names the branch rather than recreating
it, because pushing again would resurrect work origin already closed. Continue with a new
task id; if that clone still holds anything you need, start a task whose command copies it
out and commits it: work leaves the guest only as a bundle the host stages and pushes.

## Resolved decisions

- **Where does the clone come from?** A bundle the host makes from its own fetch
  of `https://github.com/OWNER/NAME` into a bare scratch repository. The guest
  clones the bundle locally; it never reaches GitHub for this work, and no token
  crosses into it. The cost is that the guest cannot fetch mid-run, and that
  submodules and Git LFS objects are not carried by a bundle.
- **How is a repository authorized?** The broker's allowlist is one `OWNER/NAME` entry
  per line, the same spelling as the clone URL, and both the CLI's preflight and the
  broker compare it exactly. A bare repository name matches nothing, so the broker
  refuses an allowlist written that way at startup and the CLI's refusal names the
  required form. The embedded example is a placeholder to copy, not policy.
- **What happens to the clone at teardown?** `destroy` discards the disk, so the
  clone and anything unpushed go with it. `down` keeps it, so a stopped guest keeps
  uncommitted work; the next run of the same `--task` picks it up. This is stated in
  the README rather than left to be discovered.
- **What happens to the guest between runs?** It survives a repeat run of the same
  repository and is destroyed and re-created when the repository changes or when the host
  has no usable record of which repository it holds (SECURITY.md 3.9), so a clone, a
  background process or a git config one task left cannot meet the next task's
  clone and bundle-out across repositories. The bundle transfer and the destroy
  hold together as a pair: the bundle keeps a credential out of a guest whose disk
  outlives a run, and the destroy keeps another repository's leftover code out of
  this task's clone. Which repository the guest holds is recorded on the host, not by
  the guest, so a task cannot forge it; a guest whose record is missing, unreadable or
  not OWNER/NAME is unknown and is discarded, including one `up --workspace ...
  --writable` made; and a stopped guest that holds another repository is discarded
  without being booted first. A run also holds an exclusive lock
  on the guest while it is resident, so two tasks cannot be resident at once, and a crashed
  run cannot leave the lock held. A repository change costs a create, a boot and a
  provision, measured at about two and a half minutes on one host, including when the guest
  it discards was stopped; a repeat run of the same repository costs nothing.
- **Multi-repository tasks?** Refused, naming the refusal: one token, one repository,
  one branch. A second `--repository` (or a comma-separated list) fails at the CLI
  boundary, before the broker is asked for anything.
- **Is the push forced?** No. A task branch can only move forward: the prepare step
  fast-forwards a clone that is behind, and refuses when origin holds a commit the clone
  does not, so a commit someone else pushed to `agent/<task>` cannot be dropped by the
  run that publishes after them. A re-run after the agent rewrote its own history is
  refused too, and needs a new task id.
- **Does this replace `--writable`?** Not here. `--writable` keeps its current
  behaviour and warning; retiring it is a separate decision.
- **Who commits?** The agent, in the clone. The tool pushes what was committed and
  reports uncommitted changes instead of committing them under a message nobody
  wrote.

## What this does not cover yet

- **The patch route.** Repositories the agent cannot push to have no exit in this
  implementation. Adding `POST /workspace/<task>/patch` needs the operator-configured
  host directory and its own size-cap and allowlist cases, and was left out
  deliberately rather than half-built.
- **Retiring `--writable`.** The dangerous path is still one flag away. That is a
  separate decision.
- **Per-task git identity and per-task broker authorization.** The guest gets a static
  identity so commits work; attributing a branch to a task, and authorizing a caller as a
  task rather than by account (SECURITY.md 3.8), are later phases.

## What this does not fix

An agent can still push a branch containing whatever it likes, and a human still
has to review it. That is the point - the review is the boundary, and the design
makes the review the only way code reaches the host rather than one option among
several. An agent's branch is still code: merging it is a decision to run it.

Two tasks in one repository still share the guest. The stopgap in SECURITY.md 3.9 destroys
the guest when the *repository* changes, not when the task does, because making a repeat run
of a task cheap means keeping its clone and disk. So a background process or a git config
one task leaves can still meet the next task's clone and bundle-out when both work on the
same repository - though with no token in the guest, what it can reach is the work, not a
credential, and the host pushes only the one checked ref. Per-task users are the separate
work that closes the rest; until they land only the cross-repository case is closed.
