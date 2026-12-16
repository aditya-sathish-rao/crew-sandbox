# `nix/modules/`

Nix modules exported to consumers. `darwinModules.default` is the entry point for
`agentic-dev-env`.

A module here configures the host: the egress proxy, the token broker and the policy
they enforce. It must not assume a username, a home directory, or a dotfiles layout —
every path is a module option with a documented default.

The guest's configuration is the other kind of module and lives in [`../guest/`](../guest/):
it *is* the agent user's home, so it fixes that layout rather than accepting it.

## `darwin.nix`

Two launchd **user agents**: `crew-sandbox-proxy` (which holds the model key) and
`crew-sandbox-broker` (which holds the GitHub App key). The guest is Lima's business;
nothing here creates or starts it.

### Why a user agent and not a system daemon

This was the open question in the migration plan, and it was answered by measurement
rather than argument. `av inject` was run from a `launchd` job with `ppid 1` and no TTY,
against several different secrets:

| Request | Approval recorded |
| ------- | ----------------- |
| `av inject` from a TTY-less job | value returned, `approvalSource: Manual` |
| the same via a Blessed Script with `capabilities: {}` | value returned, `approvalSource: Manual` |
| `gh` through its tool-specific Gate | `approvalSource: Auto` |

Every read that went through plain `inject` required a human, and Authorization History
recorded it as "Approved in prompt" — including from a job with no terminal at all. The
only unattended approvals came from a tool-specific Authorization Gate, and a per-tool
gate cannot serve a service that starts before any tool runs.

So a **user agent** is the narrowest thing that works: it runs as the operator inside the
GUI session, so a vault prompt is answerable. A Temporary Access Grant cannot stand in
for that answer: plain `av inject` goes through the Direct Secret Gate, and grants
exclude that gate - they bind to one tool-specific gate, one verified launcher and one
agent task, for an initial ten active minutes (Automic Vault docs: `domain-language.md`
"Direct Secret Gate" and "Temporary Access Grant"; `authorization.md` "Temporary
Access Grants"). A `LaunchDaemon` would start as root before login and simply fail.

The cost is stated rather than hidden: the services start at login, so a Mac that reboots
unattended has no egress proxy until someone logs in, unless automatic sign-in brings a
session up (below). That is cheaper than a daemon holding a key nobody approved.

### The machine's own settings belong to another flake

Never sleep, start after a power loss, key-only SSH and automatic sign-in are not here.
They belong to [`github:kunchenguid/headless`](https://github.com/kunchenguid/headless):
the skill for the one-off admin and key steps, and `darwinModules.headless` for steady
state. A consumer adds that flake input, pins it by commit, and imports the module
beside this one; see [`../../docs/darwin-module.md`](../../docs/darwin-module.md) for the
config snippet and the FileVault tradeoff.

Two owners for one setting is the failure: whichever `darwin-rebuild` ran last wins, so
the machine is configured one way and read back another. This module therefore defines
no `power.*` option and writes no `system.defaults.loginwindow.autoLoginUser`, and
`checks.darwin` asserts an evaluated host carries neither. `crew-sandbox check headless`
reports what the machine is actually set to, including those settings, so a host
configured differently is visible instead of assumed.

### What the check proves

`checks.darwin` evaluates a real `darwinSystem` with the module enabled and asserts on
what launchd would actually be given, because a misspelled option or a bad
`ProgramArguments` type stays invisible until someone runs `darwin-rebuild`:

- a user agent is registered, and no `crew-sandbox` launch daemon is
- the agents carry nix-darwin's default `launchd.labelPrefix` (`org.nixos`), which is
  the label `crew-sandbox check headless` asks launchd for
- `RunAtLoad`, and `KeepAlive.SuccessfulExit = false` (restart on failure only)
- the provider and the key's Secret Name reach the proxy as flags, not baked in
- the App ID and socket path reach the broker, on its own listener, and nothing
  passes it a TCP port
- the log directory is created at activation, since launchd will not create it
- the host's own `power.*` options and `system.defaults.loginwindow.autoLoginUser` are
  left to the headless module
- a disabled module registers no agent, and an enabled broker with no App ID warns
  instead of starting a broker that can mint nothing
