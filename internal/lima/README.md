# `internal/lima`

The VM definition and the `limactl` wrapper.

`lima.yaml` is embedded in the binary. It declares `mounts: []` and an ignore rule for
every port forward, so a guest created from it sees nothing of the host and publishes
nothing back. A workspace mount is applied per run as a `limactl --set` override, which
keeps the embedded file the single source of truth for everything else.

The tests assert those two properties directly: if someone adds a mount or removes the
port-forward ignore rule from the embedded definition, the unit tests fail.

## Two ways in

`Run`, `RunInput` and `RunIO` go through `limactl shell --tty=false`, because their output
is data. `RunInput` is `Run` with stdin, which is how a task's token reaches the guest
without appearing in an argv on either side. `Attach` goes to `ssh` directly with `-tt`,
because a full-screen program needs a pty and `limactl shell` only allocates one when its
own stdout is a terminal. It reads the ssh config Lima writes at
`~/.lima/<name>/ssh.config` rather than re-deriving the identity file, host key policy and
forwarded port, so attach cannot drift from what Lima started.

All four apply `asAgent`, which is unexported and applied unconditionally. The ssh login
is the Lima user — that is the account Lima installs the instance key for — and the
session becomes `agent` through `sudo -n -u agent -H --`. Attaching as the administration
account would put the operator one `sudo` from root for no benefit.

## Cancelling a run

`RunIO` is the cancellable path, and a local SIGTERM is not enough: the guest command is
not a child of the local `limactl`, and because `--tty=false` allocates no pty, the guest's
sshd does not signal the session when the connection drops. A command that never writes to
its closed stdout, `sleep 600` being the example, survived the cancel and kept running.

So `RunIO` starts the caller's argv under a small supervisor in the guest, which puts it in
a process group of its own and records that group in `/tmp`. On cancellation `RunIO` ends
that group with a second `limactl` invocation before it returns, and reports a failed
cleanup on stderr. The supervisor removes the record when the command finishes, so a
later run cannot inherit it, and it reports the command's own exit status, so `run` still
returns it. A command that leaves its process group, and a host killed with SIGKILL, are
outside what the host can clean up; `README.md` says the same thing to the operator.
