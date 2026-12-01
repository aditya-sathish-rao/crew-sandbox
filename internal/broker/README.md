# `internal/broker`

The host-side GitHub token broker. A crewmate never holds a long-lived GitHub credential:
it asks the broker for one token, scoped to a single repository and task, and that token
is given up and revoked at teardown. A task may ask again - the publish step does, because
a run can outlast the token's hour - and the broker replaces the token it holds for that
task, revoking the superseded one in the same request so live credentials never
accumulate. A superseded token whose revoke does not confirm stays in the broker's table,
so `/revoke-all` sweeps it too. It replaces only when the request presents that exact
token, so a second run of the same task cannot take a live one's credential. A mint for a
different repository than the one the task already holds is refused.

`broker.mjs` is ported from `agentic-dev-env`, with one deliberate divergence: the
request handler is wrapped so a request it cannot parse answers 500 instead of
terminating the process. The Go layer supplies the App ID,
the private key from a vault provider, and the repository allowlist from
`internal/allowlist`. The key is passed
through the child's environment, never argv, so it does not appear in `ps` output.

The broker listens on 127.0.0.1 only. The guest's firewall deliberately does not open its
port: while the broker authenticates no caller, a crewmate that could reach it could mint
itself a token.

`--selftest` proves the key parses and the JWT signs without contacting GitHub.
