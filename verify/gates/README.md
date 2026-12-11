# `verify/gates/`

One script per invariant in [SECURITY.md](../../SECURITY.md). A gate proves a property
of the running sandbox and fails loudly when the property does not hold.

`check.sh` is the driver: it stages a script where the user that must run it can read
it, starts the host service a phase needs, and owns everything only the host can
observe. The rest are the assertions.

| Phase | Script | Runs as | Invariant |
| --- | --- | --- | --- |
| `guest` | `guest.sh` | `agent` in the guest | no host mount, default-deny egress, no sudo, no readable firewall; with `--repository`, also that the work area is the guest's own disk and `git` is present |
| `guest` | `check.sh` (host side) | the host | a guest listener never reaches the host's loopback; `crew-sandbox run` executes what it is given as `agent`, not as the Lima user |
| `root` | `root.sh` | root in the guest | the ruleset, sudoers, the gate directory, no reachable port for the broker |
| `toolchain` | `toolchain.sh` | `agent`, login shell | the tools named by `--expected-tools` resolve under `/nix/store` (location only); the store has no registration errors |
| `proxy` | `proxy.sh` | `agent` in the guest | the allowlist names hosts; SNI and `Host` cannot be retargeted |
| `model` | `model.sh` | `agent` in the guest | no credential in the guest; the gateway holds the key |
| `broker` | `broker.sh` | the host | the allowlist is spelled OWNER/NAME and compared exactly; a token is minted per task, a second run cannot mint another for the same task, the run that holds it can replace it and the superseded token stops working, it sees one repository, is refused the default branch, and clones and pushes an agent branch with git |
| `headless` | `headless.sh` | the host | what the machine is set to: no idle sleep, restart after a power failure where the hardware exposes it (reported as `N/A` on Apple Silicon), SSH serving with keys only (Remote Login on and the effective configuration free of password sign-in), automatic sign-in with FileVault and its stored password, and both agents loaded under their `org.nixos.*` labels |

The gate is told what it cannot know. None of this is a property of this repository, so
`crew-sandbox check` takes it as flags:

| Input | Flag | Needed by |
| --- | --- | --- |
| the fleet's tools | `--expected-tools "pi gh"` | `toolchain` |
| the model provider's base URL | `--model-upstream URL` | `model` |
| the vault secret holding the model key | `--model-key-env NAME` | `model` |
| the GitHub App ID | `--app-id ID` | `broker` |
| a repository the App is installed on (not the one being minted) | `--other-repo OWNER/NAME` | `broker` |
| the repository allowlist, one OWNER/NAME per line | `--repos-allow FILE` | `broker` |
| the egress allowlist | `--egress-allow FILE` | `proxy`, `model` |
| the repository the guest cloned, for repository mode | `--repository OWNER/NAME` | `guest` |

A phase whose input is missing fails with the reason rather than passing over an
assertion it could not make. `broker` needs its own `--repos-allow` file: the embedded
example names a placeholder repository, and the broker refuses an allowlist whose
entries are not spelled OWNER/NAME. `broker-ruleset.json` is the ruleset the broker gate
expects on the default branch; it is applied by hand, once per repository.

`headless` is the one gate whose subject is the host rather than the guest, so it needs no
VM and is not part of `check all`: a host can run every boundary gate without being
configured as a crew host. Run it after each `darwin-rebuild switch`. Its SSH verdict
takes the effective values from `sshd -T` when `sshd` and `ssh-keygen` are present and from
`sshd-auth.sh` when they are not; it always uses `sshd-auth.sh` to expand the `Include`s and
scan `Match` blocks, and a `sshd -T` that runs and fails is a failure, not a reason to fall
back. The same line checks that Remote Login is serving.

It takes no input and changes nothing: it reads the configuration and services macOS itself
uses, so it reports on this machine rather than on a stand-in one. Most of what it reports -
sleep, restart after a power cut where the hardware exposes it, key-only SSH, automatic
sign-in - is applied by `github:kunchenguid/headless`, not here; the two
`org.nixos.crew-sandbox-*` agents are this repository's. It reports what the machine is set
to, not that the machine survives a power cut, which stays the operator's test.

The adversarial run is `crew-sandbox check redteam`, which stages
[`../redteam/redteam.sh`](../redteam/redteam.sh) instead of a gate. It is a scenario
rather than an assertion, so it lives beside these rather than among them.

A gate is a test of the boundary, not of the code that implements it. It should fail
when the boundary is broken even if every unit test passes. Gates assert capabilities —
what the guest *can* do — so a configuration change that widens access fails them.
