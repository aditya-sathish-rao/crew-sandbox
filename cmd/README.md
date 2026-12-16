# `cmd/`

The operator CLI. One binary, host-side only.

Contract: `crew-sandbox run --repository OWNER/NAME -- <command>`, which mounts nothing
and brings the work out as a branch; or `crew-sandbox run --workspace <dir> -- <command>`
for a host directory, read-only unless `--writable` is passed.

`crew-sandbox attach` is the interactive counterpart: it allocates a pty and lands in a
login shell as `agent`. `run` cannot do this, because it forces `--tty=false` so its
output stays data an orchestrator can read.

`crew-sandbox apply --flake REF` is the activation path: it switches the consumer's
guest generation inside the guest as `agent` and verifies it landed, so the fleet a
consumer names in its flake is what the guest actually runs.

The CLI runs on the Mac. It starts and stops the guest, decides what the guest may
mount and reach, and hands the command to the guest. It never executes the command
itself, and it never runs inside the guest. Anything that needs to happen inside the
boundary belongs in `internal/` or in the guest module under `nix/`.
