# `internal/broker`

The host-side GitHub token broker. A crewmate never holds a long-lived GitHub credential:
it asks the broker for one token, scoped to a single repository and task, and that token
is given up and revoked at teardown. Repository mode asks twice per run and neither
answer replaces the other: the host mints a token to fetch into its scratch repository
and revokes it as soon as the fetch lands, then mints a second token to push and
revokes it as soon as the push is done, so no token is live while the agent works and
a run longer than the token's hour needs no refresh. The broker can still replace the
token it holds for a task - a request presenting that exact token gets a fresh one and
the superseded token is revoked in the same request, so live credentials never
accumulate, and a superseded token whose revoke does not confirm stays in the broker's
table so `/revoke-all` sweeps it too - but repository mode no longer uses that path;
the broker gate still exercises it. It replaces only when the request presents that exact
token, so a second run of the same task cannot take a live one's credential. A mint for a
different repository than the one a live task holds is refused. A held entry whose
token has passed the `expires_at` GitHub returned is treated as absent, so an expired
credential cannot block a task id; `/revoke-all` - what `crew-sandbox down` calls - is how
an operator clears a held entry that has not expired.

`broker.mjs` is ported from `agentic-dev-env`, with two deliberate divergences. A
request it cannot parse answers 400 instead of terminating the process, and any death
revokes every token it still remembers, capped at three seconds, before exiting: an
unhandled rejection exits 1, and SIGTERM or SIGINT - the signals `run` sends on cancel
and launchd sends on stop or restart - exit 128+signal. The Go layer supplies the App ID,
the private key from a vault provider, and the repository allowlist from
`internal/allowlist`. Each allowlist entry is `OWNER/NAME`, matched exactly against the
repository a caller asks for; the broker refuses any other spelling at startup, because a
bare name could never match the `OWNER/NAME` a run sends. The key is passed
through the child's environment, never argv, so it does not appear in `ps` output.

Reaching the broker is the credential, so the transport is the authentication. It listens
on a Unix domain socket, `<config dir>/crew-sandbox/broker.sock` by default and `--socket`
otherwise, inside a directory the broker sets to 0700 with the socket at 0600. `connect()`
on a Unix socket needs write permission on the socket and search permission on every
directory in the path, so the kernel refuses a process running as another account before
the broker reads a byte. Node core has no peer-credential API on macOS, so the script
verifies and sets the preconditions of that check instead of making a redundant one, and
refuses to start when the directory is not owner-only. There is no TCP listener, so the
guest has no route to the broker at all - the firewall no longer has to be the only thing
between a crewmate and a token. SECURITY.md 3.8 states what a same-uid caller can still
do.

The Go layer defaults `Config.Socket` through `DefaultSocketPath`, so `crew-sandbox
down` and the launchd agent agree on where a running broker is listening without either
being configured twice.

`--selftest` proves the key parses and the JWT signs without contacting GitHub, and needs
no socket.
