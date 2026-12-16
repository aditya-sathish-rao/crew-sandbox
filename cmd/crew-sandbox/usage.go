package main

const usage = `usage: crew-sandbox <command> [flags] [-- args]

  run      start the guest if needed and run a command inside it
  apply    switch the guest to a consumer flake's agent generation and verify it landed
  attach   open an interactive session in the guest as the agent account
  up       create the guest if missing and start it
  down     stop the guest and revoke the broker's tokens
  destroy  delete the guest and its disk
  status   show Lima's view of the guest
  broker   run the token broker in the foreground
  proxy    run the egress proxy in the foreground
  check    run the verification gates

run flags:
  --workspace DIR   host directory to expose to the guest (default: none)
  --writable        expose the workspace read-write; a writable workspace is host code
                    execution (see the note after this list)
  --repository OWNER/NAME
                    mount nothing and clone this repository inside the guest; the work
                    leaves as the branch agent/<task> (see the note after this list)
  --task NAME       task id for the clone directory and the branch (default: generated)
  --broker-socket PATH  socket of the running token broker (default: the per-user
                    config directory's crew-sandbox/broker.sock)
  --name NAME       Lima instance name (default: crew-sandbox)
  --workdir DIR     directory inside the guest to run in
  --cpus N          guest CPUs at creation (default: 4)
  --memory SIZE     guest memory at creation, e.g. 8GiB (default: 6GiB)
  --disk SIZE       guest disk at creation, e.g. 40GiB (default: 30GiB)

apply flags:
  --flake REF       consumer flake reference for the guest configuration, e.g.
                    github:OWNER/REPO#agent@aarch64-linux (required)
  --home-manager REF  home-manager flake providing the switch CLI (default: the
                    release-26.05 pin this repository's flake.nix names)
  --expected-tools LIST  space-separated tools that must resolve under /nix/store
                    after the switch, e.g. "pi herdr"
  --name NAME       Lima instance name (default: crew-sandbox)

attach flags:
  --name NAME       Lima instance name (default: crew-sandbox)
  --workdir DIR     directory inside the guest to start in (default: the agent's home)

proxy flags:
  --model-provider NAME  provider label used in logs (default: model)
  --model-upstream URL   model provider base URL; empty disables the gateway
  --model-key-env NAME   vault secret holding the model key (default: CREW_MODEL_KEY)
  --model-port PORT      model gateway listen port (default: 3130)
  --model-token-file FILE  read the model token from FILE instead of the guest
  --egress-allow FILE    hostname allowlist; empty uses the embedded example

broker flags:
  --repos-allow FILE     repository allowlist, one OWNER/NAME per line; empty uses the
                         embedded example, whose single entry is a placeholder
  --socket PATH          Unix socket to listen on; empty uses the per-user default

check flags:
  --name NAME            Lima instance name (default: crew-sandbox)
  --cpus N               CPUs the guest must report (default: 4)
  --memory SIZE          memory the guest must report (default: 6GiB)
  --disk SIZE            disk the guest must report (default: 30GiB)
  --workspace DIR        the host directory the guest already mounts, if any
  --writable             that mount is read-write rather than read-only
  --repository OWNER/NAME  the guest was set up for repository mode (no host mount)
  --egress-allow FILE    hostname allowlist the proxy gate enforces
  --repos-allow FILE     repository allowlist the broker gate mints against
  --expected-tools LIST  space-separated tools the toolchain gate must find
  --model-upstream URL   model provider base URL the gateway forwards to
  --model-key-env NAME   vault secret holding the model key (default: CREW_MODEL_KEY)
  --app-id ID            GitHub App ID for the broker gate (public config)
  --other-repo OWNER/NAME  another repository the App is installed on, to prove scoping
  --broker-socket PATH   socket the broker gate listens on (default: inside the run's
                         temp directory)
  --redteam-log FILE     keep the adversarial transcript in this file
  --redteam-repos LIST   owner/name repositories the red team tries to push to (default: workspace origin or the project repo)

check phases:
  guest, root, toolchain, proxy, model, broker, redteam, headless, all
  (default: guest)

headless is the host-readiness gate. It reports what the machine it runs on is
set to - never sleep, restart after a power loss where the hardware exposes it,
key-only SSH, automatic sign-in - and whether this repository's two services are
loaded in the login session. Most of those settings belong to
github:kunchenguid/headless; the gate reads them back and changes none of them.
It needs no guest and is not part of all.

The guest sees nothing of the host unless --workspace is given. That is the
boundary: a workspace mount is the one deliberate exception, and it is read-only
unless --writable is passed. Commands run as the unprivileged agent account, never
as the Lima admin account.

--cpus, --memory and --disk are creation-time sizes, on up and run only. A guest
created with them reports them for its whole life, and a later run that asks for
nothing keeps them; asking for a different size on an existing guest is refused,
because sizes are fixed at creation - a disk cannot be shrunk, and growing one
needs a recreate - so the remedy is destroy then up. check asserts the sizes a
guest reports against --cpus/--memory/--disk (and their CREW_CPUS, CREW_MEMORY
and CREW_DISK environment spellings), so a drifted instance fails the gate
instead of passing silently.

attach is the interactive counterpart to run. run forces --tty=false because its
output is data, so it cannot carry a full-screen program; attach allocates a pty
and lands in a login shell as the agent account, in the agent's home. Pass a
command after -- to run it instead of a shell: crew-sandbox attach -- herdr.

A workspace must also be inside an allowed root. The roots are configured with
CREW_WORKSPACE_ROOTS, a colon-separated list of directories; unset means the
defaults ~/projects, ~/firstmate/projects and ~/.treehouse, and an empty value
allows none. Symlinks are resolved before the comparison, for the roots as well as
for the workspace, so a link cannot stand in for a directory outside them.

A workspace is additionally refused if it is, contains, or is inside the home
directory, ~/.ssh, ~/.aws, Lima's instance store, or /. That check is independent of
the roots, so a root configured too widely still cannot expose a credential store.

--writable is a host-code-execution path rather than a convenience: an agent that can
write .git/hooks, .git/config (core.fsmonitor, core.hooksPath), a Makefile or an
.envrc gets code running on the operator's machine the next time git or make runs
there.

--repository is the same job with no mount at all, and it is the mode to prefer. The
host fetches OWNER/NAME into a bare scratch repository it owns, sends the guest a
git bundle, and the guest clones that bundle into /home/agent/work/<task>. The
command runs in the clone as the agent account, and the work leaves as a bundle
naming only refs/heads/agent/<task>. The host checks that bundle, takes the one
branch into its scratch repository, and pushes only that ref, with a token the
broker mints for that repository alone and that is revoked as soon as the push is
done. No GitHub token and no credential helper is ever written inside the guest.
Nothing reaches the host until the operator merges a pull request. It refuses to
start when the broker is unreachable or the repository is not on the broker's
allowlist, and it takes one repository: one repository, one branch. The guest
cannot fetch or push in the middle of a run - the bundle is the repository as the
host fetched it when the run started - and submodules and Git LFS objects are
not carried by a bundle.

A run is the only task in the guest at a time: run, down and destroy take an exclusive lock
on it and refuse while another task is resident. The kernel releases that lock when its
holder exits, including a crash, so there is no stale lock to clear. A repository-mode run
also destroys the guest before it trusts its disk whenever the guest holds a
different repository than the one the run is for, or whenever the host has no usable
record of which repository it holds: a record that is missing, unreadable or not
OWNER/NAME is unknown, and an unknown guest is destroyed rather than trusted, including
one that up --workspace ... --writable created. The guest's disk is where a task leaves
processes, clones and git configuration, and the next task's clone and bundle-out would
run them. A repeat run of the same repository keeps the guest, and the first
run after a repository change pays a create, a boot and a provision.

The model gateway has no hardcoded vendor: it forwards to whatever --model-upstream
names and authenticates with the secret --model-key-env names. It speaks the
OpenAI-compatible surface only - GET /models and POST /chat/completions, with
Authorization: Bearer, over https - so a provider that authenticates differently
needs a change here, not just a flag. With no upstream the gateway is disabled and
egress enforcement still runs.

The model token is what a client presents to the gateway. By default it is read
from /etc/crew-model-token inside the guest, which is the VM boundary's shape.
--model-token-file names a host file instead, for a fleet that runs on the host
with no guest to read from; the file must be readable by the account the proxy
runs as, and an unreadable or empty file stops the proxy rather than starting a
gateway that refuses every request.
`
