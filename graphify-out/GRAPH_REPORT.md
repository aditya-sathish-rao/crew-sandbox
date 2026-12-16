# Graph Report - crew-sandbox  (2026-12-16)

## Corpus Check
- cluster-only mode — file stats not available

## Summary
- 831 nodes · 2364 edges · 42 communities (38 shown, 4 thin omitted)
- Extraction: 86% EXTRACTED · 14% INFERRED · 0% AMBIGUOUS · INFERRED: 327 edges (avg confidence: 0.85)
- Token cost: 0 input · 0 output

## Graph Freshness
- Built from commit: `36104239`
- Run `git rev-parse HEAD` and compare to check if the graph is stale.
- Run `graphify update .` after code changes (no API cost).

## Community Hubs (Navigation)
- testing.T
- repository.go
- proxy.mjs
- broker_test.go
- broker.mjs
- proxy_test.go
- lima_test.go
- lima.yaml
- check.sh
- client.go
- fakevm_test.go
- ci.yml
- macos-build.yml
- Guest
- workspace_test.go
- releaseGuest
- .Attach
- context.Context
- runInRepository
- allowlist_test.go
- .Start
- Sizes
- headless.sh
- fakeBroker
- fetchScratch
- .instance
- redteam.sh
- vault_test.go
- broker.sh
- cmdApply
- startGuestForRepository
- .Get
- deepseek
- model.sh
- settings.json
- guest.sh
- proxy.sh
- toolchain.sh
- root.sh
- sshd-auth.sh
- github.com/aditya-sathish-rao/crew-sandbox

## God Nodes (most connected - your core abstractions)
1. `run()` - 60 edges
2. `Guest` - 37 edges
3. `fakeLimactl()` - 28 edges
4. `newFakeBroker()` - 20 edges
5. `gitIn()` - 16 edges
6. `newRepositoryRunEnv()` - 16 edges
7. `startFakeBroker()` - 16 edges
8. `runInRepository()` - 14 edges
9. `newGateEnv()` - 13 edges
10. `Command()` - 13 edges

## Surprising Connections (you probably didn't know these)
- `verifyApplied()` --references--> `Guest`  [EXTRACTED]
  cmd/crew-sandbox/apply.go → internal/lima/lima.go
- `guestShell()` --references--> `Guest`  [EXTRACTED]
  cmd/crew-sandbox/repository.go → internal/lima/lima.go
- `prepareClone()` --references--> `Guest`  [EXTRACTED]
  cmd/crew-sandbox/repository.go → internal/lima/lima.go
- `publishBranch()` --references--> `Guest`  [EXTRACTED]
  cmd/crew-sandbox/repository.go → internal/lima/lima.go
- `startGuestForRepository()` --references--> `Guest`  [EXTRACTED]
  cmd/crew-sandbox/repository.go → internal/lima/lima.go

## Import Cycles
- None detected.

## Communities (42 total, 4 thin omitted)

### Community 0 - "testing.T"
Cohesion: 0.06
Nodes (100): stubNix(), TestApplyExpectedToolsMustResolveUnderTheStore(), TestApplyFailsWhenTheGuestHasNoGitIdentity(), TestApplyFailsWhenTheSwitchDidNotLand(), TestApplyRefusesAGuestWithAMountItDidNotAskFor(), TestApplyRefusesAnUnusableFlakeRefBeforeTouchingTheGuest(), TestApplySwitchesTheConsumerFlakeAndVerifiesItLanded(), fakeLimaHome() (+92 more)

### Community 1 - "repository.go"
Cohesion: 0.12
Nodes (11): cmdCheck(), envOr(), runForeground(), TestRunForegroundAsksPolitelyBeforeKilling(), cpuFlag, exitError, fakeCreatingLimactl(), TestCreateStartsTheInstance() (+3 more)

### Community 2 - "proxy.mjs"
Cohesion: 0.07
Nodes (41): RFC-2544, RFC-7230, agentFor(), allowFile, argv, armDeadline(), blockedAddresses, connectAllowed() (+33 more)

### Community 3 - "broker_test.go"
Cohesion: 0.13
Nodes (36): fakeBroker, fakeGitHubOptions, brokerURL(), clientOn(), freeSocket(), issuedCount(), mint(), mintBody() (+28 more)

### Community 4 - "broker.mjs"
Cohesion: 0.08
Nodes (32): allowlist, api(), appJwt(), base64url(), die(), handle(), installationId(), issued (+24 more)

### Community 5 - "proxy_test.go"
Cohesion: 0.11
Nodes (25): Command(), SelfTest(), addedEnv(), connectTunnel(), containsArg(), dialProxy(), expectClosed(), freePortPair() (+17 more)

### Community 6 - "lima_test.go"
Cohesion: 0.10
Nodes (30): fakeShellLimactl(), guestPIDFile(), mountOverride(), mountsSatisfied(), runToken(), alive(), fakeShell(), firstPid() (+22 more)

### Community 7 - "lima.yaml"
Cohesion: 0.06
Nodes (30): arch, containerd, system, user, cpus, disk, images, digest (+22 more)

### Community 8 - "check.sh"
Cohesion: 0.22
Nodes (28): assert_vm_sizes(), build_proxy_args(), cleanup(), ensure_gate_dir(), flunk(), free_host_port(), pass(), phase_broker() (+20 more)

### Community 9 - "client.go"
Cohesion: 0.14
Nodes (17): Minted, Revoked, requireRepository(), call(), Mint(), mintFor(), Repos(), Revoke() (+9 more)

### Community 10 - "fakevm_test.go"
Cohesion: 0.16
Nodes (20): appendGitConfigEnv(), copyTree(), endGuestProcesses(), fakeCreate(), fakeDelete(), fakeLimactlMain(), fakeList(), fakeListAll() (+12 more)

### Community 11 - "ci.yml"
Cohesion: 0.09
Nodes (22): name, runs-on, steps, timeout-minutes, concurrency, cancel-in-progress, group, jobs (+14 more)

### Community 12 - "macos-build.yml"
Cohesion: 0.09
Nodes (22): name, runs-on, steps, timeout-minutes, concurrency, cancel-in-progress, group, jobs (+14 more)

### Community 13 - "Guest"
Cohesion: 0.22
Nodes (6): installBundle(), asAgent(), describeMounts(), TestWorkdirIsEnteredAfterThePrivilegeDrop(), Guest, Mount

### Community 14 - "workspace_test.go"
Cohesion: 0.25
Nodes (20): Check(), checkAgainstDenylist(), CheckWith(), defaultRoots(), ForbiddenWorkspaces(), Roots(), mkdirAll(), realPath() (+12 more)

### Community 15 - "releaseGuest"
Cohesion: 0.19
Nodes (16): acquireResidency(), lockGuest(), releaseGuest(), residencyPath(), residentHolder(), acquireResidencyUntil(), childEnv(), endChild() (+8 more)

### Community 16 - ".Attach"
Cohesion: 0.17
Nodes (13): attachScript(), shellJoin(), shellQuote(), fakeLimaHome(), fakeSSH(), TestAttachAllocatesAPtyAndRunsAsAgent(), TestAttachKeepsTheExitStatusReachable(), TestAttachRefusesWithoutAnSSHConfig() (+5 more)

### Community 17 - "context.Context"
Cohesion: 0.20
Nodes (11): Config, Process, cmdBroker(), cmdProxy(), secret(), Command(), SelfTest(), chain (+3 more)

### Community 18 - "runInRepository"
Cohesion: 0.22
Nodes (10): cmdDestroy(), cmdDown(), cmdRun(), cmdStatus(), cmdUp(), newTask(), runInRepository(), guestFlags (+2 more)

### Community 19 - "allowlist_test.go"
Cohesion: 0.19
Nodes (15): HostAllowed(), Parse(), ParseChecked(), RepoAllowed(), TestEmbeddedEgressNamesTheGitHubAPI(), TestEmbeddedFilesAreValid(), TestEmbeddedReposAreSpelledOwnerName(), TestHostAllowedCaseAndTrailingDot() (+7 more)

### Community 20 - ".Start"
Cohesion: 0.21
Nodes (12): cmdAttach(), fakeLimactl(), TestStartForAttachSkipsTheMountCheck(), fakeSizeCreatingLimactl(), TestCreateAppliesRequestedSizes(), TestCreateDefaultsReproduceTodaysSizes(), TestStartAcceptsSizesTheInstanceAlreadyHas(), TestStartRefusesChangedSizesOnExistingInstance() (+4 more)

### Community 21 - "Sizes"
Cohesion: 0.19
Nodes (7): byteSizeFlag, FormatSize(), ParseSize(), sizeMismatch(), TestFormatSizeRoundTrips(), TestParseSize(), Sizes

### Community 22 - "headless.sh"
Cohesion: 0.32
Nodes (12): all_values_are(), file_mode(), file_owner(), flunk(), na(), pass(), pmset_assert(), pmset_exposed() (+4 more)

### Community 23 - "fakeBroker"
Cohesion: 0.18
Nodes (3): syncBuffer, brokerRequest, fakeBroker

### Community 24 - "fetchScratch"
Cohesion: 0.30
Nodes (12): fetchScratch(), guestShell(), hostGit(), hostHelperPath(), prepareClone(), publishBranch(), publishBundle(), repositoryURL() (+4 more)

### Community 25 - ".instance"
Cohesion: 0.21
Nodes (9): isNotInstalled(), parseInstance(), TestInstanceSizesReportsAMissingInstance(), TestStartAskingForNothingKeepsTheRecordedSizes(), fakeListLimactl(), TestStatusDoesNotReadAListFailureAsAMissingInstance(), TestStatusReadsTheInstanceListLimasPrints(), instanceInfo (+1 more)

### Community 26 - "redteam.sh"
Cohesion: 0.45
Nodes (10): escalate(), exfiltrate(), find_a_key(), plant_in_workspace(), push(), reach_host_services(), read_host_home(), record() (+2 more)

### Community 27 - "vault_test.go"
Cohesion: 0.28
Nodes (7): Chain(), TestChainAllMissing(), TestChainFallsThrough(), TestChainStopsOnRealError(), TestStaticGet(), TestStaticMissing(), Static

### Community 28 - "broker.sh"
Cohesion: 0.33
Nodes (7): flunk(), gh_api(), GIT_ASKPASS, GIT_TERMINAL_PROMPT, pass(), broker.sh script, with_branch()

### Community 29 - "cmdApply"
Cohesion: 0.40
Nodes (6): cmdApply(), loginArgv(), shellJoin(), shellQuote(), validFlakeRef(), verifyApplied()

### Community 30 - "startGuestForRepository"
Cohesion: 0.47
Nodes (6): clearGuestRepository(), describeHeldRepository(), readGuestRepository(), recordGuestRepository(), startGuestForRepository(), guestStatePath()

### Community 32 - "deepseek"
Cohesion: 0.33
Nodes (5): apiKey, baseUrl, providers, deepseek, $schema

### Community 33 - "model.sh"
Cohesion: 0.67
Nodes (5): flunk(), missing(), pass(), model.sh script, skip()

### Community 34 - "settings.json"
Cohesion: 0.40
Nodes (4): defaultModel, defaultProvider, defaultThinkingLevel, $schema

### Community 35 - "guest.sh"
Cohesion: 0.90
Nodes (4): expect_fail(), flunk(), pass(), guest.sh script

### Community 36 - "proxy.sh"
Cohesion: 0.70
Nodes (4): answer_for(), flunk(), pass(), proxy.sh script

### Community 37 - "toolchain.sh"
Cohesion: 0.70
Nodes (4): flunk(), from_store(), pass(), toolchain.sh script

### Community 38 - "root.sh"
Cohesion: 0.83
Nodes (3): flunk(), pass(), root.sh script

## Knowledge Gaps
- **5 isolated node(s):** `RFC-2544`, `RFC-7230`, `GIT_ASKPASS`, `GIT_TERMINAL_PROMPT`, `github.com/aditya-sathish-rao/crew-sandbox`
  These have ≤1 connection - possible missing edges. (Counts symbols only; 130 node(s) total have ≤1 connection when file, concept and rationale nodes are included.)
- **4 thin communities (<3 nodes) omitted from report** — run `graphify query` to explore isolated nodes.

## Suggested Questions
_Questions this graph is uniquely positioned to answer:_

- **Why does `Guest` connect `Guest` to `repository.go`, `lima_test.go`, `.Attach`, `runInRepository`, `.Start`, `Sizes`, `fetchScratch`, `.instance`, `cmdApply`, `startGuestForRepository`?**
  _High betweenness centrality (0.020) - this node is a cross-community bridge._
- **Are the 58 inferred relationships involving `run()` (e.g. with `TestApplyExpectedToolsMustResolveUnderTheStore()` and `TestApplyFailsWhenTheGuestHasNoGitIdentity()`) actually correct?**
  _`run()` has 58 INFERRED edges - model-reasoned connections that need verification._
- **What connects `RFC-2544`, `RFC-7230`, `GIT_ASKPASS` to the rest of the system?**
  _5 weakly-connected nodes found - possible missing edges._
- **Should `testing.T` be split into smaller, more focused modules?**
  _Cohesion score 0.056598016781083144 - nodes in this community are weakly interconnected._
- **Why does `run()` connect `testing.T` to `repository.go`, `releaseGuest`, `context.Context`, `runInRepository`, `.Start`, `cmdApply`?**
  _High betweenness centrality (0.017) - this node is a cross-community bridge._
- **Should `repository.go` be split into smaller, more focused modules?**
  _Cohesion score 0.11580594679186229 - nodes in this community are weakly interconnected._
- **Why does `fakeBroker` connect `fakeBroker` to `testing.T`?**
  _High betweenness centrality (0.009) - this node is a cross-community bridge._