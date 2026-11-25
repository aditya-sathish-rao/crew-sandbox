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
   lands on a desktop where someone can answer it, and the vault can bind a Temporary
   Access Grant to that job. This is the narrowest shape that works rather than a
   compromise.

## What this costs, stated plainly

- The services start **at login** and stop when the last session ends. A Mac that reboots
  unattended has no egress proxy until someone logs in, so the guest's way out is closed
  until then. That is the correct failure direction — closed, not open. The one way to
  change it is the opt-in [`headless.autoLogin`](#headless), which trades the login
  password for that unattended boot.
- A first start after login needs a human click unless the operator has enrolled the agent
  and granted it a Temporary Access Grant. The module's `KeepAlive` waits 30 seconds
  between restarts so a slow prompt is not mistaken for a crash loop.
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

`checks.darwin` evaluates a real `darwinSystem` and asserts what launchd would receive, so a
bad option or `ProgramArguments` type fails `nix flake check` instead of surfacing at
`darwin-rebuild`. It checks that a user agent exists, that no `crew-sandbox` daemon does,
that the provider and Secret Name arrive as flags, and that the log directory is created at
activation — launchd will not create it, and a job whose `StandardOutPath` parent is missing
fails to spawn without a useful error.

## Headless

Phase 0 of the plan is a machine that comes back on its own: never asleep, back after a
power cut, and with the two user agents running when it boots. Those are settings in
`services.crew-sandbox.headless`, applied by `darwin-rebuild switch` instead of by hand:

| Option | Default | What it writes |
| ------ | ------- | -------------- |
| `headless.stayAwake` | `true` | nix-darwin's `power.sleep.computer` and `power.sleep.harddisk` as `"never"`; activation runs `systemsetup -setComputerSleep never` and `-setHardDiskSleep never`. |
| `headless.restartAfterPowerFailure` | `true` | nix-darwin's `power.restartAfterPowerFailure`; activation runs `systemsetup -setRestartPowerFailure on`. |
| `headless.autoLogin` | `false` | `system.defaults.loginwindow.autoLoginUser = system.primaryUser`, and nothing else. |

The power settings are `mkDefault` definitions, so a consumer that already manages
`power.*` keeps its own value and the module does not collide with it. That is why the
readiness gate below exists: a `mkDefault` can lose silently, so the gate reads what the
machine applied rather than trusting the module. `headless.autoLogin` is a plain
definition rather than a default: it writes nothing unless it is turned on, and two places
naming the same login-window account is a conflict worth seeing, not a value to merge.

Both power settings have options in this flake's pinned `nix-darwin-26.05`, so no
activation script of this module's own runs `pmset` or `systemsetup`; if a future pin
drops them, `nix flake check` fails before a machine does.

`restartAfterPowerFailure` is not supported on every Mac, notably some notebooks, and
nix-darwin refuses to activate a configuration that sets it on such a machine. Set
`headless.restartAfterPowerFailure = false` there; on the Mac mini that runs the crew it is
supported, and it is the setting Phase 0's power-cut test needs.

### Auto-login is opt-in, and its password step is yours

`headless.autoLogin = true` writes the login window's `autoLoginUser`. That is all a Nix
configuration can write, because macOS also needs `/etc/kcpassword`: the account's password
obfuscated with the fixed key `loginwindow` uses. Obfuscated is not encrypted, so this
module never writes that file and no password ever enters the Nix store. The step is the
operator's, once per host:

1. Make sure FileVault is off. With FileVault on, the disk is locked at boot and no login
   session can start before someone unlocks it, so auto-login cannot help.
2. Set `headless.autoLogin = true` in the consumer's configuration and run
   `darwin-rebuild switch`. The module has now named the user in the login window.
3. Turn on automatic login for that user in System Settings › Users & Groups
   ("Automatically log in as", or under "Login Options" on older macOS). macOS asks for
   the password and writes `/etc/kcpassword` itself, root-owned mode 0600. It writes the
   same `autoLoginUser` key, so the two agree.
4. Confirm: `crew-sandbox check headless --login-user "$USER"`.

A host with no FileVault can write the file with `sudo` and a tool that implements the
`kcpassword` obfuscation instead of step 3. The gate checks only that the file exists,
root-owned and mode 0600. A readable copy is a readable password, which is the property
that matters here.

With `headless.autoLogin` off (the default), the gate's login line says auto-login is off
and the services start when a person logs in. It fails if the login window was set to
auto-login anyway, because then the configuration and the machine disagree.

The trade is the one stated above, moved one step earlier. Auto-login starts the operator's
session at the login window, so anyone with physical access has that session, and the
obfuscated password sits on disk. That is the price of the services starting without a
person. The alternative - running them as root daemons that the vault approves without a
human - needs a vault policy and is not decided here, which is exactly why this is an
option and not the default.

### What the readiness gate proves, and what it does not

`crew-sandbox check headless` runs on the host, reads `pmset -g custom`, `pmset -g`, the
login window's `defaults` and `launchctl print gui/$(id -u)/...`, and prints one line per
assertion. It needs no guest, no secret and no root, so it is not part of `check all`; run
it after every `darwin-rebuild switch`, and especially before the power cut.

It proves the machine's applied settings match the configuration. It does not prove the
machine survives a power cut, and it does not pull the plug. Phase 0's own gate stays
manual: cut the power, leave it off for a minute, restore it, and confirm the machine
answers and the guest still has its egress proxy. This check is what makes that a short
test instead of a hunt.
