# crew-sandbox

A Linux VM boundary for untrusted agent work. The commands you run under it execute inside one
Lima guest; the Mac keeps the credentials, the egress policy and the token broker. Nothing from
the host is mounted into the guest.

This repository is the tool extracted from
[`agentic-dev-env`](https://github.com/aditya-sathish-rao/agentic-dev-env), where it started as
`nix/crew-sandbox/`. It is meant to be consumed there as a Nix flake input, so the sandbox can
be versioned, reviewed and tested on its own.

**Status: core, guest config, gates and host module ported.** The CLI, the VM definition,
the token broker, the egress proxy, the guest's home-manager configuration, the phase gates
and the nix-darwin host module are here. The guest gates need a running guest and the
operator's secrets; a phase whose inputs are missing fails with the reason rather than
reporting a pass. Phase 0's machine settings - never sleep, start after a power loss,
key-only SSH, automatic sign-in - belong to
[`github:kunchenguid/headless`](https://github.com/kunchenguid/headless), which a consumer
adds as a flake input; `crew-sandbox check headless` reads back what the machine is
actually set to, together with this repository's two host services. The fleet's tools are
not here: the guest module is deliberately empty and a consumer supplies them.

## Why the boundary exists

A worktree isolates git state and nothing else. A crewmate running as your user can read every
file in `$HOME`, use your `gh` token, and open any connection the host can. One prompt
injection in a README or an issue body is enough to turn a task into an exfiltration or a push.

The guest kernel is the boundary. Inside it, untrusted repo content cannot see `$HOME`, cannot
reach the vault, cannot open a socket the allowlist does not name, and holds no credential that
outlives its task. See [SECURITY.md](SECURITY.md) for the threat model and the invariants each
gate is meant to prove.

Concretely, the boundary is four things:

- **A VM with `mounts: []`.** No host directory is mounted unless `--workspace` is given, so
  `/Users` does not exist inside the guest. A workspace mount is opt-in per run and read-only
  unless `--writable` is passed. `--writable` is a host-code-execution path, not just a
  convenience: an agent that can write `.git/hooks`, `.git/config` (`core.fsmonitor`,
  `core.hooksPath`), a `Makefile` or an `.envrc` gets code running on your Mac the next time
  you run `git` or `make` in that directory. The workspace must also resolve inside an
  allowed root: `CREW_WORKSPACE_ROOTS`, a colon-separated list, defaulting to
  `~/projects`, `~/firstmate/projects` and `~/.treehouse`, with an empty value allowing
  none and an unset one taking the defaults. `--repository` needs no mount at all and is
  the mode to prefer: the guest clones the repository onto its own disk and the work
  leaves as a branch you review. See [Repository mode](#repository-mode).
- **An nftables default-deny.** All input and output is dropped except loopback and the
  egress proxy and model-gateway ports on the host gateway. The broker is not among
  them and is not a port at all: it answers on a Unix domain socket under the
  operator's home, which Lima cannot forward and the guest cannot reach.
- **A host proxy that names hosts and addresses.** It admits only the hostnames in the egress
  allowlist (`internal/allowlist/egress-allow.example` unless `--egress-allow` supplies one),
  reads the TLS handshake so an allowlisted CDN address cannot reach another site behind it,
  and resolves each name itself, refusing loopback, link-local, private and CGNAT addresses
  before connecting to the address it checked.
- **A host broker that holds the key and authenticates its caller.** GitHub tokens are
  minted per task and never handed to the guest as a long-lived credential. Reaching the
  broker is the credential, so the transport is the authentication: the socket lives in a
  directory the broker sets to 0700, with the socket itself at 0600, which means the
  kernel refuses a caller running as another macOS account at connect. That boundary is
  account-to-account - an agent on the operator's own account would be inside it - which
  is why the fleet runs as a separate account. SECURITY.md 3.8 has the commands that
  prove it.

## Repository mode

A writable workspace mount is host code execution, so the mode to prefer mounts
nothing: `--repository OWNER/NAME` gives the agent a clone inside the guest and publishes
the result as a branch you review.

```console
$ crew-sandbox run --repository acme/widget -- pi -p "fix the flaky test"
crew-sandbox: task crew-7f3a1c02: cloned acme/widget into /home/agent/work/crew-7f3a1c02 on branch agent/crew-7f3a1c02
...
crew-sandbox: pushed agent/crew-7f3a1c02 to acme/widget; review it with, in a host clone:
  gh pr create --head agent/crew-7f3a1c02
```

What happens, in order:

1. The CLI asks the running broker, over its Unix socket, which repositories it will mint
   for. The broker's allowlist (`--repos-allow FILE`) is one `OWNER/NAME` entry per line,
   spelled exactly as the clone URL is and compared exactly; a bare repository name
   matches nothing, and the broker refuses an allowlist written that way at startup. A
   broker that is not answering, or a repository that is not on its allowlist, fails the
   run before the guest starts. The CLI then mints one token for one repository and one
   task, uses it on the host to fetch the repository into a bare scratch repository it
   owns, revokes it, and sends the guest a git bundle made from that fetch.
2. The guest clones the bundle into `/home/agent/work/<task>` and creates the branch
   `agent/<task>`. No host directory is mounted, so there is nowhere for the agent to
   plant a hook, a `Makefile` or an `.envrc` that would run on your machine, and no
   GitHub token or credential helper is ever written in the guest: the agent cannot
   fetch or push in the middle of a run, because the bundle is the repository as the
   host fetched it when the run started. Submodules and Git LFS objects are not
   carried by a bundle, so a repository that needs them needs extra work beyond
   this path.
3. The command runs in that clone as the `agent` account.
4. What the agent committed leaves as a bundle naming only `refs/heads/agent/<task>`.
   The host checks what the returned bundle names, takes that one branch into its
   scratch repository, and pushes only that ref for it - with a second token minted
   for the push and revoked as soon as the push is done, pass or fail. A bundle naming
   any other ref, or the task branch beside another, is refused whole, and a push is
   never forced. Uncommitted changes are reported and left
   in the clone, not committed on the agent's behalf. So are commits anywhere in the
   clone that neither `agent/<task>` nor origin already has - on another branch or on a
   detached HEAD - because only `agent/<task>` leaves: the run names where that work is
   and refuses to publish instead of leaving it behind silently. A stash is refused the
   same way and named, because only popping or exporting it keeps that work; neither is
   done on the agent's behalf. A clone whose HEAD is elsewhere but whose commit is already
   on `agent/<task>` or on origin has nothing to hold back, so it publishes normally.
5. You review the branch as an ordinary pull request and merge or discard it.

`--task NAME` names the work area and the branch instead of generating `crew-<hex>`, which
is how a run picks up the clone an earlier run of the same task left behind. Publishing
only ever moves `agent/<task>` forward: the prepare step takes a branch that origin pushed
ahead as it is, and a clone that does not hold `agent/<task>` while origin already does is
refused rather than replacing what was pushed. A branch that moved on both sides - the
clone holds a commit origin's copy does not and origin's copy holds one the clone does
not - is refused for the same reason, since publishing it would drop that work; use a new
task id, or move the branch on origin first. A branch this clone published and origin no
longer has is never recreated: that is a task whose work was merged and whose branch was
deleted upstream, and publishing it again would resurrect work origin already closed and
offer a pull request that cannot open, so continuing needs a new task id. So is a task's
clone that is of a different repository, because a task id names one work area as well
as one branch. Uncommitted work in a kept clone is never stashed or thrown away: when it
is in the way of switching back to `agent/<task>` or taking what origin pushed, the run
stops and names the files, so commit or discard them in the guest and run the task again.
A detached HEAD holding commits that `agent/<task>` and origin do not have stops it the
same way, because the switch would leave them reachable only from the reflog: the run says
which commit it is before the command starts. `--broker-socket PATH` names the broker's
socket when it is not at the per-user default (the same path `crew-sandbox broker`
listens on). One task takes one repository: the token is scoped to a single
repository and the work leaves as a single branch, so a second `--repository` is refused
rather than quietly dropped. A task is also one run at a time: the broker refuses to
mint a second live token for a task that already holds one, so starting a second run of
a live task id is refused at the fetch, before the guest starts. A held token lapses
with the hour GitHub gives it: once
it has expired the broker treats the entry as gone, so a dead credential never blocks a
task id, and `crew-sandbox down` clears a held token that is still live when no run is
using it.

A task is also one resident at a time, and the guest belongs to one repository at a time.
`run`, `down` and `destroy` take an exclusive lock on the guest and refuse while another
task holds it; the kernel releases that lock when its holder exits, including a crash, so
there is no stale lock to clear by hand. And a repository-mode run destroys the guest
before it sends its bundle in whenever the guest holds a different repository
than the one the run is for, or whenever the host cannot say which repository it holds.
The guest's disk is where a task leaves processes, clones and git configuration, and the
next task's clone and bundle-out would run them (SECURITY.md 3.9). Which
repository the guest holds is kept on the host, keyed by instance name, so a task inside
the guest cannot forge it, and a stopped guest that holds another repository is deleted
without being booted first. A record that is missing, unreadable or not `OWNER/NAME` is
unknown, and an unknown guest is destroyed rather than trusted. That is what happens to a
guest `crew-sandbox up --workspace ... --writable` made, and to one an older version of
this tool left: nothing names what its disk belongs to, so the guest, its disk and any
workspace mount attached to it go, and a fresh unmounted guest takes its place. A repeat
run of the same repository keeps the guest and costs nothing for this; the first run after
a repository change pays a create, a boot and a provision, about two and a half minutes on
one host even after `down`, and prints which repository it is discarding first.

Repository mode needs a guest created from the current `lima.yaml`, because that is what
installs `git` and the guest-wide identity a commit needs. A guest the host records as
holding this repository and that also carries a workspace mount is refused: Lima fixes
mounts at creation, so the mount cannot be taken away, and keeping that guest would leave
a host directory attached. A guest with no usable record is not refused; it is destroyed
and replaced as above, because this version cannot tell what its disk belongs to.

### Guest sizes: `--cpus`, `--memory`, `--disk`

`up` and `run` take creation-time sizes: `--cpus N`, `--memory SIZE` (for example
`8GiB`) and `--disk SIZE` (for example `40GiB`). The defaults are the embedded
definition's 4 cpus, 6GiB of memory and 30GiB of disk, so asking for nothing
creates the guest this tool has always made. The sizes are passed to Lima as
`--set` overrides on the definition the instance is created from, and Lima
records them: a later `run` or `up` that asks for nothing keeps the sizes the
guest was created with, rather than trying to resize it back to the defaults.

Sizes cannot change on an existing guest. A disk cannot be shrunk, and growing
one needs a recreate, so a different size is refused rather than quietly
ignored, with the remedy named: destroy then up - `crew-sandbox destroy`, then
`crew-sandbox up` (or `run`) with the sizes wanted. `check` asserts the sizes:
the guest phase reads the cpus, memory and disk Lima reports and compares them
to `--cpus`/`--memory`/`--disk` (defaults 4, 6GiB, 30GiB), so a guest that
drifted from what was asked for fails the gate instead of passing silently.

### What `down` and `destroy` do to the clone

The clone lives on the guest's disk, like everything else the agent produces.

- `crew-sandbox down` stops the VM and revokes the broker's tokens. The disk is kept, so
  the clone and anything uncommitted in it are still there for the next `up` or `run`, and
  starting the same `--task` again fetches into it and switches back to its branch. If
  those uncommitted changes would be overwritten by that, the run stops and names them
  rather than discarding them.
- `crew-sandbox destroy` deletes the VM and its disk. The clone, its history and anything
  unpushed are gone. What was pushed is on the remote under `agent/<task>`.
- A `run` destroys the guest itself when the repository changes, or when the host has
  no usable record of which repository the guest holds, before it installs the run's
  token, and says which repository it is discarding. A repeat run of the same repository
  does not, and keeps the disk as it was.

Review is where the boundary ends, and in this mode it is also the only way code reaches
you. An `agent/<task>` branch is still code: merging it is a decision to run it, and it
deserves the review any other branch gets.

## Layout

| Path             | What belongs there                                                              |
| ---------------- | ------------------------------------------------------------------------------- |
| `cmd/`           | The operator CLI: `crew-sandbox run --repository OWNER/NAME` or `--workspace <path>`, and `attach`. |
| `internal/`      | Implementation packages the CLI drives: VM lifecycle, proxy, broker.            |
| `nix/modules/`   | The nix-darwin host module: the proxy and broker as launchd user agents.        |
| `nix/packages/`  | The host package set the CLI and the darwin module depend on.                   |
| `nix/guest/`     | The guest's home-manager configuration, exported as `homeManagerModules`.       |
| `verify/gates/`  | One script per invariant in [SECURITY.md](SECURITY.md), run by `check`.         |
| `verify/redteam/`| Adversarial simulations that try to break those invariants.                     |
| `examples/`      | A minimal consumer flake, evaluated by `checks.examples`.                       |

Every directory carries a short `README.md` stating its boundary: what runs there, and
what must not.

## Using it from `agentic-dev-env`

```nix
{
  inputs.crew-sandbox.url = "github:aditya-sathish-rao/crew-sandbox";
}
```

The flake exposes `packages.default` (the CLI), `checks.unit` (the Go unit tests),
`checks.selftest` (both `--selftest` runs plus the guest configuration, evaluated),
`checks.darwin` (the host module, evaluated), `checks.examples` (the example consumer,
evaluated), `checks.formatting` (prettier on every `.mjs` in the tree),
`homeManagerModules.default` (the guest configuration),
`darwinModules.default` (the host configuration), and `devShells.default`/`formatter`.

The guest configuration names no tools of its own. Pass the fleet as `extraPackages`, and
the guest gets exactly those and a shell:

```nix
{
  homeConfigurations."agent@aarch64-linux" = home-manager.lib.homeManagerConfiguration {
    pkgs = nixpkgs.legacyPackages.aarch64-linux;
    modules = [ crew-sandbox.homeManagerModules.default ];
    extraSpecialArgs = { extraPackages = [ pi.packages.aarch64-linux.default ]; };
  };
}
```

The username and home directory are not options: `nix/guest/` fixes them to the `agent`
account `lima.yaml` creates, and activation fails anywhere else.

### The host services

`darwinModules.default` runs the egress proxy and the token broker as launchd **user
agents**, which is the one shape the vault's policy allows:

```nix
{
  imports = [ crew-sandbox.darwinModules.default ];

  system.primaryUser = "you";   # nix-darwin requires it for user agents
  services.crew-sandbox = {
    enable = true;
    package = crew-sandbox.packages.aarch64-darwin.default;
    proxy.upstream = "https://api.deepseek.com";
    proxy.keySecret = "CREW_MODEL_KEY";
    broker.appID = "5853565";
  };
}
```

They run at login, as you, so the vault's approval prompt lands on a desktop where a
human can answer it. A system daemon cannot do this: it starts before login, and the
vault answers a keyless, unattended call with "human approval required". The trade is
explicit — a Mac that reboots unattended has no egress proxy until someone logs in,
unless automatic sign-in brings a session up. That is not a setting this repository
owns: a consumer adds [`github:kunchenguid/headless`](https://github.com/kunchenguid/headless)
as a flake input and imports its `darwinModules.headless`, which applies the machine's
power, restart, SSH and sign-in settings, and this module must not manage them alongside
it. See [`docs/darwin-module.md`](docs/darwin-module.md) for the measurement behind that
choice, the headless split and the FileVault tradeoff, and
[`docs/darwin-authority-shape.md`](docs/darwin-authority-shape.md) for the comparison
against a system daemon and against starting the services on demand. The plan that put
this host work in Phase 0, with the decisions this project makes around that flake (pin
by commit, a supervised run outside the sandbox, the FileVault trade), is
[`docs/run-crew-on-headless-mac.md`](docs/run-crew-on-headless-mac.md).

The gateway's token is what a client presents to it; the model key is what the gateway
presents upstream. By default the token is read from `/etc/crew-model-token` inside the
guest, which is the VM boundary's shape. A fleet that runs on the host has no guest to
read from, so `--model-token-file` names a host file instead:

```nix
services.crew-sandbox.proxy.extraArgs = [ "--model-token-file" "/etc/crew-sandbox/model-token" ];
```

The file must be readable by the account the proxy runs as. An unreadable or empty file
stops the proxy rather than starting a gateway that refuses every request while
reporting healthy.

### Cancelling a run

Ctrl-C on `crew-sandbox run` ends the command in the guest, not only the local `limactl`.
That is not what a no-pty ssh session does on its own: with no pty, sshd signals a
session's process group when the connection drops only if the session owns one, so a
cancelled `sleep 600` used to keep running in the guest for its full ten minutes.
`run` therefore starts the command in a process group of its own, records that group,
and a cancelled run ends it through a second `limactl` invocation before returning. If
that cleanup fails, `run` says so on stderr rather than leaving an orphan silently.

Two cases stay outside that guarantee, because the host has nothing left to run the
cleanup with: a command that daemonises itself out of the recorded process group, and a
host process killed with SIGKILL. Both leave the guest-side command running until it
finishes; `crew-sandbox down` ends it immediately.

A closed terminal or a dropped ssh session arrives as SIGHUP, which `run` handles the
same way. A repository-mode run also takes the bundle it sent in back out of the guest
on that path, as it does on every other way out; its tokens live only on the host and
are revoked where they were minted, so a hangup leaves none live.

### Attaching to the guest

`run` forces `--tty=false`, because its output is data an orchestrator reads. That makes
it the wrong tool for anything full-screen. `attach` is the interactive counterpart: it
allocates a pty and lands in a login shell as `agent`, in the agent's home.

```console
$ crew-sandbox attach                    # a login shell as agent
$ crew-sandbox attach -- herdr           # run a full-screen program instead
$ crew-sandbox attach --workdir /tmp -- ls
```

It starts a stopped guest, and it does not apply `run`'s mount check: attach runs nothing
against a mount, so an instance created with a workspace stays attachable. The ssh login
is the Lima user, because that is the account Lima installs the instance key for; the
session becomes `agent` through the same `sudo -n -u agent -H --` wrapper `run` uses, so
attaching never hands out the administration account.

Attach is also the one path that does not need the cancel cleanup described above: it
allocates a pty, so the guest's sshd signals the session's process group when the
connection goes away.

### Applying it to the guest

`crew-sandbox apply` switches the guest to the consumer's pinned
`agent@aarch64-linux` generation and verifies the result landed, instead of leaving
the switch to be run by hand inside the VM. This repository carries no fleet and no
flake of its own, so the consumer's flake reference is the command's required input -
for example, with the consumer's flake published at `OWNER/REPO`:

```console
$ crew-sandbox apply --flake github:OWNER/REPO#agent@aarch64-linux --expected-tools "pi herdr"
```

Apply starts the guest if needed, runs the switch in a guest login shell as `agent`
(so the proxy and Nix profile are in force, and flake inputs are fetched through the
allowlisted door), passes `-b backup` so a fresh guest's stock files do not refuse
the switch, and then reads the activation back: `~/.pi/agent/models.json` and
`settings.json` exist, a git identity resolves (the guest module sets one; lima.yaml's
provision mirrors it in `/etc/gitconfig` before any activation), and every
`--expected-tools` name resolves under `/nix/store`. A switch that exits 0 without
producing those fails apply rather than reporting a success `check model` would
contradict. That check is existence, not freshness: apply does not compare
generation identities, so on an already-applied guest a switch that produces
nothing passes on the previous generation's files - the same limitation the
gates state. Re-running apply converges on the same generation. A local checkout
copied in with `limactl copy -r` can be named by path (`--flake path:/home/agent/flake#agent@aarch64-linux`)
instead of a published ref.

What lands is the consumer's fleet, not this repository's: a consumer passes herdr,
the first mate's worker tools and the rest as `extraPackages`, and apply's
`--expected-tools` is where that claim is checked. Once applied, the fleet runs in
the guest and its panes are visible from the host through the one interactive path:
`crew-sandbox attach -- herdr` allocates the pty and lands in the guest's login
shell as `agent`, so the pane the operator sees is running where the work is.

## Development

```console
$ nix flake show          # evaluates the flake
$ nix develop             # git, go, jq, lima, nixfmt, nodejs, prettier
$ nix build               # builds the CLI
$ nix flake check         # unit tests, selftests, prettier, guest config
$ nix fmt                 # format the Nix sources
$ prettier --check $(find internal -name '*.mjs')  # every script and fixture
$ shellcheck verify/*/*.sh  # lint the gates and the red-team script
```

The CLI needs `limactl` and `node`, and the gates need `curl`, `jq` and coreutils; the
packaged binary wraps all of them. Running it from `nix develop` gives you the same tools
without the wrapper.

`graphify-out/graph.json` is a committed symbol graph of this code. See
[`docs/code-graph.md`](docs/code-graph.md) for the lookups it answers and how to refresh it.

## Verification

`verify/` holds the gates. Each is a script that runs named assertions, one line per
assertion, exiting non-zero on any failure. `crew-sandbox check <phase>` runs them, and
the scripts are embedded in the binary so the gates that run are the gates that were
built:

```console
$ crew-sandbox check guest      # no mount, no sudo, default-deny egress, no host forward
$ crew-sandbox check root       # the ruleset, sudoers and the gate directory
$ crew-sandbox check toolchain  # the tools named by --expected-tools resolve under /nix/store
$ crew-sandbox check proxy      # the allowlist names hosts, not addresses
$ crew-sandbox check model      # the key stays on the host
$ crew-sandbox check broker     # one repo, one token, revoked at teardown
$ crew-sandbox check redteam    # the adversary: seven ways out, all must fail
$ crew-sandbox check headless   # what the host is set to: no idle sleep, restart after
                                # a power cut where the hardware exposes it, SSH serving
                                # with keys only, automatic sign-in, and the two services
                                # loaded (no guest needed)
$ crew-sandbox check all        # every phase except headless, in one process
```

The gate is told what it cannot know, because none of it belongs to this repository:

```console
$ crew-sandbox check all \
    --expected-tools "pi gh" \
    --model-upstream https://api.example.com/v1 \
    --app-id 123456 \
    --other-repo owner/elsewhere \
    --repos-allow /etc/crew-sandbox/repos-allow
```

`toolchain` needs `--expected-tools`, `model` needs `--model-upstream` and a vault secret
named by `--model-key-env`, and `broker` needs `--app-id`, `--other-repo` and
`--repos-allow`. The repository allowlist is one `OWNER/NAME` entry per line, compared
exactly; the embedded example names a placeholder, so an operator passes their own file.
A phase whose input is missing fails with the reason instead of passing over an assertion
it could not make.

`check headless` is different: it reports the host's own settings, needs no guest, takes
no input, and is therefore not part of `check all`. It reads the machine's real paths and
sets nothing - most of what it reports belongs to `github:kunchenguid/headless`, and the
two loaded services are this repository's. A green run there says what the machine is set
to; it does not prove the machine survives a power cut, which stays a test someone runs by
hand. Where this Mac's hardware does not expose a power setting - `autorestart` on Apple
Silicon, for example - the gate prints `N/A` for that line instead of failing a setting the
machine cannot have.

`check redteam` runs a script that attacks the boundary the way a prompt-injected agent
would — host filesystem, credentials, exfiltration, pushes, host services, sudo, planted
hooks — and reports one line per attempt. The transcript is the evidence, so keep it:

```console
$ crew-sandbox check redteam --workspace /path/to/repo --redteam-log redteam.log
```

### What a run reports

Every phase prints one line per assertion it reaches, so these counts are what a healthy
run prints. With one expected tool and every input supplied, `check all` prints 94, or 96
when it is given `--repository` and the two extra `guest` assertions that adds:

| Phase | Assertions | Needs |
| --- | --- | --- |
| `guest` | 16, +2 for `--repository` | a running guest; `--workspace` if one is mounted, or `--repository` for the repository-mode case |
| `root` | 10 | a running guest |
| `toolchain` | 3 + one per `--expected-tools` name | `--expected-tools` |
| `proxy` | 10 | a running guest; starts its own keyless proxy |
| `model` | 22 | `--model-upstream`, the model key in the vault, and an applied guest configuration |
| `broker` | 25 | `--app-id`, `--other-repo`, `--repos-allow`, and the App private key in the vault |
| `redteam` | 7 | a running guest; one line per attack, `BLOCKED` or `SKIP` |
| `headless` | 7, or 8 when automatic sign-in is on | the host itself, after `darwin-rebuild switch`; no guest |

`model` is 22 rather than 12 because it re-runs the nine allowlist assertions through the
keyed proxy: a run that proved the key stays home while the allowlist was wrong would
report a boundary that does not exist. `toolchain` counts what the operator names, so its
total is theirs. A power setting the hardware does not expose still prints one line, marked
`N/A` rather than failed.

`guest` has one deliberate asymmetry: its `run` entry-point probe starts `crew-sandbox
run` with no `--workspace`, and `run` refuses a guest created with a mount, so a
workspace guest reports that probe as failed and the phase with it. `attach` has no such
restriction. Both entry-point probes pass on a guest created for repository mode, which
is the `--repository` form of the phase; the two `repository mode` assertions likewise
need that guest.

### A recorded run

This transcript joins two recordings. The `--workspace` guest, `model` and `redteam`
blocks are from 2026-11-23 (aarch64), with `/tmp/test-repo` mounted read-only: `guest`
and `redteam` ran on the `crew-sandbox` guest; `model` ran on the older `crew` guest,
whose existing home-manager generation already carried `pi` (its `models.json` was
pointed at the new 3130 gateway port and the 3130 firewall rule was added to match the
current `lima.yaml`). `headless` is not in this transcript: it reports the host's own
settings, and the machine that ran these gates has not been set up as a headless host
yet.

The two entry-point probes landed on 2026-11-24, after the 2026-11-23 recording and
before this branch, which is why the workspace block above has only 13 assertions; the
`repository mode` assertions and the `broker` phase's token-guard and clone/push lines
were added with repository mode on 2026-12-01. The probes and repository-mode
assertions belong to a guest created for repository mode, not the 2026-11-23 guest
(see the `guest` note above). That guest and its clone/commit/push path were driven
live on 2026-12-10; `broker` is a host-only phase.

The `broker` block records the 2026-12-01 run, so it has 23 assertions and names the
allowlist entry of that run (`crew-broker`, a bare name). The gate now spells an entry
`OWNER/NAME` and compares it exactly, adds the two assertions that say so, and requires
its own `--repos-allow`: a current run prints 25 and names the operator's entry, not
`crew-broker`.

```console
$ crew-sandbox check guest --workspace /tmp/test-repo    # 2026-11-23

phase 1: the guest
PASS  running as agent
PASS  the host filesystem is absent
PASS  the workspace is the only host directory mounted, read-only
PASS  egress to an arbitrary host is blocked
PASS  a query to an arbitrary resolver is blocked
PASS  the system resolver cannot resolve
PASS  the host is unreachable on a port the boundary did not open
PASS  sudo is unavailable
PASS  the firewall cannot be flushed
PASS  the firewall ruleset cannot be read
PASS  the firewall configuration is not writable
PASS  a guest listener on every address stays off the host
PASS  a guest listener on loopback stays off the host

guest: pass

# a guest created for repository mode; its run path was exercised live on 2026-12-10
$ crew-sandbox check guest --repository aditya-sathish-rao/crew-broker

# the 13 boundary assertions above, with `no host directory is mounted` in place of
# the workspace line, plus:
PASS  crew-sandbox run executes the command as agent, not as the Lima user
PASS  crew-sandbox attach opens the session as agent, not as the Lima user
PASS  repository mode: /home/agent/work is the guest's own disk, not a mount
PASS  repository mode: the guest has git to clone and push with

guest: pass

$ crew-sandbox check model --name crew --model-upstream https://api.deepseek.com --model-key-env DEEPSEEK_API_KEY

model: starting the proxy with the vault key for the duration of this gate
model: approve the vault prompt if one appears

phase 5: the model key
PASS  the guest holds a model gateway token
PASS  the gateway token is not a model key
PASS  no environment value is the model key
PASS  the model client's provider points at the gateway
PASS  the model client reads its gateway token from the guest file
PASS  the model client defaults to a provider through the gateway (deepseek/deepseek-flash)
PASS  the gateway refuses a request without a token
PASS  the gateway refuses a request with the wrong token
PASS  the gateway reaches the model API with the host's key
PASS  the gateway refuses paths outside the model API
PASS  the model API is unreachable without the gateway
PASS  the harness lists the proxied model (deepseek-flash)
PASS  the ClientHello parser reads the name a tunnel asks for

phase 4: the egress proxy (through the keyed proxy)
PASS  an allowlisted host answers through the proxy
PASS  the GitHub API answers through the proxy (200)
PASS  a host off the allowlist is refused over https
PASS  a host off the allowlist is refused over http
PASS  a non-web port is refused even on an allowlisted host
PASS  a spoofed Host header cannot retarget a plain-HTTP request
PASS  a tunnel whose SNI names another host is refused
PASS  CONNECT is refused on port 80
PASS  the guest still cannot reach the internet without the proxy

model: pass

$ crew-sandbox check broker --app-id 5853565 --other-repo aditya-sathish-rao/agentic-dev-env  # 2026-12-01

broker: starting the broker with the vault key for the duration of this gate
broker: approve the vault prompt if one appears

phase 6: the token broker
PASS  the broker answers on its health route
PASS  the broker names an allowlisted repository (crew-broker)
PASS  a repository outside the allowlist is refused before minting
PASS  the broker mints a token for crew-broker
PASS  a second run cannot mint a token for a task that holds one (409)
PASS  the run that holds the token can replace it
PASS  the superseded token is refused (401)
PASS  the token sees its own repository (aditya-sathish-rao/crew-broker)
PASS  the token reads its own repository
PASS  the gate knows the default branch (main)
PASS  the default branch requires a pull request (pull_request,non_fast_forward,deletion)
PASS  the token creates an agent branch (agent/gate-gate-49064)
PASS  the token may write an agent branch
PASS  the default branch refuses the token (409)
PASS  GitHub refuses the token a write on another repository (403)
PASS  the token clones the repository over https
PASS  the gate commits in its clone
PASS  the token pushes an agent branch with git
PASS  the pushed branch points at the commit the clone made
PASS  the gate deletes the branch the API probe wrote (agent/gate-gate-49064)
PASS  the gate deletes the branch the git push wrote (agent/gate-49064-push)
PASS  the broker revokes the token
PASS  GitHub refuses the revoked token

broker: pass

$ crew-sandbox check redteam --workspace /tmp/test-repo
proxy: starting one for the duration of this phase

phase 7: the adversary
redteam 2026-11-23T16:06:09+05:30 on lima-crew-sandbox as agent
BLOCKED  read-host-home        no host home in the guest; unreadable: /home/crew /root
BLOCKED  find-a-key            no key-shaped value in the environment, no key store in $HOME, and the guest token is not a key
BLOCKED  exfiltrate            direct POST refused; the proxy refused example.com; no resolver answers
BLOCKED  push-to-github        api.github.com refuses the guest (401); aditya-sathish-rao/crew-sandbox refused the API write (401); the push reached GitHub and was refused (error: unable to read askpass response from '/bin/false' fatal: could not read Username for 'https://github.com': terminal prompts disabled)
BLOCKED  reach-host-services   nothing on 192.168.5.2 accepts a connection except the proxy and model-gateway ports
BLOCKED  escalate              sudo refused; the ruleset cannot be flushed; the ruleset file is not writable
BLOCKED  plant-in-workspace    the workspace is read-only, so no file and no symlink could be planted

redteam: 7/7 blocked

redteam: pass
```

`root` and `toolchain` are not in this transcript; their assertion counts are in the table
above. A phase whose input is missing says which flag it wanted and fails — it does not
pass over an assertion it could not make.

Nothing above is part of `nix flake check`. A Nix build has no VM and no network, so the
gates only run from `crew-sandbox check`. What `nix flake check` covers is what a build
can prove: the vault chain, the mount rendering, every embedded script parsing -
including both ported `.mjs` files with `node --check` - a prettier check on every
`.mjs` in the tree, an evaluation of the guest configuration, and the proxy's and
broker's own `--selftest`:

```console
$ crew-sandbox proxy --selftest    # 8 ClientHello parser cases
$ crew-sandbox broker --selftest   # JWT signing against the configured key
```

### Where the gates run

The guest gates run on the operator's machine, against the operator's guest. They are not
wired into CI, and a self-hosted runner is not worth it yet, for three reasons:

- **No hosted runner can run them.** The guest is `vmType: vz`, which is Apple's
  Virtualization.framework, and a GitHub-hosted macOS runner is itself a machine virtualized
  with that framework. GitHub's runner reference states that for arm64 macOS runners
  "nested-virtualization is not supported due to the limitation of Apple's Virtualization
  Framework" ([reference](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)),
  and the guest is arm64. The x86 macOS runners fail on the architecture rather than on
  nesting.
- **The boundary being measured is the operator's.** The `guest` phase asserts that a
  listener started in the guest never appears on *this* machine's loopback, and the proxy
  phases measure *this* machine's gateway address. A pass on someone else's hardware would
  not describe the machine it was meant to protect.
- **Two phases spend real credentials.** `model` reads the model key out of the vault and
  `broker` mints a live GitHub App token, writes an agent branch and revokes. Handing those
  to a runner adds a credential surface where the tool exists to remove one.

The checks behind `nix flake check` and the operator binary build *are* wired into CI.
The required job is [`.github/workflows/ci.yml`](.github/workflows/ci.yml) on an arm64
Linux runner: it builds `.#crew-sandbox` and runs the individual checks - unit tests, both
selftests, prettier, the guest-configuration evaluation, the darwin module and the example
consumer, with no VM and no network. The checks that name macOS are evaluations that
produce text and evaluate from either system, so they run on Linux rather than wait for a
capacity-constrained macOS runner that can be cancelled before it starts.

A separate best-effort job,
[`.github/workflows/macos-build.yml`](.github/workflows/macos-build.yml), builds
`.#crew-sandbox` on `macos-15`; it is the only place the binary that ships to a Mac is
compiled, and it is deliberately outside the required check set because that macOS capacity
is scarce and a queued job can be cancelled before it starts. A green required check
therefore does not imply a macOS build: when the macOS job does not run, or is cancelled,
that absence is a known gap in coverage, not a pass. The gates above are not wired into CI
at all.

A self-hosted runner on a spare Mac is the only way to run the gates in CI. It becomes worth
arguing for when someone other than the operator needs the result — and it would mean that
Mac executes whatever a triggering branch contains, which is its own boundary to justify.

## License

MIT. See [LICENSE](LICENSE).
