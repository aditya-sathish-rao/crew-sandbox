# The darwin module: why a user agent and not a daemon

Step 6 of the migration plan asked one question before any code:

> Test whether a launchd daemon can read the vault key non-interactively (`av` refuses with
> "human approval required").

This is the answer, and the design that follows from it. Measured on 2026-11-23, macOS
27.3, Automic Vault 4.23.1. The full comparison of the three shapes — and what the
measurement does and does not support — is in
[`darwin-authority-shape.md`](darwin-authority-shape.md).

## The test

A `launchd` job was bootstrapped into `gui/$(id -u)` — the same domain a `LaunchAgent`
uses, but started with `RunAtLoad` and no terminal:

```console
$ launchctl print gui/$(id -u)/local.crew.vaultprobe | grep -E 'pid|program'
$ cat /tmp/probe.out
ppid: 1
tty:  not a tty
```

From inside that job, `av inject` was asked for several different secrets, including a
multiline PEM and a secret not touched during the session:

```sh
av inject +GITHUB_APP_PRIVATE_KEY -- \
  sh -c 'printf %s "$GITHUB_APP_PRIVATE_KEY" | wc -c'
```

## The result

The value came back. What matters is how the vault recorded the decision, from
`av history --json`:

| Request | `approvalSource` | `reason` |
| ------- | ---------------- | -------- |
| `av inject` from the TTY-less job, `DEEPSEEK_API_KEY` | `Manual` | Approved in prompt |
| the same, `OPENROUTER_API_KEY` | `Manual` | Approved in prompt |
| the same, `GITHUB_APP_PRIVATE_KEY` (multiline) | `Manual` | Approved in prompt |
| a Blessed Script with `capabilities: {}` | `Manual` | Approved in prompt |
| `gh auth status` through the GitHub Gate | `Auto` | Secret Disclosure from Default Policy |

Every plain `inject` — including from a process with `ppid 1` and no TTY — was approved by
a **human**, and the vault says so. The only `Auto` decisions belong to a tool-specific
Authorization Gate, and it approves the tool (`gh`), not an arbitrary command.

Two consequences follow, and they are the whole answer to step 6:

1. **A `LaunchDaemon` cannot hold the model key or the App key.** It starts as root before
   login. There is no Gate for "the proxy", and no human to answer a prompt, so the read
   either blocks until it times out or never happens. The service would come up with no key
   and the model gateway would be disabled with no obvious cause.
2. **A `LaunchAgent` can.** It runs as the operator inside the GUI session, so the prompt
   lands on a desktop where someone can answer it. No Temporary Access Grant can stand
   in for that answer here, and none should be looked for: plain `av inject` goes through
   the Direct Secret Gate (the gate for direct `av inject` requests, default Approval
   Required), and Temporary Access Grants exclude that gate. A grant binds to one
   tool-specific gate, one verified launcher and one agent task, for an initial ten
   active minutes - it never covered this job (Automic Vault docs: `domain-language.md`
   sections "Direct Secret Gate" and "Temporary Access Grant"; `authorization.md`
   section "Temporary Access Grants"). This is the narrowest shape that works rather
   than a compromise.

## What this costs, stated plainly

- The services start **at login** and stop when the last session ends. A Mac that reboots
  unattended has no egress proxy until someone logs in, so the guest's way out is closed
  until then. That is the correct failure direction — closed, not open. The one way to
  change it is automatic sign-in, which
  [`github:kunchenguid/headless`](https://github.com/kunchenguid/headless) configures and
  [the section below](#the-headless-host-belongs-to-another-flake) explains the cost of.
- A first start after login needs a human click; a Temporary Access Grant cannot cover
  it, because grants exclude the Direct Secret Gate that plain `av inject` uses
  (`domain-language.md` sections "Direct Secret Gate" and "Temporary Access Grant").
  The module's `KeepAlive` waits 30 seconds between restarts so a slow prompt is not
  mistaken for a crash loop.
- Approving a root daemon would need a vault policy that authorizes an exact signed
  executable with no human in the loop. That is a decision for the operator, not something
  this repository should arrange silently.

## The module

`nix/modules/darwin.nix` exports `services.crew-sandbox`, which produces two user agents:

| Option | Default | Why |
| ------ | ------- | --- |
| `proxy.port` | `3128` | The guest firewall and `lima.yaml` name it; changing it means changing them. |
| `proxy.modelPort` | `3130` | Kept off `proxy.port` so the socket holding the key is never the egress socket. |
| `proxy.upstream` | `""` | Empty disables the gateway; there is no default vendor. |
| `proxy.keySecret` | `CREW_MODEL_KEY` | The vault Secret Name, not the key. |
| `broker.appID` | `""` | Public configuration, not a secret; empty means no broker, with a warning. |
| `broker.socketPath` | `$HOME/Library/Application Support/crew-sandbox/broker.sock` | The broker's Unix socket. Its directory is 0700 and the socket 0600, so the kernel refuses a caller under another account at connect. There is no TCP port. |

`checks.darwin` evaluates a real `darwinSystem` and asserts what launchd would receive, so a
bad option or `ProgramArguments` type fails `nix flake check` instead of surfacing at
`darwin-rebuild`. It checks that a user agent exists, that no `crew-sandbox` daemon does,
that the provider and Secret Name arrive as flags, and that the log directory is created at
activation — launchd will not create it, and a job whose `StandardOutPath` parent is missing
fails to spawn without a useful error.

## The headless host belongs to another flake

Phase 0 asks for a machine that comes back on its own: never asleep, back after a power
cut, reachable over SSH with keys only, and signed in at boot so the services start
without a person. None of that is a setting this repository owns. It belongs to
[`github:kunchenguid/headless`](https://github.com/kunchenguid/headless): a skill for the
one-off work a machine needs at the start, and `darwinModules.headless` for steady state.
That flake's own README is the contract for what they install and which options they
take, so this page does not repeat it.

Add it as a pinned flake input and import `darwinModules.headless` beside this module:

```nix
{
  inputs = {
    headless.url = "github:kunchenguid/headless/<commit>";
  };

  outputs = { headless, nix-darwin, crew-sandbox, ... }: {
    darwinConfigurations.mini = nix-darwin.lib.darwinSystem {
      modules = [
        headless.darwinModules.headless
        crew-sandbox.darwinModules.default
        {
          # The headless module's own options, and any `follows` declarations it
          # asks for, are in its README.
          system.primaryUser = "you";
          services.crew-sandbox = {
            enable = true;
            package = crew-sandbox.packages.aarch64-darwin.default;
          };
        }
      ];
    };
  };
}
```

**One owner per setting.** This repository's module names no `power.*` option and no
`system.defaults.loginwindow.autoLoginUser`, and `checks.darwin` asserts that the host it
evaluates carries neither - so a consumer that imports the headless module beside this one
has exactly one definition of each. Two owners for one setting means whichever
`darwin-rebuild` ran last wins: the machine is configured one way and read back another,
and nobody can tell which definition they are looking at.

### FileVault, and what automatic sign-in trades away

Automatic sign-in needs FileVault **off**: with FileVault on, the volume is locked at
boot and no login session starts before someone types the disk password at the machine,
so a stored login password buys nothing. A machine that holds personal data therefore
prefers to keep FileVault on and take the boot-time route instead: the services start
after a manual unlock, and the machine does not come back unattended. `crew-sandbox check
headless` reports which of the two a machine is set to; choosing between them is the
operator's decision.

### What the readiness gate reports

`crew-sandbox check headless` runs on the host, sets nothing, needs no guest and no root,
and prints one line per assertion. It reads the configuration and services macOS itself
uses, so it reports on this machine rather than on a stand-in one:

| Read | Assertion |
| --- | --- |
| `pmset -g custom`, `pmset -g`, `pmset -g cap` | the machine and its disks never sleep on an idle timer, and the machine restarts after a power failure where the hardware exposes `autorestart`; on Apple Silicon `pmset -g cap` does not list it, so the gate reports that line as not applicable |
| `/etc/ssh/sshd_config` and its drop-ins, nested `Include`s included (effective values from `sshd -T` when it can run, otherwise from a parser that expands `Include`s and scans `Match` blocks; a `sshd -T` that rejects the configuration fails the gate), and `launchctl print system/com.openssh.sshd` | Remote Login is serving, and `PasswordAuthentication` and `KbdInteractiveAuthentication` (older hosts name it `ChallengeResponseAuthentication`) are off in the global section with no `Match` block turning either on, so SSH serves public keys only |
| `defaults read /Library/Preferences/com.apple.loginwindow autoLoginUser`, `fdesetup isactive` | who the login window signs in, and whether FileVault would stop that session from starting |
| `/etc/kcpassword` | the stored password is there, root-owned and mode 0600, and is gone when automatic sign-in is off |
| `launchctl print gui/$(id -u)/org.nixos.crew-sandbox-proxy` and `.../org.nixos.crew-sandbox-broker` | this repository's two services are loaded in the login session |

The labels are nix-darwin's default `launchd.labelPrefix` (`org.nixos`) plus the agent name;
`checks.darwin` asserts the module's agents carry exactly those default labels. A consumer
that sets a different `launchd.labelPrefix` must change the gate's constant too, or a
running service will read as missing.

Read it as a report, not a promise. It says what the machine is set to now; an `N/A` line
means the hardware does not expose that setting. It does not prove the machine survives a
power cut, and it does not pull the plug. That test stays the operator's: cut the power,
leave it off for a minute, restore it, and confirm the machine answers and the guest still
has its egress proxy. The gate is what makes that a short test instead of a hunt.
