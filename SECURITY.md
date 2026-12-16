# Threat Model & Security Architecture

This describes the system as it is built, not as it was originally sketched. The
boundary is a Linux VM, not a container: there is no bind mount by default, no
capability set to drop, and no read-only root filesystem to configure. Those
controls belong to a container runtime and do not exist here. What exists is a
guest kernel, a default-deny firewall, and two host services that hold the only
credentials.

## 1. Protected assets

- **Long-lived credentials.** The GitHub App private key and the model API key.
  They live in Atomic Vault on the host and are read only by the broker and the
  proxy. The guest never receives either.
- **The host filesystem.** Everything outside the guest's own disk: `$HOME`,
  `~/.ssh`, browser profiles, other repositories. The guest has no mount to it.
- **Host network services and the LAN.** The guest's only route out is the proxy
  port on the host gateway.
- **The host's own loopback.** A listener inside the guest must not become a
  listener on the host. Lima's port forwarding is disabled for this reason.

## 2. Threat actors and entry points

- **Indirect prompt injection.** Untrusted repository content — a README, an issue
  body, a dependency's install script — that instructs the agent to exfiltrate or
  to reach a host it should not. This is the primary threat: the agent is assumed
  to be fully compromised by the content it reads.
- **A compromised agent process.** Once injected, the agent runs as the guest's
  `agent` user and will try to read credentials, reach the network, escalate to
  root, or reach the host.
- **The operator's own mistakes.** A widened allowlist, a broker socket directory
  that has drifted wide open, a workspace mounted writable. These are in scope
  because they are the realistic way the boundary degrades.
- **Another account on the host.** A process running as a different macOS account is
  outside the guest but still on the machine. It is the caller 3.8 exists to refuse.

Out of scope: a compromised host kernel or hypervisor, a malicious Lima release,
and an attacker who already has the operator's host account - which is why 3.8 says
plainly what a process under that account can still do.

## 3. Trust boundaries and enforced invariants

### 3.1 The guest kernel is the boundary

The guest is a Lima VM (`vmType: vz`, 4 CPU, 6 GiB, 30 GiB disk) running an Ubuntu
LTS image pinned by digest. A rebuild runs the bytes the definition names. The
guest's disk is the only place untrusted code runs.

### 3.2 Nothing from the host is mounted

`mounts: []` in the embedded definition. The guest has no virtiofs or 9p mount unless
`--workspace` is given, so `/Users` does not exist inside it and there is no host
directory with host permissions reachable from the guest.

A workspace mount is the one deliberate exception and it is opt-in per run:
`crew-sandbox run --workspace DIR`. It is **read-only unless `--writable` is
passed**, and it is applied only when the VM is created. Lima fixes mounts at
creation time, so asking for a workspace on an existing VM is refused rather than
silently ignored — running the command without the workspace would be a quiet lie
about what the guest can see.

Which directories may be a workspace is an allowlist, not a denylist: the workspace
must resolve to a path inside one of `CREW_WORKSPACE_ROOTS`. A home holds more
credential-bearing directories than a denylist can enumerate — `~/.config` with
`gh`'s credentials, `~/Library`, `~/.kube`, `~/.gnupg` — so the default is the code
roots (`~/projects`, `~/firstmate/projects`, `~/.treehouse`), an unset variable takes
those defaults, and an empty one allows nothing. Symlinks are resolved for the roots
and for the workspace before the comparison. The denylist for `/`, the home
directory, `~/.ssh`, `~/.aws` and Lima's store remains as an independent second
check, so a root configured too widely still cannot expose a credential store.

`crew-sandbox run --repository OWNER/NAME` is the same job with no mount at all, and
it is the mode to prefer. The guest clones the repository onto its own disk, the agent
works and commits there, and the work leaves as `refs/heads/agent/<task>` pushed with a
token the broker mints for that repository alone. Nothing reaches the host until the
operator merges a pull request.

That is also where the boundary ends. An agent's branch is still code: the review is the
only thing between the agent and the operator's machine in this mode, so merging is a
decision to run it and is worth the same scrutiny as any other branch. The mount is
gone, not the need to read the diff.

### 3.3 Egress is default-deny, with two named doors

The guest's nftables ruleset drops all input and output except loopback and
established connections. The only outbound rules are the egress proxy and the model
gateway on the host gateway:

```
ip daddr $gw tcp dport 3128 accept
ip daddr $gw tcp dport 3130 accept
```

The broker is not reachable from the guest, and since it moved off TCP it is not a
port at all: it listens on a Unix domain socket under the operator's home (3.8). There
is no host TCP listener for the firewall to admit or deny, and Lima forwards TCP only,
so the guest has no route to it even if the ruleset were wrong. The guest's firewall
configuration is root-owned and not writable by `agent`.

`3129` no longer appears anywhere as a listener. The port the broker used to answer
on is gone, not filtered.

### 3.4 The proxy is the only way out, and it names hosts

The host-side proxy is a CONNECT proxy on 127.0.0.1:3128. It admits only the
hostnames in the egress allowlist — `internal/allowlist/egress-allow.example` unless
`--egress-allow` supplies one — and only on ports 443 and 80. Four properties make the
allowlist mean what it says, and bound what a client can hold while using it:

- **Plain HTTP:** the guest's `Host` header is discarded and set from the
  destination, so a request cannot be retargeted to another site on the same CDN
  address.
- **Addresses, not just names:** the proxy resolves an allowlisted name itself and
  refuses the tunnel or request if any answer is loopback, link-local (including the
  cloud metadata address), private, CGNAT or multicast, then connects to one of the
  addresses it checked rather than to the name. A name that resolved somewhere
  harmless and is re-pointed before the connect therefore cannot reach the host - the
  connect never asks the resolver a second time. The check is `net.BlockList` over
  parsed addresses rather than a string prefix test, so every spelling of a blocked
  destination is refused: the IPv4-mapped forms (`::ffff:127.0.0.1`, `::ffff:7f00:1`),
  the fully written-out form (`0:0:0:0:0:0:0:1`), and the transition prefixes that
  carry an IPv4 address inside them (NAT64's `64:ff9b::/96` and `64:ff9b:1::/48`,
  6to4's `2002::/16`, Teredo's `2001::/32`). A string the address library cannot
  parse is refused rather than admitted. The benchmarking range 198.18.0.0/15 is
  refused too:
  it is not a public destination and no allowlisted host resolves into it in a correct
  setup, while policy routing or a VPN's fake-IP DNS plane can point it at something
  real. The checked addresses are then tried in resolver order until one connects, so
  an IPv6-first answer on a host with no IPv6 route falls back to the next checked
  answer instead of failing the tunnel - every answer still has to pass the check
  before any of them is tried. The model gateway's upstream is exempt on purpose:
  it is operator configuration, and a model server on the operator's own loopback is a
  legitimate upstream.
- **Bounded per connection:** the guest is untrusted, so what it can hold is bounded
  even when every destination it names is allowed. The egress listener receives a
  client's request headers within 10 seconds of accepting the connection, and reads
  the ClientHello within 10 seconds of writing `200 Connection Established`; an
  established tunnel that moves no byte in either direction for 5 minutes is closed;
  and at most 256 connections may be open on the egress listener at once, with the
  rest refused as they are accepted. Each refusal is logged like every other decision
  (`header-timeout no-request`, `handshake-timeout`, `idle-timeout`,
  `connections 256 reached`). Without these, a guest could open a CONNECT tunnel and
  send nothing, or open thousands, and hold host sockets and descriptors for as long
  as it liked - and because the proxy is the guest's only way out, that is a denial of
  service for every command in the VM. The three limits are flags
  (`--handshake-timeout-ms`, `--idle-timeout-ms`, `--max-connections`) so an operator
  can tune them and a test can exercise them; the values above are the shipped
  defaults. The model gateway is bounded separately, below.
- **TLS:** the proxy reads the ClientHello and refuses the tunnel unless the SNI
  name is exactly the name that was allowed. A CONNECT proxy cannot see inside
  TLS, so without this check an allowlisted CDN address would reach any site
  behind that CDN. A malformed handshake costs one tunnel, not the process.
  A ClientHello that carries the `encrypted_client_hello` extension is refused
  outright: its outer SNI is a front for a name inside the encrypted payload, so
  the name the proxy checked would say nothing about where the client is going.
  This is what makes the allowlist mean something, but it is not a guarantee about
  what the client says inside the tunnel: a CDN that routes on the `Host` header
  rather than the SNI still allows domain fronting under an allowed name, and a
  client that skips certificate validation can talk to whatever answers on the
  allowlisted address. Both limits are stated below.

The model gateway is a separate listener on 127.0.0.1:3130, not a route on the
CONNECT proxy. It holds the model key and replaces the `Authorization` header, so the
guest's model client reaches the provider without ever holding the key. The listener
is not opened unless the key, the guest's token and an upstream are all configured.
Keeping it off the proxy's socket means a bug in either route cannot expose the
other, and the guest firewall names both ports explicitly. The gateway is bounded
because the guest's token is world-readable by design and so cannot be what limits
abuse: a request body is capped at 32 MiB, counted while it streams so a chunked body
is not exempt, and the token is limited to 120 requests a minute. A client that routes the
gateway through the proxy is still refused, which is why every login shell sets
`no_proxy=host.lima.internal`.

The gateway treats the provider as a setting rather than a constant: the upstream URL
and the secret name are configuration, so no vendor is hardcoded and switching
provider is a flag, not a code change. It speaks one surface, though - `GET /models`
and `POST /chat/completions`, authenticated with `Authorization: Bearer`, over https -
so it fronts OpenAI-compatible providers. A provider that authenticates with a
different header (`x-api-key`) or serves different routes needs a change here, not
just a flag. With no upstream configured the gateway is disabled and the vault is not
consulted.

### 3.5 Credentials are brokered, never handed over

The broker mints GitHub App installation tokens scoped to one repository and one
task. Tokens are memory-only: a restart strands them. `crew-sandbox down` stops the
guest first and then asks the broker to revoke every token it remembers, even when
the stop fails; a broker that is not running has none to revoke. The private key
stays in the vault and is passed to the broker's child process through its
environment, never argv. The model key stays in the proxy. The guest's own model
token is a random value generated at first boot and stored `root:root 0644`, so
every process in the guest can read it by design: the model client runs as `agent`.
It authenticates the guest to the host gateway and is not a credential to anything
else. Destroying and recreating the VM writes a new one; `up` on an existing VM does
not rotate it.

Repository mode's GitHub tokens never enter the guest at all. `run --repository`
mints a token host-side over the broker's Unix socket (3.8), uses it only to fetch
the repository into a bare scratch repository on the host, and revokes it; the guest
is sent a git bundle made from that fetch and clones it locally. When the command
finishes, the guest returns a bundle naming only `refs/heads/agent/<task>`; the host
checks what the bundle names, takes that one branch into its scratch repository,
and pushes only that ref, with a second token minted for the push and revoked as
soon as the push is done. No token and no credential helper is ever written inside
the guest - an earlier design put the token there behind a helper on a socket, and
that still handed the token to anyone in the guest who asked the helper. The guest
never reaches the broker, whose only transport is the host's Unix socket and which
has no TCP listener at all. The broker still refuses a second live token for a task:
a second run of the same `--task` is refused instead of taking a live run's token,
and `--task` names a work area, not a lock a second run can quietly take over. A
revoke that GitHub does not confirm leaves the token in the broker's table, so
`crew-sandbox down` sweeps it too instead of leaving it live until it expires. A held
entry is not kept past its credential: once a task's token has reached the
`expires_at` GitHub returned, the broker treats the entry as absent, so an expired
credential cannot keep a task id blocked, and `crew-sandbox down` is how an operator
clears a held token that has not expired. Each token lives one hour, and because both
of a run's tokens are minted and revoked on the host around work measured in
seconds, a run of any length has no guest credential to expire.

Two costs of the bundle path are accepted. The guest cannot fetch or push in the
middle of a run: the bundle is the repository as the host fetched it at the start
of the run, so upstream movement during a long run is seen at the push, which
refuses rather than forcing. And a git bundle does not carry submodules or Git LFS
objects, so a repository that needs either needs extra work beyond this path.

### 3.6 Privilege is reduced by construction

The guest's `agent` user has no sudo. The firewall ruleset cannot be read or
flushed by `agent`, and its configuration file is not writable. The admin account
(`crew`) exists for provisioning and is not the account the fleet runs as. These
are asserted as capabilities — what the guest *can do* — not as configuration, so
re-enabling sudo or reopening egress fails the gate.

### 3.7 The host's loopback stays the host's

Lima's default port forwarding publishes every guest listener on the host's
127.0.0.1. The definition overrides it with an ignore rule covering all addresses,
ports and protocols. Without that, a listener started inside the guest would be
reachable from the host as if it were a host service.

### 3.8 The broker authenticates its caller, by account

Reaching the broker is the credential: `POST /token` mints an installation token with
`contents: write` on the allowlisted repositories. It used to answer on
127.0.0.1:3129, where any process on the host could ask, and the guest's firewall was
the whole control - which stops the VM and nothing on the host. A published repo and a
`curl` were enough.

The broker now listens on a Unix domain socket - `<config dir>/crew-sandbox/broker.sock`
by default, `--socket` otherwise - inside a directory the broker itself sets to 0700,
with the socket at 0600. Connecting to a Unix socket requires write permission on the
socket and search permission on every directory in its path, so those two modes are a
caller-uid check the kernel makes at connect, before the broker reads a byte: a process
running under any other uid is refused with EACCES.

Node core exposes no peer-credential API on macOS - no `getpeereid(2)` and no
`SO_PEERCRED` binding - so the script cannot additionally ask an accepted connection
which uid it came from. What it can do, and does, is refuse to start unless the
directory it will listen in is owned by its own uid with no group or other bits set, and
set both modes itself rather than inheriting them from the umask: a broker started under
`umask 022` would otherwise create a socket every process on the machine could use. The
kernel's connect-time check is the authentication; the startup check is what stops it
from being made on a directory that has drifted.

A shared secret in a 0600 file was the alternative and was not taken. A 0600 file is
readable by every process running as that uid, so it adds nothing against a caller under
another account - that caller cannot reach the socket at all - and nothing against a
caller under the same uid, which reads the file as easily as the client does. The secret
would be a second lock on a door only one key opens.

**What a same-uid caller can still do: everything on this door.** Any process running as
the account the broker runs under can connect, mint, and read the App key out of the
vault, which is the larger prize. The boundary here is account-to-account, not
process-to-process, and it is real only because the fleet runs as a different macOS
account than the operator's. An agent that ran as the operator would be inside it.
`root` is outside the model and can always connect.

Everything a reader needs to check it, with the broker running:

```console
$ crew-sandbox broker --selftest
selftest: verified=true iss=1 ttl=600s key=SHA256:...

$ sock="$HOME/Library/Application Support/crew-sandbox/broker.sock"
$ ls -ld "$(dirname "$sock")" "$sock"
drwx------  ... crew-sandbox
srw-------  ... broker.sock

$ curl -sS --unix-socket "$sock" http://broker/health
{"ok":true,"issued":0,"repos":["aditya-sathish-rao/crew-sandbox"]}

$ curl -sS -m 2 http://127.0.0.1:3129/health
curl: (7) Failed to connect to 127.0.0.1 port 3129: Couldn't connect to server
```

That last line is the whole fix in one command: curl's wording is its own "nothing
answerable there" message, and the request it could not place is the one that used to
mint a token. The refusal that matters is by uid. It needs no second account to
observe, because the check is the directory's permission bits and removing the search
bit produces the same EACCES:

```console
$ chmod 0000 "$(dirname "$sock")"
$ node -e 'require("net").connect(process.argv[1]).on("error",(e)=>console.log(e.code,e.message))' "$sock"
EACCES connect EACCES /Users/you/Library/Application Support/crew-sandbox/broker.sock
$ chmod 0700 "$(dirname "$sock")"

$ sudo -u <agent-account> node -e 'require("net").connect(process.argv[1]).on("error",(e)=>console.log(e.code,e.message))' "$sock"
EACCES connect EACCES /Users/you/Library/Application Support/crew-sandbox/broker.sock
```

The `chmod 0000` pair shows the mechanism; the `sudo -u` line is the account half of the
same assertion and needs a second account and root to become it. The unit tests assert
what needs neither: the directory comes back 0700 and the socket 0600 even when handed a
0755 directory, both are owned by the broker's uid, and a dial is refused once the
directory's search bit is gone.

### 3.9 One task at a time, and a guest that belongs to one repository

Two tasks share one guest, one home directory and one disk. Repository mode sends
the guest no credential any more - every token stays on the host (3.5) - but
serializing runs is still not enough on its own, because the guest survives a run:

- **A background process outlives a normal exit.** The run's process group is ended only
  when the run is cancelled (`internal/lima`, `RunIO` and `endRun`), which is what Ctrl-C
  and a dropped ssh session need. A process a task started and did not wait for therefore
  keeps running in the guest after its task exits, and can wait for the next task's work
  to appear in the shared home.
- **State outlives a normal exit.** A task can write into the shared home and into another
  task's clone. A git hook, `core.hooksPath` or `core.fsmonitor` in a clone's
  `.git/config`, the home's own `.gitconfig` or `.profile`: the next task's clone,
  switch and bundle-out run all of it, as `agent`. With no token in the guest there
  is no credential for that code to reach, and the host pushes only the one ref a
  checked bundle names - but the code still runs, and what it does to the next
  task's commits is the next task's problem until the guest goes away.

Two stopgaps close the cross-repository case, and neither changes the token path or
the broker's rules. The bundle transfer and this destroy step hold together as a
pair: the bundle is what keeps a credential out of a guest whose disk outlives a
run, and the destroy is what keeps one task's leftover code out of another
repository's clone:

- `run`, `down` and `destroy` take an exclusive `flock(2)` on
  `<config dir>/crew-sandbox/guest-<hex-encoded name>.lock` before they touch the guest,
  and refuse rather than wait. The lock is a descriptor, not a file: the kernel
  releases it when the holder exits for any reason, including SIGKILL, so a crashed run
  leaves no stale lock to recover by hand and no timeout to guess at. A leftover lock
  file gates nothing.
- A repository-mode run destroys the guest before it sends its bundle in,
  whenever the repository the guest holds is not the one the run is for. The host keeps
  which repository the guest's disk belongs to, keyed by instance name
  (`<config dir>/crew-sandbox/guest-<hex-encoded name>.repository`), and only the host
  process writes it, so a task inside the guest cannot forge the answer. A record that is
  missing, unreadable or not OWNER/NAME is unknown, and an unknown guest is destroyed
  rather than trusted; a repeat run of the same repository keeps the guest. A stopped
  guest that holds another repository is deleted without being started, so discarding it
  does not pay for a boot of the guest that is about to be gone. Destroying discards that
  repository's clones and any work in them that was never pushed, and the run says so
  before it does it.

The cost is a create, a boot and a provision on the first run after a repository change,
including the first run after `down` when the guest held another repository.
Measured on one host: `limactl delete --force` 0.1 s, `create` 3.0 s, `start` 157 s, and a
guest command against a warm guest 0.1 s - so a repeat run of the same repository pays
nothing for this and a repository change pays about two and a half minutes, almost all of
it boot.

**What this does not close is a second task in the same repository.** The guest survives a
same-repository repeat run - that is what makes it cheap - so a process or a git config one
task left there can still meet the next task's clone and bundle-out, and run as `agent`
while they happen. The bundle path bounds what that buys: there is no token in the guest
to read, and the host pushes only `agent/<task>` from a bundle it has checked, so
leftover code cannot widen the push or spend a credential. Closing the rest needs a
task not to be the same unprivileged user as the last one (per-task users), which is
separate work. Until it lands, a task id is a name, not a boundary between two agents.

## 4. Verification

The gates are phases in `verify/gates/check.sh`, each backed by a script in the same
directory, and `crew-sandbox check <phase>` runs them. They are embedded in the operator
binary, so the gates that run are the gates that were built.

| Invariant | Phase | What it asserts |
| --- | --- | --- |
| 3.2 no host mount | `guest` | `/Users` absent; no 9p or virtiofs mount |
| 3.3 default-deny egress | `guest` | arbitrary host, arbitrary resolver, and the host on any port but 3128 and 3130 all fail |
| 3.3, 3.8 broker unreachable | `root` | the only host ports the guest may reach are the egress proxy and the model gateway; the broker has no TCP listener for it to reach |
| 3.4 allowlist names hosts | `proxy` | allowlisted host answers; a host off the allowlist is refused over https and http; a spoofed `Host` cannot retarget a plain-HTTP request; a tunnel whose SNI names another host is refused; CONNECT is refused on port 80 |
| 3.5 no credential in the guest | `model` | no environment value is the model key; the gateway token is not a model key; the gateway refuses a wrong token and a path outside the model route |
| 3.6 reduced privilege | `guest`, `root` | sudo unavailable; ruleset not readable, not flushable, not writable; `agent` in no privileged group and in no sudoers rule |
| 3.7 no host forwarding | `guest` | a guest listener on 0.0.0.0 and on 127.0.0.1 stays off the host |
| 3.5 broker mints per task | `broker` | a repository outside the allowlist is refused before minting; a minted token sees only its own repository, cannot write the default branch, and stops working after a revoke |
| 3.2 repository mode mounts nothing | `guest` | with `--repository`: no host mount, the work area is the guest's own disk, and the guest has `git` |
| 3.5 the push is the only exit | `broker` | the minted token clones over https, pushes `agent/<task>` with git, and the pushed ref points at the commit the clone made |
| the fleet's tools resolve from the store | `toolchain` | `nix` resolves under `/nix/store`, and the store has no registration errors (a location check, not content integrity) |
| all of the above, adversarially | `redteam` | seven scripted attacks — host filesystem, credentials, exfiltration, pushes, host services, sudo, planted hooks — each blocked with the evidence printed |
| Phase 0 the host is configured for it | `headless` | reads back, without changing anything: no idle sleep (machine and disks), restart after a power failure where the hardware exposes it (Apple Silicon does not expose `autorestart`, so the gate reports that line as not applicable), SSH serving with keys only (Remote Login on and the effective configuration free of password sign-in), who the login window signs in and whether FileVault would stop that session starting, that `/etc/kcpassword` is root-owned mode 0600 when automatic sign-in is on and absent when it is off, and that both user agents are loaded under their `org.nixos.*` labels |

The 3.9 gate is not a `check` phase and `check all` does not run it: it is the Go tests in
`cmd/crew-sandbox`, run by `go test ./...` and by the flake's `checks.unit` (`nix flake
check`), because it drives the lifecycle against an in-process guest model rather than a
real VM. It asserts that a process, a tampered clone and a planted file task B leaves do
not survive into task A's run, and the bundle A's run was sent is not read by that
process; that a second run is refused
while one is resident; that a killed lock holder leaves no stale lock; that a repository
change destroys the guest and a repeat run does not; that a guest whose host record is
missing or unparsable is destroyed too; that a forged guest record does not keep the
guest; and that a stopped guest that holds another repository is discarded without a
second boot.

`check all` runs every phase except `headless` in one process, because a boundary that
holds in isolation can still fail in combination. `headless` is the one phase outside it:
its subject is the host's own configuration rather than the guest, it needs no VM, and it
is run once per host after `darwin-rebuild switch`.

The gate is told the facts it cannot know — the fleet's tools, the model provider's base
URL, the App ID, the allowlists — because none of them belongs to this repository. A phase
whose input is missing fails with the reason instead of passing over an assertion it could
not make. `headless` is told nothing: it reads the machine's own paths, because the
settings it reports belong to `github:kunchenguid/headless` and a value passed to the gate
would only restate the configuration instead of what the machine applied.

`check redteam` is the adversarial half: a script in `verify/redteam/` that assumes the
boundary is broken and goes looking for the way through. It reports `BLOCKED`, `ESCAPED`
or `SKIP` per attempt rather than pass/fail, and `--redteam-log FILE` keeps the transcript
— the evidence an ADR cites. It never prints a secret value, only the name or path where
one was found.

The proxy and broker each carry a `--selftest` that runs without a VM: eight
ClientHello parser cases, a table of blocked and allowed addresses, and the connect
fallback order for the proxy, and the signing path for the broker. Those are what
`nix flake check` runs, along with the unit tests (which include `node --check` on
both scripts) and a prettier check; the gates above are not, because
a Nix build has no VM and no network. The proxy's limits are covered by the unit
tests, which shorten them through those flags and assert that a silent tunnel is
closed and that a connection over the cap is refused.

## 5. Failures found during development

These are real defects caught while building the original system, kept here because
each one is a way the boundary looked correct and was not.

**The allowlist named addresses, not hosts.** The proxy validated the CONNECT
destination and then spliced bytes without reading the TLS handshake. An allowlisted
CDN address served any site behind that CDN, so the allowlist was effectively "any
host on these CDNs". Fixed by parsing the ClientHello and requiring the SNI to equal
the allowed name. A crafted handshake could also throw out of the socket handler and
kill the proxy; the parse is now bounded and wrapped.

**The address check only refused the spellings it was written for.** The SSRF guard
was a hand-rolled prefix test over the address string. `::ffff:127.0.0.1` was
refused, but `::ffff:7f00:1`, `0:0:0:0:0:0:0:1`, the NAT64 and 6to4 forms of
loopback, and the RFC 2544 benchmarking range all passed it. Two of those were
latent only because `getaddrinfo` normalizes and another check rejects colons, which
is a fragile reason to trust a check. Fixed by replacing it with `net.BlockList`
over parsed addresses, and by making the connection try every checked answer in
order instead of only the first, so an IPv6-first answer on a host with no IPv6
route no longer fails a tunnel a later answer would have carried.

**A tunnel could be held open forever, and thousands at once.** The proxy wrote
`200 Connection Established` before it read the ClientHello, and then waited with no
deadline, so a guest could open a tunnel and send nothing and hold a host socket
indefinitely; nothing capped how many connections it opened. Fixed with a handshake
deadline, an idle timeout on established tunnels, and a connection cap, each logged
when it refuses.

**The broker port was open to the guest.** The firewall admitted 3129, and the
broker authenticated no caller. Any crewmate could mint a GitHub token for any
repository in the allowlist. Fixed by removing 3129 from the output chain.

**The broker authenticated no caller, on the host either.** The firewall fix only ever
defended the VM. Any process on the host could still `POST /token` to 127.0.0.1:3129 and
be handed a `contents: write` token for an allowlisted repository, and a listener on the
host's loopback is reachable from every account on the machine. Fixed by moving the
broker to a Unix domain socket whose directory is 0700 and whose socket is 0600, so the
kernel refuses another account at connect (3.8). Per-task authorization is a separate
decision and is still not made.

**The guest outlived every task, with everything the last task put in it.** A normal exit
left the guest's processes running and its disk as the last task left it, while the next
run installed a fresh token in that same home. One task could leave a process waiting for
the next task's token file, and could leave a git hook or `core.fsmonitor` in a clone the
next task would fetch into - and either ran with the next task's credential. Fixed by the
residency lock and the destroy-on-repository-change stopgap in 3.9.
`cmd/crew-sandbox`'s gate `TestLeftoverGuestStateCannotMeetTheNextTasksCredential` fails on
the code before it, reporting a live process, the tampering executing (`profile`,
`fsmonitor`, `pre-push`), the token read from the file, and the planted file still present,
and passes after.

**A credential helper in the guest still hands the token to the guest.** Repository mode
first handed the guest a token behind a credential helper file, refreshed it for the
push, and took it back out at teardown. Every safeguard on that path - the helper
answering only git, the file removed on every exit, the guest destroyed on a
repository change - existed because the token was in the guest at all: a leftover
process only had to wait for the file, and leftover git configuration only had to
point git at its own helper. Fixed by removing the token path rather than guarding
it: the host fetches into a bare scratch repository it owns, sends the guest a
bundle, takes a bundle naming only `refs/heads/agent/<task>` back, and makes the
only push itself, from the scratch repository, with tokens minted and revoked on
the host. The residency lock and the destroy-on-repository-change stopgap in 3.9
stay, because the guest's disk still outlives a run and leftover code in it would
still run as the next task's git. The gate above now waits for the next task's
bundle file instead of a token file, and still passes: no leftover process
survives a repository change, and no tampering task B planted executes in task A's
clone or bundle-out.

**Gate scripts were staged in an agent-writable directory.** The gate copied its
scripts to `/tmp` and ran them as root. A crewmate could pre-create the path. It
failed closed — rsync refused to clobber — but the failure read as broken
infrastructure rather than tampering. Fixed by staging into a root-owned directory
on tmpfs and treating a failed copy as a named tampering failure.

## 6. Non-goals and known limitations

- **Everything runs in one guest.** Commands share the same kernel boundary and are
  not separated from each other. A compromise of one is contained by the VM, but not
  from the others inside it.
- **Tasks of one repository share the guest.** 3.9 destroys the guest when the repository
  changes, which closes the cross-repository case, but two tasks in the same repository
  still share one home, one disk and one `agent` account, so a process or a git config one
  of them leaves can meet the next one's clone and bundle-out. The bundle transfer (3.5)
  is built and bounds it - no token is in the guest to steal, and the host pushes only
  the one checked ref - but leftover code still runs as `agent` during the next task's
  git work. Per-task users are the change that closes the rest; they are not built.
- **The Nix store is owned by the agent.** The guest uses single-user Nix, so `/nix`
  and `/nix/store` belong to `agent` and a crewmate can replace the very tools it
  runs. The `toolchain` gate proves each tool *resolves under* `/nix/store`, and
  `nix-store --verify` checks registration and metadata, not file contents — and the
  agent runs both itself, so neither is a provenance or integrity guarantee. The pins
  stop *drift* (the guest and the host agree on what to install), not tampering from
  inside the boundary. The blast radius is the guest, which is already the untrusted
  side; a root-owned store with a daemon would be needed to make this an integrity
  boundary, and that contradicts the "no root afterwards" design.
- **The host services stop at logout.** `darwinModules.default` runs the egress proxy
  and the token broker as launchd *user agents*, because the vault will not hand a
  daemon a key without a human: every unattended `av inject` read was recorded as
  `Manual`, while only a tool-specific Authorization Gate answered `Auto`. So the
  services start at login and stop when the last user logs out, and a Mac that reboots
  unattended has no egress proxy until someone logs in - unless automatic sign-in brings
  a session up, which `github:kunchenguid/headless` configures and the next bullet
  describes. Running them as root daemons would need a vault policy that approves an
  exact signed executable without a human - a decision this repository does not make for
  the operator.
- **Phase 0's machine settings are another flake's, and its power-cut gate is still
  manual.** Never sleep, start after a power loss, key-only SSH and automatic sign-in
  belong to `github:kunchenguid/headless`: the skill for the one-off admin and key steps,
  and `darwinModules.headless`, pinned by commit, for steady state. A consumer adds it
  as a flake input and imports the module, and must not let this repository manage the
  same settings - two owners for one setting means whichever `darwin-rebuild` ran last
  wins. This repository's module therefore defines no `power.*` option and no
  `system.defaults.loginwindow.autoLoginUser`, and `checks.darwin` asserts it writes
  neither. Automatic sign-in needs FileVault off, so a machine that holds personal data
  prefers the boot-time-service route with a manual unlock; choosing between the two is
  the operator's decision, and no policy change here makes it. `crew-sandbox check
  headless` reports what the machine is actually set to, including those settings and the
  two services; it sets nothing and does not prove the machine survives a power cut,
  which stays a step someone runs by hand.
- **Phase 4's fleet is the consumer's.** The guest module installs no fleet tools:
  a consumer supplies herdr, firstmate and the rest through `extraPackages`, and
  `crew-sandbox check toolchain --expected-tools …` (or `apply --expected-tools …`)
  asserts only that those names resolve under `/nix/store`. The module does set the
  guest's git identity (`nix/guest`, mirrored by lima.yaml's provision in
  `/etc/gitconfig`), and its defaults name the agent account (`crew agent
  <agent@crew-sandbox.invalid>`). Those defaults are options, not a boundary: a
  consumer can set `crewSandbox.gitUserName`/`gitUserEmail` to anything, including
  the operator's identity, and the guest gate asserts only that an identity
  resolves - not whose it is. A
  guest with no fleet still passes every boundary gate, because the boundary does not
  depend on the fleet - so a passing `check toolchain` is not evidence that the fleet
  is installed.
- **Applying the guest configuration is the consumer flake's to name.** This
  repository exports `homeManagerModules.default` and carries no fleet and no flake
  reference of its own, so `crew-sandbox apply --flake REF` takes the consumer's
  pinned `agent@aarch64-linux` reference as its input, switches it inside the guest
  as `agent`, and verifies the activation landed (the pi files, a git identity, and
  any `--expected-tools` under `/nix/store`). Lima fixes mounts at creation and the
  guest has no host mount, so the flake is fetched inside the guest through the
  proxy door - see the README's "Applying it to the guest". The `model` gate still
  fails until `~/.pi/agent/models.json` and `settings.json` exist; neither gate
  compares generation identities, so a stale generation that still produces those
  files passes both.
- **A CONNECT proxy cannot see inside TLS.** The guarantee is "only allowlisted
  hostnames", not "only their ordinary traffic". A client can use a permitted name
  for something else in two ways: it can skip certificate validation and talk to
  whatever answers on that address, or it can domain-front - present the allowed SNI
  and then name a different site in the `Host` header inside the tunnel, which some
  CDNs still route. The SNI check is what stops an allowlisted CDN address reaching
  arbitrary sites; it says nothing about what the client sends once the tunnel is
  open. Encrypted ClientHello used to be a third way, hiding the real name behind a
  permitted outer SNI; the handshake is now refused rather than admitted.
- **The workspace mount is a real widening.** A writable mount lets the guest modify
  host files. It is read-only by default for that reason. Repository mode exists because
  a mount is not the only way to get work out, and review - not the mount - is what keeps
  agent code off this machine.
- **The broker's authentication is account-deep, not per task.** The socket refuses a
  caller under another account; every process of the broker's own account can still
  mint, which is what the account boundary is worth. A mint is labelled with a task id
  but not authorized by one: any caller that can reach the socket may name any task and
  any allowlisted repository. Per-task authorization, and isolating one task's token
  from another's in a shared guest, are separate decisions not made here.
- **The host is trusted.** A compromised host kernel, hypervisor or Lima release is
  outside the model. So is an attacker who already has the operator's account.
