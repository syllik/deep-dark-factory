# M3 Real Execution Implementation Plan

Purpose: the task-by-task plan for milestone M3: real agents in real, isolated containers, driven by the daemon through `forge-local`.

Status: accepted (Issue #207, PR #213); extended by Issue #223 with the findings of the M2 milestone audit and by Issue #232 with review points and owner decision D4; made more precise on limits, requeue and provider rows by Issue #238, and on credential failures, limit events and closed reverts by Issue #245, on the repeated review of Task 28b by Issue #251, on the merged state of a change by Issue #253, on the audit before the first real run by Issue #258, on the outcomes of a forge write by Issue #226, on dependencies between tasks by Issue #229, on raises of the risk class by Issue #136, on the tier of a stored R2 result by Issue #270, on the accepted task text by Issue #228, and on the protection of source code by Issues #286 and #289; 13 of the 16 owner decisions are made, D19, D21 and D24 are open ([Owner decisions](#owner-decisions))

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking. Subagents never commit, push or change GitHub; the orchestrator session commits, opens PRs and closes Issues. Every task runs by [manual mode](../orchestrator/manual-mode.md) and the owner merges. Code follows the [code conventions](../development/code-conventions.md).

Base: `master` at `79434f2`. Every `file:line` is at that commit, unless it is marked (`81bf3b1`), the commit of the [M2 milestone audit](https://github.com/syllik/deep-dark-factory/issues/191#issuecomment-7957344670), (`65a89c2`), the commit used by Issue #232, or (`0d9dfaf`), the commit used by Issue #238. PR #203 (#200) merged later and changed `internal/daemon/{run,tick,fixing,sync,wontfix}.go`, so line numbers there may have shifted.

Short references: `spec:N` is line N of `docs/specs/2026-11-03-ddf-v1-design.md`. `daemon/` and `core/` are short for the paths under `internal/`; `store/`, `lifecycle/`, `scheduler/`, `ports/`, `publisher/` and `model/` for the paths under `internal/core/`. All are at `79434f2` unless marked.

Claim labels: **(code)** read in this repository; **(docs)** read in vendor docs or source; **(unverified)** not checked, with the task that checks it. Nothing here was run on a container host.

**Goal:** replace `sandbox-fake` and the fake agent with `sandbox-docker`, `agent-claude-code` and `agent-opencode`, so that a real task goes from intake to merge through `forge-local`, inside containers that pass the isolation probes.

**Architecture in short:**

- **Cell** = one internal network, per-cell volumes and one container per command ("step"). An agent cell also has one egress sidecar. Everything is labelled and destroyed together.
- **Egress sidecar** (`cmd/ddf-egress`): the only peer an agent container can reach. It holds the real provider credential, an API key or a subscription token, forwards to one fixed host and filters the requests.
- **One port contract** (Task 7) lands before any adapter.
- **One engine goroutine** makes every store, git and forge change; only agent runs happen beside it (Task 29a). A result is applied only after the task, the change and the pause set are read again.
- **A flagged task is never silent** (Task 42): each flag change leaves one attention record that `ddfd` prints, and one engine operation puts the task back on the conveyor by a fixed rule per cause.
- New logic goes into new packages. `internal/daemon` gets small wiring PRs in one serial lane.

**Written for** the 13 decided points as decided and the 3 open ones (D19, D21, D24) as recommended. Where an owner decision or the spike can change the plan, [Branches](#branches-what-changes-the-plan) says how.

**Verify** = the **verify** sequence of the [M2 plan](2026-11-05-m2-offline-core.md), items 1-8.

## Exit criteria mapped to tasks

[Spec §14](../specs/2026-11-03-ddf-v1-design.md#14-milestones), M3 row (`spec:652`).

| Criterion or content | Tasks | Shown by |
|---|---|---|
| Exit: one real task on a fixture repository through `forge-local`, real model, both adapters. An API key is enough for it | 5-20, 23-33, 42 | 39 |
| Exit: isolation probes pass (`security-model.md:78-88`; `spec:528`, `spec:669`: every profile, in M3 the Linux one) | 11, 12, 16-20 | 38 |
| Named M3 probes of §16 item 4 (`spec:691`) that need no credential | 18, 24, 25 | 37 |
| `claude-executor-output`, `opencode-executor-output`, the remote-settings part of `claude-config-isolation` | 24, 25 | 39 (they need a real credential) |
| `runtime-recovery` (named in `spec:692`), on Linux: a restart of the runtime or a reboot of the VM during a run | 20, 22, 30, 33, 34 | 38 |
| Content: `sandbox-docker`, base image, isolation rules | 8, 11, 12, 16-20, 22, 30 | 36, 38 |
| Content: `context` | 13, 14, 27 | 27 |
| Content: re-adoption of live runs | 7, 10, 28a, 29a, 34 | 34 |
| Content: drain on upgrade | 33, 35 | 35 |
| Content: internal events beside the tick | 28a-29b | 29a |
| Added by owner decision D4, not an exit criterion of spec §14: DDF works with a subscription login of Claude Code | 1, 2, 5, 17a, 17b, 24, 26, 37 | 37 with a dummy token; the live part by 39, only under the answer condition of "Subscription login (D4)" in [Global Constraints](#global-constraints) |
| Added by owner decision (#286), not an exit criterion of spec §14: a send limit per run, and probes that attempts to send source code out are refused | 1, 2, 7, 10, 17a, 17b, 20, 23-26, 30, 34, 42 | 37 (limit), 38 (probes) |

Re-adoption, drain and internal events are M3 content by owner decision (`.ai/decisions.md:279`, `:285`, `:292`), not exit criteria. This plan keeps them.

**Without the answer from Anthropic** (the condition is in [Global Constraints](#global-constraints)):

- **Closes:** Task 1 (its live step is recorded as not run), Task 2, all code tasks, Task 37 in both login modes, Task 38, Task 39 with API keys, every exit criterion of spec §14, and M3 itself.
- **Stays open:** the live part of the D4 row. It is never called met, in no document. Task 40 records it as open and names the Issue that carries it.
- Nothing waits for the answer. If it comes later, the live probe and the live run are done under that Issue.

**Findings of the M2 audit** (F-numbers of the audit; none is an exit criterion):

| Finding | Where in this plan | Shown by |
|---|---|---|
| F1: a flagged task without a question is silent and has no exit | 10 (stored cause), 42, 33 (prints and calls it) | 42, 33 |
| F3: profile and operator settings are read only at start | 33 | 33 |
| F4: one failing task stops the tick for the tasks after it | 29a | 29a |
| F6: agent text in the daemon log | #224, in M2, before Tasks 24 and 25 | #224 |
| F7: recovery destroys cells its store does not know | 7 (contract), 8, 12, 33; the store side is an M5 question | 7, 12 |
| F9: the task text is read again for every brief | done in #228, before `forge-github`; 14 takes the accepted text as an input | #228, 14 |
| F10: the fakes are kinder than reality | 7 (strict `Run`), 43 (failing fakes, crash matrix), 36 (test time limit) | 7, 43, 36 |
| F12, scratch part | 31 | 31 |
| F2, F8 | done in #226, before `forge-github`; not M3 work | - |
| F5, F14 (#227); F13 and the rest of F12 (#50) | not M3 work, see [point 4](#4-what-moves-out-of-m3) | - |
| F11 (#229) | decided per item in [spec §14.2](../specs/2026-11-03-ddf-v1-design.md#142-documented-behaviour-without-code): dependencies in 29b, the rest in M4 | 29b |

## Global Constraints

All M2 constraints apply: English only; no secrets, addresses or host names of real machines; no model names; one Issue = one branch = one PR; the owner merges; target below ~600 changed lines without `go.sum`. Additions:

- `go.mod` and `go.sum` change only in Task 8 (and in a later registry task).
- Docker tests are normal `go test` files that skip unless `DDF_DOCKER_TESTS=1`. A skipped test is never evidence.
- The sandbox never passes a host path to the runtime and never mounts the runtime socket into any container it creates.
- Real credentials are never read, typed or printed by a session. Tests use generated dummy values.
- A forbidden file (`.github/workflows/ci.yml`, Task 36) needs the owner's authorization for that exact path, and the session itself makes the edit.
- Fabro is a research reference only: nothing copied, no dependency.
- Container images are built and tested for amd64 only. The static binaries keep their cross-builds for linux and darwin on arm64 and amd64 (`spec:93`).
- **Subscription login (D4).** The rules for a login with a Claude subscription; other sections link here.
  - An API key is the default login. A login with a Claude subscription is an explicit operator setting, off by default, for `agent-claude-code` only, never for opencode.
  - The CLI runs unmodified. DDF forges no header, client name or system prompt, offers no Claude.ai sign-in, ships no token, and uses one subscription login, never several.
  - The real token (made with `claude setup-token`) lives only in the secrets directory, the daemon and the sidecar of a run. The one exception is the probe proxy of Task 1 Step 11, which follows the same rules. There is no CONNECT tunnel and no TLS interception for it.
  - **The answer condition:** no run sends a real subscription token through the sidecar until Anthropic has answered in writing that this is allowed. The owner sends the question and records the answer in #234. After that each live run still needs the owner's go-ahead. Until then this login is tested only with a generated dummy token against a local scripted provider, and live runs use an API key.
- **Source code (#286).** M3 connects only the fixture project. The order after it is DDF itself, whose code is public, and last a project with private code, not before the conditions of [security-model.md](../operator/security-model.md#before-a-private-project) hold. No test, probe or run of M3 uses private code.

**Test environments** (D1). Both are dedicated VMs on the owner's x86_64 Linux server. This plan and all evidence use only these names:

| Name | What | Used for |
|---|---|---|
| `linux-amd64` | a dedicated x86_64 VM | rootful and rootless Linux, Docker tests before CI has them, rehearsal, exit run |
| `linux-small` | a dedicated x86_64 VM with 1 vCPU and 1-2 GB | stands in for the weak host: limits, memory, minimum host, build time, the full probe set |

- **Deviation from the spec:** [spec §14.1](../specs/2026-11-03-ddf-v1-design.md#141-v1-acceptance) (`spec:662`) asks for an arm64 host and an arm64 VM. By owner decision (D1) this plan deviates from it and uses x86_64; ARM is added later. In the same way it moves the colima probes that `spec:692` puts in M3 to M5 (D14). This holds until Task 2 merges, which changes the spec.
- Nothing of DDF runs on the server itself: no container, probe, daemon, firewall rule or runtime restart. Everything stays inside a dedicated VM with fixed CPU, memory and disk limits.
- The VMs have no route to the server's own services or to the owner's private network beyond what administration needs. The owner sets this up when a VM is created.
- Probes of "the host", "private ranges", "metadata" and "another cell" aim at listeners made for the test inside the test environments, never at other machines or services of the owner.
- Creating a VM, or any change on the server, needs the owner: the owner does it or authorises it in chat.
- Evidence names the environment by the names above, with versions; never a host name, address, account name or other workload.

## Design choices

### 1. One proxy design: an egress sidecar per cell

One sidecar container per cell, compared here with one shared proxy.

| Need | Sidecar per cell | One shared proxy container |
|---|---|---|
| Egress policy | fixed at start, dies with the cell | must be changed live for every run |
| Provider key | one key, for one run | all keys in one place, reachable by all cells |
| Run identity | the network itself: only one cell can reach it | needs per-run authentication for every request |
| Daemon restart | a sibling container; keeps running | same |
| Fit with §8.4 | "egress per run" (`spec:537`) literally | needs a rule that joins it to every cell network |
| Cost | one small container per run (memory **unverified**, Task 1) | less memory |

How it works:

- **Isolation basis.** The cell network is created `--internal` with gateway mode `isolated`. Docker then assigns no address to the bridge **(docs)**. dockerd no longer forwards external DNS from internal networks since 23.0.11, 25.0.5 and 26.0.0-rc3 **(docs; the advisory lists no exceptions, Task 1 tests it)**.
- **Provider.** The agent container gets a base URL on the sidecar and a per-run token. The sidecar checks the token, puts the real credential in its place and forwards to one fixed host. There are two login kinds and one sidecar:
  - **API key** (default): the sidecar checks the per-run token, removes every client credential header (`Authorization`, `x-api-key`, `Proxy-Authorization`, `Cookie`) and sets exactly one, the header of this login kind with the real key (Task 17b Step 1). Claude Code gets `ANTHROPIC_BASE_URL` plus the per-run token as gateway credential **(docs)**; opencode gets `provider.<id>.options.baseURL` **(docs)**.
  - **Subscription** (Claude Code only, [Global Constraints](#global-constraints)): the container gets `ANTHROPIC_BASE_URL` and the per-run token as `CLAUDE_CODE_OAUTH_TOKEN`. The sidecar checks it, removes the same client credential headers as for an API key and sets exactly one, `Authorization` with the real token (Task 17b Step 1). The CLI itself sends the OAuth beta value; the sidecar passes it on unchanged and never adds it. This was seen locally with CLI 2.1.355, a made-up token and a scripted server ([decision comment](https://github.com/syllik/deep-dark-factory/issues/234#issuecomment-7959283968)). Whether Anthropic's server accepts the replaced token is not tested.

  No TLS interception and no general proxy: it is a small reverse proxy.
- **The provider itself is a way out.** With a valid run token, a hostile process can send its own request. On the normal inference path the provider can then fetch a URL or call a server named in the request **(docs)**: `web_fetch` and `web_search` (no beta header needed), the MCP connector (`mcp_servers`), and images given by URL. So filtering path, method and headers is not enough. The sidecar parses the body and **allows only what the CLIs need**: known top-level fields, the routed model, and client-side tools. It refuses everything else, URL sources included.
- **Gate and check cells** get no sidecar and so no egress at all, because M3 refuses a project with `registries` (D5).
- **Denials** apply to the address actually dialled, whatever the configuration says: loopback, private, CGNAT, link-local, metadata, multicast, all IPv6 (#121).
- **Second line.** The sidecar joins one outbound network and parses input from hostile code, so its own dialler must not be the only barrier. Container-to-container traffic on that network is off (Docker allows it by default **(docs)**), its listener binds to the cell network only, and firewall rules on the outbound network block the host and private ranges.
- **How the key reaches the sidecar.** This point and the next two hold for an API key and for a subscription token. Over standard input at start, into memory only: never an env value, label, file or argument. `docker cp` cannot write to tmpfs mounts **(docs)**. No restart policy: a dead sidecar has no key, so the run fails closed.
- **Deadline.** The sidecar stops serving at the run's deadline and exits, and the agent step runs under its own time limit. Both hold when `ddfd` is down.
- **Send limit per run (#286).** The sidecar counts the bytes it sends to the provider in one run: request line, headers and body of every forwarded request, retries and repeated context included. Responses and refused requests do not count. A request is counted before it is sent, also when several run at once, and a failed send is not given back. With the count, and before the first byte goes out, the sidecar writes one event of the kind `sent` with the total so far. Every other event carries the total too, also that of a refused request, and the first event, a `sent` event with total 0, is written before the sidecar serves (#292). So the newest line always holds the total, whatever older lines the bounded log has dropped. The last total of the report is the only source for the bytes a run sent (#289). A report without any total counts as one that cannot be read, never as 0. The request that would pass the limit is refused as a whole. The sidecar then writes one event of the kind `send-limit` as its last line, closes every connection and exits, so the key is gone too. The run ends as failed, a valid result included; what follows is in Task 26 Step 3. The limit is `limits.maxSendBytesPerRun` in `routing.yaml`: a product default from the measurement of Task 1, which the operator may lower or raise; it cannot be switched off, and a project cannot set it. It is one limit for all roles and holds per run, not per task. The size limit of one request stays beside it: that one refuses a single request and does not end the run. Token counts come from the CLI after the fact and are never used for the limit. It bounds how much can leave; it does not stop a small leak.
- **Daemon restart.** The sidecar keeps the token hash and the key, so an adopted run needs no new token. If `ddfd` dies during hand-over, the sidecar is not healthy and recovery destroys the cell.
- **Signals.** The sidecar reports decision, upstream status, reset time, the kind of limit it was told (the whole login or one model family) and the bytes sent so far, never headers or bodies. Its own refusals are a separate kind, so a hostile run cannot fake a provider `credential` failure and pause the factory.

**Trust change accepted (D3):** a real API key or a real subscription token leaves the `ddfd` process and lives in a DDF-built sidecar for one run. Today the control plane alone holds the secrets (`spec:95`, ADR 1). The subscription login does not change the shape of the sidecar, so D3 does not go back to the owner.

**Missing today:** nothing maps `provider` in `routing.yaml` to a host, an API format or a header form. An entry has only `adapter`, `provider`, `model`, `effort`, and the schema refuses other keys (`schemas/routing.json`). Task 17a adds a `providers` table, which also names the login kind. The body filter is per API format, so M3 ships **one format** (D4).

**Registry filter, for when it is built (D5):** TLS termination in the sidecar with a per-cell CA, not per-ecosystem mirrors. `registries` is a list of bare host names (`schemas/project.json:40-48`), so DDF cannot tell npm from PyPI; mirrors would need a schema change and rewriting per ecosystem. Client support for the custom CA is **unverified**.

**Spec lines that must change (all in Task 2):**

| Line | Today | Change |
|---|---|---|
| `:78` | agent port `run(…)` | adds resume and a transcript; the credential is more than a value |
| `:79` | cell = "container plus any volume or network" | adds the sidecar; start, wait, probe, destroy one cell |
| `:91` | trusted code = daemon + adapters on the host | plus the egress sidecar |
| `:95` | control plane holds the secrets | one provider key or subscription token per run may live in that run's sidecar |
| `:103`, `:154`, `:561` | an interrupted run is discarded; leases open | re-adoption; no lease returns |
| `:213` | an owner answer resumes a task from `needs-owner`; nothing says how a flag without a question, `hold` or `failed` ends | the attention record and the requeue rule per cause (Task 42) |
| `:454` | an entry names a provider; only this name is compared | a `providers` table with host, API format, login kind and the name of its secret; two rows with the same host are one provider for `r2DifferentProvider`; the key `limits.maxSendBytesPerRun` (#286) |
| `:456` | a rate limit cools one entry | a limit of a login cools every entry of that login, or those of one model family |
| `:463`, `:483`, `:491` | result always from `/out/result.json` | read-only roles return it as the final message |
| `:469`, `:538` | per-run token "with no port change", valid against a "control-plane endpoint"; `:469` leaves subscription tokens that cannot be proxied visible in the container | valid only against the cell's sidecar, for a key and for a subscription token; the port does change; the exception of `:469` for subscription tokens is removed |
| `:481` | adapter delivers the credential as environment | the per-run token plus base URL, in the variable of the login kind; never the real key or token |
| `:488`, `:489` | `credential` from authentication signals of the CLI; `rate-limited` from any HTTP 429 | both only from an upstream status that the sidecar reported for this run, `credential` also from the check before the cell exists; the same signal in the stream alone is `fatal`; a run that ended with a valid result has no class (Task 24 Step 2). Two exceptions: a run that reached its send limit is `fatal` with a marker (#286), and a run whose egress report cannot be read is `fatal` with another marker (#289). The same in the failure mapping of `routing.md` and the error tables of `agent-*.md` |
| `:527` | one container per run | one container per step, sharing the cell's volumes |
| `:528`, `:669` | no route to private ranges, "DNS excepted" | the only exception is the cell's own sidecar; no external DNS |
| `:529` | probes before every container start | host check and a fast set in the new cell every time; the full set at most 24 h old (D8) |
| `:534` | Linux mechanism open | isolated network, sidecar, second line; rootful or rootless from Task 1 |
| `:535` | colima firewall is the way to "no route"; containers reach the internet | the isolated network is first; the firewall is the second line |
| `:537` | registries reachable; each profile's own mechanism | the sidecar on both profiles; a project with `registries` is refused until the filter lands; the send limit per run (#286) |
| `:539` | exact values loaded into the container | also the real key or token held by the sidecar |
| `:557`, `:559` | what a pause does to running work is not said | the rule of D25; a runtime that does not answer, or a kill that fails, gives a run no outcome, and `runtime` lifts only when no such run is left (#292, Task 30) |
| `:561` | recovery destroys every resource whose task the store does not know | only resources of its own DDF instance (Task 7) |
| `:565` | a forge error fails closed with backoff | an error in the step of one task does not stop the others; the limit of Task 29a; reads for the whole tick still fail closed |
| `:572` | sanitized CLI output | names the transcript (#122) |
| `:623` | sensitive paths | adds `cmd/ddf-egress/**` and the paths of D16 |
| `:654` | M5 row: acceptance on a small always-on arm64 Linux host | a small x86_64 Linux host or VM with 1 vCPU and 1-2 GB; arm64 later. The colima profile's probes of §16 item 5 belong to this row |
| `:662` | acceptance on a small arm64 host; development and probes in a Linux arm64 VM with 1 vCPU and 1-2 GB | both on a small x86_64 Linux host or VM with 1 vCPU and 1-2 GB; arm64 later |
| `:676-679` | credential, egress and IPv6 risks | rewritten: no real provider key or subscription token in an agent container; the exception of `:676` for subscription tokens that cannot be proxied is removed; IPv6 off; the provider's server-side tools named, with what the filter does not cover; what is weaker for a subscription login: possible suspension of the account, a limit that stops every entry of the login, perhaps no account switch as second line ([Risks](#risks) 4, 19 and 20); the bullet on source code gets the wording of Task 2 Step 7 |
| `:692` | §16 item 5: `vm-firewall-reapply`, `runtime-recovery` and `coexistence` are M3 probes | the colima probes are M5 probes; `runtime-recovery` also runs in M3, on Linux |

The same text is mirrored in `security-model.md:30-32, 52, 78-88, 94-97`, `identity.md:62-67`, `routing.md:59-88`, `sandbox-docker.md:3, 27-32`, `agent-*.md:19` and `docs/operator/setup.md:78` (`65a89c2`; it repeats the exception for subscription tokens). They change in the same PR.

### 2. One port contract, owned by Task 7

Sandbox port v2 and the agent port change land in one PR, before Tasks 11, 22, 23, 24 and 25. Shape (final names in the PR):

```go
// sandbox.go
type CellSpec struct {
	Key model.TaskKey; RunID string
	Image string              // "" = base image
	WorkspaceReadOnly bool
	Limits CellLimits         // a zero field is an error (enforced from Task 9)
	Network NetworkRules      // stays; sandbox-docker refuses a non-empty list in M3
	Provider *ProviderAccess  // sidecar only: host, API format, login kind, model, run token, real key or token, send limit
	Deadline time.Time
}
type Cell struct { ID, ProviderURL string }
type CellRun struct {
	Step string               // "agent", "patch", "verify-0"; unique in the cell
	Argv []string; Dir string
	Env []EnvVar; SecretEnv []SecretEnvVar
	Stdin []byte
	Timeout time.Duration     // must be > 0
}
type CellRunOutcome struct { ExitCode int; TimedOut, OOMKilled bool; StartedAt, FinishedAt time.Time }

StartRun(ctx, cellID, CellRun) error
WaitRun(ctx, cellID, step) (CellRunOutcome, error)       // also for a cell of an earlier daemon
ReadOutput(ctx, cellID, step, stream, w, maxBytes) (truncated bool, err error)
EgressReport(ctx, cellID) ([]EgressEvent, error)         // Kind: refused-by-sidecar | sent | upstream | send-limit
GetFiles(ctx, cellID, names, maxBytes) (…)               // an oversize file is an error
ListCells(ctx, filter) ([]CellInfo, error)               // own instance only; by labels, run ID among them
DestroyCell(ctx, cellID) error                           // own instance only; verified

// isolation.go
type Isolation interface {
	Check(ctx) (IsolationStatus, error)
	Reapply(ctx) (IsolationStatus, error)
	RestartRuntime(ctx) error
	Probe(ctx, set ProbeSet, cellID string) ([]ProbeResult, error) // cellID "" = own throwaway cell
}
var ErrCellRefused error                                 // the guard refused; carries the pause reason

// agent.go
Run(ctx, AgentRunRequest) (AgentRunResult, error)
Resume(ctx, AgentRunRequest) (AgentRunResult, error)     // collect an already started run
// AgentRunRequest gains Transcript io.Writer
// AgentRunResult and AgentFailure gain StartedAt, FinishedAt (of the agent container)
// AgentFailure gains the scope of a limit: this entry | one model family | the whole login
```

Points the contract settles:

| Point | Contract |
|---|---|
| Output | `ReadOutput`. A writer held by the cell run is lost on restart |
| Transcript | a writer in the run request: the shared runner calls `ReadOutput` and copies it to `Transcript` on success, failure and resume; the daemon owns the writer |
| Several commands per cell | a `Step` name; without it wait and output are ambiguous after the patch step |
| Read-only workspace | in `CellSpec`: mounts are fixed when the container is created |
| Provider key | the credential source returns what goes into the container plus an opaque `ProviderAccess` that the adapter passes on |
| Who destroys the cell | the daemon, after the result is stored and published. Otherwise a restart could not read the patch again. The runner destroys only a cell whose agent step never started |
| Values to redact | the values the credential source hands out during the run are recorded in memory (#211); per-run tokens also carry a fixed prefix added to the redaction patterns. Nothing secret is stored. After a restart nothing is recorded, so a resumed run fails closed until its values come through the credential source again |
| Instance | A sandbox is opened for exactly one DDF instance ID and puts it on everything it creates. Listing, kill, destroy and teardown by task key see only that instance; an empty ID is an error. So recovery cannot reach the cells of another `ddfd` or of a Docker test on the same runtime. The ID outlives a restart (Task 33); each Docker test run uses its own. It is not the runtime's instance ID of Tasks 10 and 20 |

Also in the contract: `RoutingEntry.Adapter`; usage on `AgentFailure`, with cache tokens and cost; the bytes sent in the usage of a result and of a failure, where unknown is a value of its own and never 0 (#289); the scope of a limit on `AgentFailure` (this entry, one model family with the provider's word for it, or the whole login), because only the adapter sees it and Task 26 needs it; a distinct invalid-result marker, so that the one retry of §5.3 can happen. Also a distinct send-limit marker on `AgentFailure`, with the bytes sent and the limit, so that the daemon neither repeats the run nor takes it for another failure (#286). A second marker says that the egress report could not be read, so that the daemon takes the failure neither for an invalid result nor for a timeout (#289). Last, an error for a runtime that does not answer. It is no `AgentFailure`, so an outage gives a run no outcome (#292, Task 7 Step 3).

**The isolation guard is a decorator over `ports.Sandbox`.** Cells are created in three places the engine cannot see into: the agent runner, `LocalGate` (`publisher/gate.go:64`) and `forge-local`'s check loop. So the engine cannot probe "before each start" itself. The decorator (Task 22) checks the host before `CreateCell` and runs the fast set between `CreateCell` and the first `StartRun`. All three callers get the wrapped sandbox (Task 30). It never writes the store: it compares with a baseline the engine gave it and returns `ErrCellRefused`; only the engine re-applies rules, stores a baseline or sets a pause.

### 3. The daemon lane: one serial order

Sixteen PRs touch `internal/daemon`. They merge in this order:

| # | Task | Why here |
|---|---|---|
| 1 | 3: #168 re-run a reverted task | needs nothing from M3; fills the lane while Tasks 1 and 2 run |
| 2 | 4: #169 review and merge the revert | reuses the change lookup of Task 3 |
| 3 | 7: contract (compile fixes only) | after Task 3, which edits `run.go` |
| 4 | 9: callers on the new port | sizing and teardown need cells, not resources |
| 5 | 26: failure classes and fallback | |
| 6 | 27: briefs and Planner tier wired | other files than 26, so they run side by side |
| 7 | 28a: run start and finish, finish rule | |
| 8 | 28b: stored steps instead of in-memory loops | |
| 9 | 29a: **runs beside the tick**, events | **sole owner of "runs do not block Tick"** (Tasks 34 and 35 need it) |
| 10 | 29b: admission for every run (#87) | parallel runs without admission would overload the host |
| 11 | 42: requeue and attention records | touches every place that sets a flag, so it needs the lane alone; after 29b, because a requeued task asks for admission; before the rehearsal |
| 12 | 30: guard, credentials, run log, pause rule | |
| 13 | 31: teardown | |
| 14 | 32: limits and capacity | |
| 15 | 34: re-adoption | Task 33 (`ddfd`; in the daemon only `settings.go`, `engine.go`, `loop.go`, `pause.go` and `wire.go`) runs beside it |
| 16 | 35: drain | |

Task 43 adds only new test files, one of them in `internal/daemon`, so it is not a lane item.

#202 and #201 are not here: the owner put both in the current M2 wave (#191, 2026-12-22).

**What happens when a run ends.** The world may have changed during a 3 h run, and a finish event does not pass through the pause check of `Tick` (`daemon/tick.go:108-111`). `UpdateTask` overwrites state and flags without comparing them (`store/tasks.go:18-19`). So:

1. The engine reads the task, the change and the pause set again.
2. It applies the result only if the state is the one stored at start, there are no flags, and the change number and head are the same. One more state is accepted: `publishing`, when this run is the task's latest Executor run and its row is still `running`, because the task moves there before the local gate starts (`daemon/fixing.go:222`). Otherwise the run is stored as discarded and its result is dropped.
3. While any pause reason is set, it starts no cell and makes no forge write. The result waits in its cell.
4. On `security`, running agent cells are killed and their results are dropped, waiting ones included. The final read of Task 23 Step 5 still follows the kill, once the kill has succeeded (for a kill that fails see Task 30 Step 3): a run with a `send-limit` event, or with a report that cannot be read, keeps that failure and is not repeated (#289).
5. The run row stays `running` until its result is applied. A restart can then still find the result in the cell.
6. A local gate that was cancelled, or whose cell the guard refused, means "not applied yet": no flag, the row stays `running`, the result stays in the cell. Today every `publish` error sets `needs-owner` (`daemon/fixing.go:227-232`).

Point 3 and point 4 follow the recommended option of D25. Changed settings (Task 33) count like a pause in points 1 and 3.

**Kept out of the daemon package, with low risk.** These are new packages with narrow inputs; no existing code moves:

- briefs → `internal/core/brief` (14);
- entry choice → `internal/core/routing` (5);
- isolation guard → `internal/core/isolation` (22), wired once in `wire.go`;
- per-run credential → `internal/core/credential` (17a);
- run log → `internal/core/runlog` (15);
- CLI-in-cell flow → `internal/core/agentcell` (23);
- lock, clock, IDs, secrets → `internal/adapters/**` (6).

Teardown becomes a **sweep** at each tick ("which finished runs and tasks still have a cell?") instead of hooks in `merge.go`, `closed.go` and `run.go`. It touches fewer files and retries by itself. Cost: a cell can live up to one tick longer.

**Not worth splitting now:** `run.go`, `fixing.go`, `sync.go`, `review.go`, `revert.go`. They are methods on `*Engine` that share private state, `apply` and `publish`. Moving them while Tasks 28a to 29b change them would be the risky refactor to avoid.

### 4. What moves out of M3

| Moves | To | Why it is not needed |
|---|---|---|
| Access to package registries, with its fetch-only filter | M5, before any project with `registries` runs | not in §14 M3 and not in the isolation probe list (`security-model.md:78-88`); the fixture installs nothing. Until then DDF **refuses** such a project at start (Task 9). #120 asks for M3 and stays open: D5. A private project that needs downloads does not run before this filter exists (#286) |
| A second provider API format | after M3 | each format needs its own request filter: D4 |
| A live run with a subscription login, if Anthropic has not answered by Task 39 | its own Issue after M3 | the answer condition of "Subscription login (D4)" in [Global Constraints](#global-constraints); no exit criterion of spec §14 needs it |
| Starting no new run when a subscription is near its limit | M4 at the earliest | cooling (Task 26) is enough for M3 |
| Adaptive sizing table, operator capacity override (#34) | M5 | M5 acceptance is the weak host (`spec:650-672`). M3 keeps fixed, measured limits, live-cell counting and the disk floor |
| `--drain=wait` | M5 | useful only for an upgrade that changes the cell contract; the first real install is M5 |
| 30-day deletion of run logs | M5 | no log is that old in M3 |
| Moving `redact.go` to its own package | dropped | `NewRedactor` is already exported; the move only adds risk in Publisher code |
| CI log text in the ci-fix brief | M4 | `ports.Check` has no text (`ports/forge.go:93-96`); its real shape comes with `forge-github` |
| The colima profile, with its probes `vm-firewall-reapply`, `runtime-recovery` under launchd and `coexistence` | M5 | D14 (decided): M3 has no Mac among its test environments, and §14 lists the profile in M5 |
| ARM: arm64 images, an arm64 test host, arm64 acceptance | later, no milestone fixed | D1 (decided): M3 is written for x86_64 |
| Building a project's `image` | M5 design task | M3 refuses a profile with `image` (D12) |
| VM per run (#149), stronger runtime key, opencode 2.x | after M3 | D6 (decided) |
| Unknown outcome of a forge write (F2, F8) | done in #226, before `forge-github` | a write is applied, proven not applied or unknown; every tick reconciles an unknown one. Task 42 never guesses one |
| Steps that wait forever without a flag, two rules for passed checks (#227: F5, F14) | the M4 entry at the latest | a record does not disappear from `forge-local` by itself |
| Task text stored at intake (F9) | done in #228, before `forge-github`; the GitHub side of the contract is M4 | every brief uses the accepted text, and a changed text asks the owner. What M4 must build is in [forge-github.md](../adapters/forge-github.md#intake-and-answers) |
| Documented lifecycle behaviour without code (#229: F11) | M4, except dependencies (Task 29b) | decided per item in [spec §14.2](../specs/2026-11-03-ddf-v1-design.md#142-documented-behaviour-without-code) |
| One store for several projects (F7) | M5, a question to settle before a second project is connected | `ListTasks` has no project filter (`daemon/closed.go:19-36`, `daemon/revert.go:78`), so two engines on one store would meet each other's tasks: with `forge-local` the read of a foreign task's state is an error and ends the tick (#253). M3 runs one project |

Kept, because an exit criterion or a named M3 probe needs them: the hermetic CLI probes, the run log (opencode `UnknownError` needs its stderr, `spec:491`).

**Tasks 3 and 4 (#168, #169).** D2 puts them first in M3, and this plan keeps them there. Nothing in the exit run needs them, and Tasks 7 and 9 depend on them mainly through shared files. The M2 audit advises moving them behind Task 29b or to M4, because Tasks 28a to 29b rewrite the files they edit. **Open question to the owner:** keep D2 or change it? Until the owner decides, D2 holds. What a move would mean: they are not on the critical path (they run beside Tasks 1 and 2), so it saves no wave. Behind Task 29b they would add two waves. In M4 they would free two places in W1 and W2; Task 10 then adds the change number of a run, and Task 42 the answer path of a reverted task.

### 5. Engineering choices made here

These are not owner decisions. Each goes into the task's Planner result as an `AGENT-DEFAULT`, and a reviewer can challenge it.

| Choice | Reason | Cost |
|---|---|---|
| One container per command, not `exec` into one | exit code and OOM flag survive a restart; the patch step runs when no agent process is left | a service started by one verify command is gone in the next |
| Read-only roles return one JSON object as the final message | same method for both CLIs, no write tool | the runner must find exactly one object |
| `providers` table in `routing.yaml` | opencode can call any provider, so hosts in code would need a release for each | one more operator setting that must be right |
| Exit run: the same task once per adapter in all roles, plus the fallback run | a mixed task leaves half of the pairs untested | about twice the model cost |
| `moby/moby/client`, not the `docker` CLI | typed state, no parsing | about 25 more modules, a v0.x API |
| Sidecar proxy on the standard library (`httputil.ReverseProxy`) | the process that holds the key stays small | `goproxy` comes only with a branch that needs it |
| Rootless on Linux if Task 1 passes every probe and limit on both `linux-amd64` and `linux-small`, else rootful | the spec leaves this to the spike (`spec:499`); with rootful, the socket `ddfd` holds equals root | rootless is one more setup path. If it fails, the owner gets the result before Task 2 |
| Claude Code: the `stable` release at implementation time; opencode 1.19.6 | newest supported line of each that needs no new isolation work | 1.x may stop getting fixes; decide on 2.x before M5 |
| The local gate and `forge-local` checks still block the engine, with a timeout | moving them out is a second concurrency change | a slow verify delays other tasks and drain |
| Disk: a free-space floor and a size check each tick, no quota driver | quotas rule out common hosts | a fast writer can fill the disk between two checks |
| A minimal `ddfd` for one project in M3 | drain cannot be shown without a process | - |
| Package name `internal/core/brief` for the `context` module | `context` clashes with Go's package | one line in spec §4.1 |
| Changed settings: `ddfd` stops acting and opens the engine again with the new ones (Task 33) | `forge-local` and the Publisher also hold copies (verify commands, registries, template), so reading the profile at each use would miss some | a change of a config file costs one reopening |
| A task is flagged after 5 failed steps in a row, counted in memory. After 5 ticks in which at least two tasks were stepped and all failed, with no successful step in between, one global event is stored and no task is flagged (Task 29a) | about five minutes at a 60 s tick; long enough for a short fault | a restart starts the count again |
| In M3 the owner requeues with the one-shot command `ddfd requeue <task>`, which takes the instance lock (Task 33) | no control channel into the running daemon before the `ddf` CLI of M4 | the daemon must be stopped for a moment |
| Attention records go out through the `Notify` port; `ddfd` gives it a printer (Tasks 42, 33) | the port exists and has no caller; `notify-cli` can replace the printer in M4 | after a restart the open flags are printed again |
| A forge write that reconciliation could not prove needs the owner's word, applied or not applied, for that one intent; never for a merge (Task 42) | reads do not always give a proof, for example when a branch is at an unexpected SHA ([lifecycle](../concepts/lifecycle.md#store-and-intents)) | a wrong statement can repeat or lose one write |
| At the send limit the sidecar exits and the run fails, also with a valid result (#286) | nothing more can leave, and a hostile run cannot hide the event behind a result | a long honest run can lose its work; the owner raises the limit or splits the task |
| The DDF instance ID is random, made at the first start and kept in the data directory (Task 33) | it survives restarts and names no host | a copied data directory copies the ID |

## Branches: what changes the plan

| If | Then |
|---|---|
| **Task 1: a CLI does not work with the base URL alone** | API key login only: Task 8 adds `elazarl/goproxy`; Task 16 adds a CONNECT path to the one allowed host, with a check that the TLS server name matches. The body filter cannot see inside that tunnel, so D3 and D4 go back to the owner first. For the subscription login there is no CONNECT: that login is then not built further, and D4 goes back to the owner |
| Task 1: rootless fails a probe or limit on `linux-amd64` or `linux-small` | a failure on either means rootful; report before Task 2 |
| Task 1: files cannot be copied into a never-started container | Task 11 uses a started helper that reads a tar stream on standard input |
| Task 1: only the owner can place the Linux firewall rules, but the daemon can **read** them | the owner installs them so that they survive a restart. The daemon reads the fingerprint and probes from a plain container. Its "re-apply" becomes "read and probe again", which passes when the rules are intact. Missing rules after a restart are `runtime` until the owner acts; missing rules without a restart are `security`, as in §8.4 |
| Task 1: firewall rules cannot be placed, or the daemon cannot read them, on the outbound network of the chosen Linux runtime | no second line there; it becomes a named accepted risk in §15, and D3 goes back to the owner |
| Task 1: the key cannot be handed over standard input without a trace | try a stream into the already started sidecar; if that leaves a trace too, Task 17b stops and D3 goes back to the owner |
| Task 1: a finished container or its output does not survive a runtime restart | re-adoption covers a restart of `ddfd` only; after a runtime restart runs are discarded, as today, and cost budget. A cell that is still there but whose egress report cannot be read follows Task 34 Step 1 |
| Task 1: `isolated` networks leak on a runtime | firewall rules per profile become the first line; at least one more task |
| Task 1: CLI and sidecar do not fit in 1 GB, measured on `linux-small` | the minimum host in Task 32 goes up |
| D4: no answer from Anthropic | see "Without the answer from Anthropic" in [Exit criteria](#exit-criteria-mapped-to-tasks) |
| D4: the answer is no, or it sets a limit that the design breaks | no real token is used, the operator setting is refused again, D4 goes back to the owner, and M3 goes on with API keys |
| D4: the live probe (Task 1 Step 11) shows that the server refuses the replaced token | the same as for the answer no; nothing is changed to imitate the client |
| The owner wants a second provider API format in M3 | Task 17b gets a second filter and probe set; likely one more PR |
| D5 = registry access in M3 | `goproxy`, a per-cell CA and a registry task between 19 and 20; Task 9 does not refuse `registries`; gate and check cells get a sidecar |
| D25 = kill on every pause | Task 30 kills on any reason; no result waits in a cell; every pause costs a run of the budget |
| D25 = finish and publish during a pause | not planned: it would publish work made while the host is suspect |

## Tasks

Risk classes follow the profile in `docs/orchestrator/manual-mode.md`. **Raise** = the rules give a lower class, but the Planner should propose `sensitive`.

Task numbers are stable names, not the order; the order is in [Waves](#waves-and-critical-path). Tasks 17, 28 and 29 are split into a and b. Number 21 is unused, because the colima profile moved to M5. Tasks 42 and 43 were added by Issue #223 after the M2 audit.

**Before the first task:** #200, #201, #202 and #204 are merged, and the M2 exit review (#199) and the milestone audit at `81bf3b1` are done. #224 (redaction of the daemon log) and M2 Task 14 (#225) are merged too, so nothing is still needed. #224 changed files named below, so line numbers there may have shifted.

### Task 1: Probe spike

**Files:** Create `docs/research/2026-12-m3-sandbox-facts.md`. Scripts stay outside the repository.
**Risk class:** `docs`. **Depends on:** the test environments of D1.

- [ ] **Step 1:** On rootful and rootless Linux, each on `linux-amd64` and on `linux-small`: an internal, `isolated` network. From a container try the host, bridge gateway, another cell, private ranges, metadata, IPv6 and external DNS. "The host" is the test VM; the host, private-range, metadata and other-cell targets are listeners made for the test ([Global Constraints](#global-constraints)).
- [ ] **Step 2:** Rootless, in both environments: memory, CPU and pids limits (documented only for cgroup v2 with systemd **(docs)**).
- [ ] **Step 3:** The second line: container-to-container traffic off, and firewall rules on the outbound network, on each runtime and in both environments. Test them from a plain container placed on that network, not through the sidecar. Record for each runtime who can **place**, **read** and **remove** the rules: the daemon or only the owner, and whether they survive a restart. Test this as the unprivileged user `ddfd` will run as, because root inside a test VM would hide the answer.
- [ ] **Step 4:** Archive copy into a created, never started container whose target is a volume. The `docker cp` page lists user-created mounts among paths it cannot copy **(docs)**.
- [ ] **Step 5:** Hand a dummy key to a sidecar over stdin; check it is absent from inspect, logs and disk; kill the client, then check that the sidecar still serves and still stops at its deadline.
- [ ] **Step 6:** Kill and restart client and runtime during a run; runtime restarts only inside the VMs. Record what survives: state, `OOMKilled`, start and finish times, output, instance identifier.
- [ ] **Step 7:** Output retention: the `json-file` driver drops the oldest file at its limit and has no limit by default **(docs)**. Find settings that bound the disk, never drop the newest line and make a cut detectable.
- [ ] **Step 8:** On `linux-amd64`: both CLIs with a dummy key against a scripted provider, **by base URL only**, without external DNS. Record every host they ask for, every top-level request field, tool type, content source type and beta header they send. This is the input of the Task 17b filter. Record also the bytes of each request (request line, headers, body) and how they grow from turn to turn, per CLI, up to a scripted run as long as the run timeout of each role allows. From this propose the default of `limits.maxSendBytesPerRun` (#286) and state the reserve in it. Record Claude Code in both login modes; the subscription mode has a dummy `CLAUDE_CODE_OAUTH_TOKEN` and neither `ANTHROPIC_AUTH_TOKEN` nor `ANTHROPIC_API_KEY`. If the base URL is not enough, repeat with CONNECT, in the API key mode only.
- [ ] **Step 9:** Memory of CLI and sidecar at a 1 GB limit, measured on `linux-small`; storage drivers that accept a size limit; how to read free disk of the runtime's data root, in both environments.
- [ ] **Step 10:** No login needed: with the scripted provider simulate a five-hour limit, a weekly limit, a limit of one model family, a 429 without limit headers, and a 401. Record the headers and the CLI events.
- [ ] **Step 11, live, conditional:** only under the answer condition of "Subscription login (D4)" in [Global Constraints](#global-constraints). With a login that the owner places on `linux-amd64`, run a throwaway reverse proxy that replaces the token. Record whether the server accepts it, what pays for the run, the limit headers, and how long a revoked token still works. The sidecar rules hold for this proxy too: it gets the token over standard input, keeps it in memory only (never an env value, argument, file or log), and logs no headers and no bodies. Of a response it records only the status and the limit headers by name; `Authorization` is never recorded. After the step the proxy is stopped and the token is revoked. Task 1 closes without this step: it then writes "not run, answer missing", and the step is done before the first live subscription run.
- [ ] **Verify:** each fact has a command, output, runtime version and the name of its environment; a difference between environments is recorded, not averaged; each row of [Branches](#branches-what-changes-the-plan) that names Task 1 has an answer, except the row of Step 11 when that step is recorded as "not run, answer missing"; when Step 11 was run, the recorded evidence holds no token; `node scripts/docs-check.mjs`.

### Task 2: Spec and operator docs

**Files:** Modify the spec (lines listed in point 1, plus §4.1 module name, §4.5 transcript, §7.2 `providers`, §9, §14, §14.1, §16, Changelog); `docs/operator/{security-model,config-reference}.md`; `docs/operator/setup.md`; `docs/concepts/{identity,routing,lifecycle}.md`; `docs/adapters/{sandbox-docker,agent-claude-code,agent-opencode}.md`; `docs/orchestrator/manual-mode.md` (profile rows); `.ai/decisions.md`.
**Risk class:** `standard`; **raise** (it rewrites the security boundary). **Depends on:** 1; D3, D4, D5, D8, D12, D15, D16, D25 (all decided).

- [ ] **Step 1:** Record the decisions; rewrite the lines of point 1. One PR, so that no version of the spec contradicts itself. From D1 and D14 come the changes of §14.1 (`spec:662`), the M5 row of §14 (`spec:654`) and §16 item 5 (`spec:692`), and a dated amendment to the reference-host decision of #45 in `.ai/decisions.md`: acceptance and probes on small x86_64 Linux, arm64 later. The cross-build rule (`spec:93`) stays.
- [ ] **Step 2:** Probe list: the sidecar is the only reachable peer; no external DNS (today's text says "it still resolves names", `security-model.md:82`); one probe per new denial (#121); a refused server-side tool, MCP server and URL source; the second line tested without the sidecar.
- [ ] **Step 3:** §9: what each pause reason does to running work, and the finish rule of point 3. Re-adoption, drain, teardown (#33), transcript and retention (#122). From the M2 audit: the attention record and the requeue rules (Task 42), the DDF instance of a cell (Task 7), the step error limit (Task 29a), and what a change of the profile or the operator files does to a running daemon (Task 33).
- [ ] **Step 4:** §15: what the request filter does not cover (data inside an ordinary prompt goes to the provider; other API formats).
- [ ] **Step 5:** Mark what stays open: #120 (registries), #34 (adaptive sizing).
- [ ] **Step 6:** The subscription login (D4): write its rules and the answer condition from [Global Constraints](#global-constraints) into spec §7.2, §7.3, §8.4 and §15 and their mirrors. The operator docs mark this login as not released for use until the answer is there. They name the owner's account settings: a dedicated account, pay-as-you-go after the limit off, use of data for training off ([owner list](#what-the-owner-must-provide-and-when)).
- [ ] **Step 7:** Source code (#286): write the send limit of [point 1](#1-one-proxy-design-an-egress-sidecar-per-cell) into spec §7.2, §7.3, §8.4 and §9 and their mirrors, and the source-code probes of Task 20 into the probe list. In §15 and `security-model.md` replace the bullet that starts with **Source code.** by: **Source code.** The risk of a leak is not accepted as a whole. From M3 the isolated network, the one fixed provider host, the request filter and the send limit per run hold it back. Accepted is only what remains: the model provider sees the code that an agent reads, and the filter gives no full guarantee, because data inside an ordinary request passes it and the send limit bounds only the amount. A project with private code is connected only under the conditions of `security-model.md`, section Before a private project. The last sentence links that section. The section itself and the order of projects in §14 and §14.1 stay.
- [ ] **Verify:** `node scripts/docs-check.mjs`; every changed rule names the task that implements it; no changed document says that a real subscription token is visible in a container; the bullet on source code has the wording of Step 7 in both files, and neither file says that the filter or the send limit prevents every leak.

### Task 3: Re-run a reverted task (#168)

**Files:** Modify `internal/daemon/{tick,run,review,merge,fixing,recover,revert,answer}.go` and tests; `internal/core/lifecycle/bounds.go`; `internal/core/model/records.go`, `internal/core/store/runs.go` (change number on a run); `test/e2e/revert_test.go`; `internal/adapters/forge/local/change.go` only if needed.
**Risk class:** `sensitive`. **Depends on:** #201, #202, PR #203 merged.

- [ ] **Step 1:** A new branch per change (`daemon/tick.go:522` is fixed per task); lookup by current change, not the last of its kind (`daemon/review.go:47-58`).
- [ ] **Step 2:** Correction and sync counters per change (`core/lifecycle/bounds.go:59-60` assumes one change per task).
- [ ] **Step 3:** The answer path: a reverted task has the flag but no stored question (`daemon/revert.go:374`), so `answer` returns early (`daemon/answer.go:30-33`).
- [ ] **Step 4:** Re-run only after the revert is merged.
- [ ] **Verify:** verify; the Issue's scenario on fakes, plus a restart between the answer and the second publish.

### Task 4: Review and merge the revert change (#169)

**Files:** Create `internal/daemon/revertchange.go` and its test. Modify `internal/core/lifecycle/{revert,doc}.go`, `internal/daemon/{answer,doc,engine,recover,revert,review,sync,tick}.go` and tests, `test/e2e/{revert,helpers}_test.go`; the spec, `docs/concepts/{lifecycle,policy}.md`, `docs/adapters/forge-local.md`, `.ai/decisions.md`. Tasks 27, 28a, 28b and 42 also modify `revertchange.go`.
**Risk class:** `sensitive`. **Depends on:** 3.

- [ ] **Step 1:** Drive the stored revert change through CI, R1 and the gate; record its merge.
- [ ] **Verify:** verify; the Issue's scenario; then the Task 3 re-run starts without a human merge of the revert.

### Task 43: Failing fakes and the crash matrix

**Files:** Create `test/faults/{forge,pusher,store}.go` and tests, `internal/daemon/crash_test.go`.
**Risk class:** default row; at least `standard`. **Depends on:** nothing in M3.

Audit finding F10. It lands before Task 28a, so that it guards the rewrite of the steps. The wrappers are not in `test/fakes`: `internal/daemon/intent_test.go` is in package `daemon` and imports `test/fakes`, so a wrapper of `daemon.Store` there would be an import cycle. For the same reason `crash_test.go` is in package `daemon_test`: it imports `test/faults`, which imports `internal/daemon`, so in package `daemon` it would be the same import cycle. The matrix builds the engine with `daemon.New`, because `daemon.Open` makes the store and the forge itself.

- [ ] **Step 1:** Wrappers over `ports.Forge`, `publisher.Pusher` and `daemon.Store`. On the Nth write they do one of: fail with nothing applied; apply the write and return an error (the caller cannot know the outcome); crash before the write; crash after it. The crash is a panic value, as in `test/e2e/recovery_test.go`.
- [ ] **Step 2:** The matrix. Rows: every value of `model.IntentOperation`, and the one forge write without an intent, the check rerun of a merge commit (`daemon/revert.go:274`). Columns: crash after the intent is stored and before the call; crash after the call and before the intent is resolved; crash after that and before the next store write; call error, not applied; call error, applied; store error while the intent is resolved. After a crash a new engine runs `Recover` on the same store, forge and clone. A cell that cannot occur says why. An operation without a row fails the test.
- [ ] **Step 3:** Every cell checks: no forge object exists twice; nothing merges that the gate did not pass; the task goes on, or it is flagged. A known gap is written down as today's end, with its Issue in the row. The gaps of crashes, store errors and lost answers (call error, applied) are closed (#226): a write with an unknown outcome leaves its intent pending, and every tick reconciles the pending intents.
- [ ] **Step 4:** Every sandbox run in these tests is scripted, so that the strict fake of Task 7 changes nothing here.
- [ ] **Verify:** verify; a cell whose fault never fired fails; the PR states the hosted time of `internal/daemon` before and after.

A task that adds an intent or moves a step updates its rows: Tasks 3, 4, 28a, 28b, 34, 35 and 42. Tasks 4 and 43 share a wave; the one that merges second does it.

### Task 5: Entry selection and cooling

**Files:** Create `internal/core/routing/**` (pure), `internal/core/store/cooling.go` and tests.
**Risk class:** `standard`. **Depends on:** nothing in M3.

- [ ] **Step 1:** Ordered choice: role preference, then tier; skip cooling entries; `r2DifferentProvider` (parsed, never read: `core/config/types.go:109`); "none left" with the earliest reset.
- [ ] **Step 2:** Planner at `deep` by named paths, and its one re-run at `deep` (spec §7.1).
- [ ] **Step 3:** Cooling rows: set, read, expire, notified once. Several entries can be cooled in one store transaction: every entry that shares the limited login, or only those of one model family when the limit names a family. Which entries share a login is an input; the provider table comes in Task 17a, the mapping of a 429 to a scope in Task 26. The table `cooling` exists (`store/schema.sql:153`) and stays one row per entry; no schema change. A reset can be days away.
- [ ] **Verify:** verify; table tests for every rule of §7.2 and the tier rules of §7.1; tests for cooling of several entries in one transaction, expiry and notified once.

### Task 41: Scheduler: planning zones (#87) and reruns in `running`

**Files:** Modify `internal/core/scheduler/scheduler.go` and tests.
**Risk class:** default row; at least `standard` (the Issue says so). **Depends on:** nothing in M3.

- [ ] **Step 1:** The fix of the Issue. Task 29b lets planning tasks ask for admission, which makes this open bug reachable.
- [ ] **Step 2:** A task in `running` with `WantsRun` gets the band of `fixing`: it already holds its zones. Today `running` has no band, so `Decide` skips it even when it wants a run (`scheduler/scheduler.go:126-127, 232`), and it would wait forever once Task 29b asks for admission. `publishing` stays without a band.
- [ ] **Verify:** verify; the test named in the Issue; a `running` task that wants a run is admitted before `ready` work, and one that does not is skipped.

### Task 6: Host adapters: secrets, lock, clock, IDs

**Files:** Create `internal/adapters/secrets/file/**`, `internal/adapters/lock/file/**`, `internal/adapters/system/clock/**`, `internal/adapters/system/ids/**`.
**Risk class:** `sensitive` with D16, else **raise**. **Depends on:** nothing in M3.

- [ ] **Step 1:** Secrets: refuse a directory not 0700, a file not 0600, a wrong owner, a symlink, an unknown or path-like name, an empty file. Errors name the secret, never its value. A subscription token is one more secret file, with no special case.
- [ ] **Step 2:** Lock: `flock` on the data directory for linux and darwin, held for the life of the process.
- [ ] **Verify:** verify; a second process gets `ErrLocked`; a killed holder frees the lock.

### Task 7: Shared port contract and fakes

**Files:** Modify `internal/core/ports/{sandbox,agent}.go`, `internal/core/ports/ports_test.go`, `internal/adapters/sandbox/fake/**`, `test/fakes/{agent,ports}.go`, and the tests that use the sandbox fake (`internal/daemon`, `internal/core/publisher`, `internal/adapters/forge/local`, `test/e2e`). Create `internal/core/ports/isolation.go`, `test/sandboxcontract/**`. Compile fixes only: `internal/daemon/{run,recover,wire}.go`, `internal/core/publisher/gate.go`, `internal/adapters/forge/local/{attempt,check,config}.go`.
**Risk class:** `sensitive` (Publisher and forge files). **Depends on:** 2, 3.

- [ ] **Step 1:** Types and methods of point 2. The old blocking `Run` becomes one helper over `StartRun` and `WaitRun`, so no caller changes behaviour here.
- [ ] **Step 2:** `Probe` takes a cell ID, so that the fast set can run in the real cell. `EgressEvent` separates the sidecar's own refusals from upstream status; every event carries the total of bytes so far (#292), a `send-limit` event also the limit.
- [ ] **Step 3:** State in the comments: the runner calls `ReadOutput` and fills `Transcript`, on failure too; `HostCapacity` is **free** capacity (today only the fake defines it: `fake.go:372-382`). `AgentRunResult` and `AgentFailure` carry the start and finish times of the agent container, because only the runner sees `WaitRun`. `ProviderAccess` carries the login kind, and `AgentFailure` the scope of a limit (point 2). `ProviderAccess` carries the send limit; zero is an error. `Kill` stops every container of the cell, the sidecar included, and succeeds only when the runtime shows that none of them runs any more. After `Kill`, `EgressReport` and `ReadOutput` still answer until `DestroyCell`. `ErrRuntimeUnavailable` is an error of its own (#292): the runtime gave no answer within the time limit that the adapter sets for each question to it, and a short health question got none either. Any other error means that the runtime answers. `Agent.Run` and `Resume` pass `ErrRuntimeUnavailable` on unchanged; it is no `AgentFailure`, has no class and is never taken for `fatal`.
- [ ] **Step 4:** The fake: scripted output, files, OOM, egress report (also one that cannot be read, once or always, and one without a total), a kill that fails, once or always, a runtime that does not answer until the test releases it, and isolation states; a run that stays running until released; a second sandbox opened with the same DDF instance ID that waits on the first one's cell.
- [ ] **Step 5:** One contract suite that takes any `ports.Sandbox`; Task 11 runs it against Docker.
- [ ] **Step 6:** The DDF instance of point 2 (audit F7). Today recovery lists every labelled resource and destroys those whose task its store does not know (`daemon/recover.go:96-121`), and all instances of one fake host see each other's cells. The fake now filters by the ID it was opened with. The contract suite gets a case with two instances; Task 12 runs it against Docker.
- [ ] **Step 7:** A `Run` without a scripted step is an error in the fake (audit F10). Today it returns exit code 0 (`fake.go:262-264`), so a test cannot see a command it did not expect. Tests that relied on it script their commands. No switch brings the old behaviour back.
- [ ] **Verify:** verify; existing tests keep their meaning; a printed or marshalled `CellRun` or `CellSpec` never shows a secret; two engines with their own stores on one fake host: the recovery of one leaves the cells of the other, and still destroys its own unknown ones; an unscripted `Run` fails; an empty instance ID is refused; a `ProviderAccess` without a send limit is refused; the fake reports a scripted `send-limit` event, also after `Kill`; while its runtime does not answer, every call gives `ErrRuntimeUnavailable`; after a failed `Kill` the cell still runs.

If this exceeds the size target, split it into types and fakes. Both parts still land before Task 11.

The failing forge and store fakes and the crash matrix of F10 are Task 43, to keep this PR small.

### Task 8: Dependencies and the Docker client

**Files:** Modify `go.mod`, `go.sum`, `test/smoke/smoke_test.go`, `.ai/decisions.md`. Create `internal/adapters/sandbox/docker/{doc,client,labels,config}.go` and tests.
**Risk class:** `sensitive`. **Depends on:** 2.

- [ ] **Step 1:** Add `moby/moby/client`, with a reason line and its `net`, `os/exec` and `crypto/tls` reach. `elazarl/goproxy` is added only if a [branch](#branches-what-changes-the-plan) needs CONNECT.
- [ ] **Step 2:** Connect only to the configured socket, never to `DOCKER_HOST`; refuse an engine below the minimum from Task 1.
- [ ] **Step 3:** Labels `ddf.instance`, `ddf.task`, `ddf.run`, `ddf.cell`, `ddf.step`, `ddf.contract`, `ddf.deadline`; an unknown contract version is an error value.
- [ ] **Verify:** verify; `go tool govulncheck ./...`; client tests against an in-process stub.

### Task 9: Move the callers to the new port

**Files:** Modify `internal/core/publisher/{gate,publisher}.go`; `internal/adapters/forge/local/{attempt,check,config}.go`; `internal/daemon/{recover,wire}.go`; tests of all; `internal/adapters/sandbox/fake/**`; `test/e2e/recovery_test.go`.
**Risk class:** `sensitive`. **Depends on:** 4, 7; D5.

- [ ] **Step 1:** Gate and checks get a timeout and non-zero limits. Today `wire.go:156-172` and `:186-193` set no limits, and Docker reads 0 as unlimited.
- [ ] **Step 2:** They destroy their cell instead of only killing it (`publisher/gate.go:69-73`).
- [ ] **Step 3:** `recover.go:163-166` and `attempt.go:222-228` act on cells. They pass a resource ID to `Kill`, which takes a cell ID; the two are equal only in the fake (`fake.go:203-211`).
- [ ] **Step 4:** Turn on the refusal of zero limits in the fake.
- [ ] **Step 5:** `Open` refuses a project with `registries` or `image`, with a clear error.
- [ ] **Verify:** verify; a gate that never ends is a timeout and publishes nothing; a gate OOM is reported; no cell remains after either gate result; a profile with `registries` does not open.

### Task 10: Store: run record, gate failure, isolation baseline, task events

**Files:** Modify `internal/core/store/{schema.sql,store.go,runs.go,events.go,tasks.go,questions.go,intents.go,changes.go}`, `internal/core/model/records.go` and tests. Create `internal/core/store/isolation.go` and test.
**Risk class:** default row; **raise**. **Depends on:** 2, 3.

- [ ] **Step 1:** On a run, set at start and immutable: base commit, sync merge commit, deadline, and the task state it was started from. Role, purpose, revision, head, attempt and change number already exist after Task 3 (a number, because a run can start before its change has an ID). Today only the head is stored (`model/records.go:76`), and `execute` re-reads the tip (`daemon/tick.go:459`).
- [ ] **Step 2:** **No cell ID on the run.** The row is written before the cell exists (`daemon/run.go:100-103`), and identity fields cannot change later (`store/runs.go:170-192`). The cell is found by its `ddf.run` label.
- [ ] **Step 3:** On a task: the last local gate failure (command, index, exit code, redacted) and the base of that batch. It is written in the same transaction that moves the task to `fixing`.
- [ ] **Step 4:** Usage gains cache tokens, cost and the bytes sent to the provider; unknown bytes are stored as unknown, never as 0 (#289).
- [ ] **Step 5:** One baseline row per runtime profile: instance ID, fingerprint, time, and the time of the last full probe set.
- [ ] **Step 6:** An event with a task key and no task change (`AppendEvent` refuses one today, `store/events.go:35-38`).
- [ ] **Step 7:** The cause of a flag, for Task 42: per flag a typed cause, a daemon-written reason and the time on the task, and the same in the payload of the flag event, with the actor when a flag is cleared. They are written in the transaction that changes the flag. Today the reason goes only to the log (`daemon/tick.go:292`, `81bf3b1`), and the event payload has no field for it (`store/events.go:22`). Also a read of the flag events of all tasks after a sequence number; today `ListEvents` reads one task or the global events (`store/events.go:53`). A global event can also carry a daemon-written reason (Task 29a, Step 7).
- [ ] **Step 8:** One store method for Task 42. It updates a task with its event and, in the same transaction, does at most one of: insert a question that is already answered (no entries, with actor and time), resolve one pending intent, insert one revert change, set the CI wait start of one stored change. The last one names the change and its head; a missing change, a merged change or another stored head is refused. If any part is refused, nothing is written. No method can do this today: `AskQuestion` refuses set answer fields (`store/questions.go:81-83`, `65a89c2`), `AnswerQuestion` needs a stored open question (`store/questions.go:141-151`, `65a89c2`), `ResolveIntent` has its own transaction and no task write (`store/intents.go:83-117`, `65a89c2`), and `UpdateChange` is a transaction of its own (`store/changes.go:65-73`, `0d9dfaf`). These four methods keep their rules.
- [ ] **Verify:** verify; one schema version bump; an older version refuses to open and stays unchanged; a flag change and its cause are both stored or both absent; for each of the four additions of Step 8, both writes are stored or neither, also after a store error in between; a question with entries, an intent that is not pending and a missing task are refused; so is a CI wait start for a missing change, a merged change or another stored head.

### Task 11: Cells: create, content, run, files

**Files:** Create `internal/adapters/sandbox/docker/{cell,content,run,output,files}.go` and tests, `internal/adapters/sandbox/docker/docker_test.go` (gated).
**Risk class:** `sensitive`. **Depends on:** 7, 8.

- [ ] **Step 1:** Network and volumes for workspace, home, out, tmp and input. No sidecar yet, so no egress at all. A non-empty `Network` is refused.
- [ ] **Step 2:** Non-root user, all capabilities dropped, no new privileges, read-only root, default seccomp, pids, memory with swap equal to memory, CPU, IPv6 off, no devices, no restart policy, bounded output.
- [ ] **Step 3:** Content goes in by the method Task 1 proved. Planner and reviewers get a read-only workspace.
- [ ] **Step 4:** One container per step. `WaitRun` reads container state only.
- [ ] **Step 5:** Every step has a time limit **inside** the container: its first process is a timeout command, and the container ends with it. The daemon's own kill stays as the second way.
- [ ] **Step 6:** `GetFiles`: regular files under `/out` only, size cap, never extracted to the host disk.
- [ ] **Verify:** verify; the contract suite and a settings test pass with `DDF_DOCKER_TESTS=1` on `linux-amd64`, before Task 36 adds the CI job; a symlinked `/out/result.json` is refused; a step ends at its limit after the client was killed.

### Task 12: List, destroy, capacity

**Files:** Create `internal/adapters/sandbox/docker/{list,destroy,capacity}.go` and tests.
**Risk class:** `sensitive`. **Depends on:** 11.

- [ ] **Step 1:** Every list, kill and destroy filters by `ddf.instance`, as the contract of Task 7 says. Without it two instances on one runtime would destroy each other's cells (`daemon/recover.go:96-121`).
- [ ] **Step 2:** Destroy containers, sidecar, volumes, network; then list all kinds. A leftover is an error that names it. Repeating is safe.
- [ ] **Step 3:** CPU and memory from the engine minus live cells; free disk as Task 1 found (no engine API field known, **unverified**).
- [ ] **Verify:** verify; Docker tests on `linux-amd64`: two instances never see each other; a destroy after a kill in mid-creation leaves nothing.

### Task 13: Prompts: shared rule, result delivery, embedding (#123, prompt part)

**Files:** Modify `prompts/*.md`. Create `prompts/embed.go` and test.
**Risk class:** `sensitive`. **Depends on:** 2, #202 merged.

- [ ] **Step 1:** One identical untrusted-data rule in all four prompts, naming the marker format; a test compares the text.
- [ ] **Step 2:** Read-only roles return one JSON object as their final message; the Executor keeps `/out/result.json`.
- [ ] **Verify:** verify; the embed test lists exactly the four role files.

### Task 14: Brief builder (the `context` module)

**Files:** Create `internal/core/brief/**`.
**Risk class:** `sensitive` with D16, else **raise** (the injection boundary). **Depends on:** 13.

- [ ] **Step 1:** One typed input per role; output is the text plus a manifest (section, source, bytes, truncated).
- [ ] **Step 2:** Sections: task, profile, `AGENTS.md`, referenced files, open tasks with title and task key (the keys are what `dependsOn` names, Task 29b), agent defaults, diff and checks, findings, owner answers, limits. Repository content comes through a small reader at one integration commit.
- [ ] **Step 3:** Untrusted blocks with fixed markers; look-alikes inside content are neutralised.
- [ ] **Step 4:** Referenced files without a model: paths named in the task or spec, regular files only, sorted. Byte budgets. A diff that does not fit is a refusal, never a silent cut.
- [ ] **Step 5:** The task text (title and body) is an input value; the builder never reads the forge, and the manifest holds the digest of the text. The caller passes the accepted text from the store (#228, audit F9); the text on the forge never reaches a brief.
- [ ] **Verify:** verify; golden briefs; a closing marker in content cannot leave its block (#123); a symlink or `..` is refused; same input, same bytes; the package imports no forge and the digest in the manifest matches the text in the brief.

### Task 15: Run log (#122)

**Files:** Create `internal/core/runlog/**`.
**Risk class:** `sensitive` with D16, else **raise**. **Depends on:** 2, PR #203 merged.

- [ ] **Step 1:** A redacting line writer over `publisher.Redactor`. Partial-message streaming stays off, because it could split a value over lines.
- [ ] **Step 2:** Layout of spec §9: brief, result, transcript; mode 0600; size cap with a cut record; path-safe IDs; symlinks never followed. Returns path and digest for the run's event.
- [ ] **Verify:** verify; a loaded value is stored redacted, also at a write boundary; a disk error is reported, never silent.

Limit to state in the docs: an encoded secret (base64, split text) is not caught.

### Task 16: Egress sidecar: server and denials (#121)

**Files:** Create `internal/adapters/sandbox/docker/egress/{policy,dial,server}.go` and tests, `cmd/ddf-egress/main.go`.
**Risk class:** `sensitive`. **Depends on:** 8.

- [ ] **Step 1:** Policy fixed at start: one upstream host, port 443, no wildcards, no address literals. No general proxy.
- [ ] **Step 2:** The dialler refuses after resolution the ranges of point 1, its own networks, and mapped IPv4.
- [ ] **Step 3:** The listener binds to the cell network only.
- [ ] **Step 4:** At the run's deadline it closes every connection and exits.
- [ ] **Step 5:** One log line per request: kind (own refusal or upstream), host, status. The `sent` events, and the total of bytes sent in every line, come with Task 17b Step 4.
- [ ] **Verify:** verify; with a fake resolver, an upstream name that resolves to each denied range is refused, and so is a name that changes between check and dial; an open stream ends at the deadline.

### Task 17a: Provider table and per-run credential (#120)

**Files:** Create `internal/core/credential/**`. Modify `schemas/routing.json`, `schemas/examples/routing.yaml`, `internal/core/config/types.go` and tests, `internal/core/routing/routing.go` and its test, `docs/operator/config-reference.md`.
**Risk class:** `sensitive`. **Depends on:** 2, 5, 7; D4.

- [ ] **Step 1:** `providers` table: `providers.<name>` has host, API format, `login`: `api-key` (default) or `claude-subscription`, and a required `secret`: the name of a file in the secrets directory (Task 6), never a value. The header form follows from the login. One row is one login, and the entries that name the row share it. Refused at open: an unknown format; a routing entry without a provider row; `claude-subscription` with an adapter other than `claude-code`; a second row with that login; a row without `secret`; two rows that name the same secret (the `secret` field is compared). Two rows with the same host count as one provider for `r2DifferentProvider`. `Select` in `internal/core/routing` applies this: it skips an entry when its row is the excluded provider or has the same host as the row of the excluded provider; host names are compared without regard to letter case. An excluded provider that has no row is an error, so a removed or renamed row cannot switch the rule off. Its signature and its callers stay, because it already gets the whole routing configuration.
- [ ] **Step 2:** A credential source that reads the stored key and makes a random token per run, with the fixed prefix, bound to run, model and deadline. The container part is the token and says which login kind it is; the real key or token goes only into `ProviderAccess`. The secret is read for each run, so a renewed token needs no restart. It also puts the send limit into `ProviderAccess`: `limits.maxSendBytesPerRun`, an optional integer of at least 1, with the default that Task 1 proposed. Schema, example and `config-reference.md` name it (#286).
- [ ] **Verify:** verify; schema examples valid and invalid; without the key the send limit is the default, a set value reaches `ProviderAccess`, and 0 is refused; one case per refusal of Step 1; without the setting the login is `api-key`; with two rows on one host, excluding one also skips the entries of the other, and an entry on another host is chosen; an excluded provider without a row is an error; the real key or token never appears in the container part, in a log or in an error.

### Task 17b: Key injection and request filter (#120)

**Files:** Create `internal/adapters/sandbox/docker/egress/{inject,filter,limit}.go` and tests. Modify `internal/adapters/sandbox/docker/egress/server.go`, `cmd/ddf-egress/main.go`, `internal/core/publisher/redact.go` (one pattern).
**Risk class:** `sensitive`. **Depends on:** 16, 17a; D3, D4.

- [ ] **Step 1:** Check the token (only its hash is kept), allow only the provider's inference paths and methods, set the credential header, stream unbuffered, pass `anthropic-version`, `retry-after` and rate-limit headers unchanged. The upstream never comes from the request. In both login modes the sidecar checks the run token, then removes every client credential header (`Authorization`, `x-api-key`, `Proxy-Authorization`, `Cookie`) and sets exactly one, the header of the login kind with the real key or token. A second header mode serves the subscription login: the run token comes in `Authorization`; pass the OAuth beta value unchanged and never add it. The sidecar itself refuses a request without that value; otherwise hostile code could provoke an upstream 401 and pause the factory with `credential`. The limit headers go through unchanged.
- [ ] **Step 2:** **Body filter, allow by default nothing.** Only the top-level fields, tool types, content source types and beta values recorded in Task 1; the model must be the routed one. Refused: `mcp_servers`, any server-side tool type (`web_fetch_*`, `web_search_*`, `code_execution_*`, `mcp_toolset` and any unknown type), and image or document sources given by URL. A body over the size limit or one that does not parse is refused. The list of beta values is kept per login kind. For the subscription login this filter is the only known barrier against server-side tools.
- [ ] **Step 3:** Report upstream 401, 403 and 429 with the limit type, the provider's word for a model family when it gives one, and the reset time, all read from the upstream response, apart from the sidecar's own refusals.
- [ ] **Step 4:** The send limit of point 1 (#286). The count starts at zero with the sidecar and covers all connections together. It is checked last, after token, path and filter, on the complete request and before the first byte goes out. For a request that passes, the sidecar adds its bytes to the total and writes the `sent` event with the new total in one step, so the totals only grow; if the event cannot be written, the request is not sent (#289). Every other event reads the total and is written under the same lock, so a later line never holds a smaller total. The first event, `sent` with total 0, is written before the sidecar reports itself healthy; if that fails, it does not start (#292). A start without a limit, or with zero, is an error.
- [ ] **Verify:** verify; against a local fake provider, every case in both header modes: wrong, expired and other-run tokens refused; the real key never in a response, log or error; streaming passes before the response ends; path traversal, absolute-form requests and redirects cannot leave the upstream; one refused request per item of Step 2, also with duplicate JSON keys and odd case; a missing OAuth beta value is an own refusal and never a `credential` failure; in each mode, a request with the run token and a second, foreign credential header reaches the upstream with exactly one credential header, the real one; a request that ends exactly at the send limit passes, the next one is refused and the upstream gets no byte of it; parallel requests never pass the limit together; a refused request does not count and a retried one counts again; after parallel, retried and aborted requests the last `sent` total is the sum of all requests that passed the check, and a refused request writes no `sent` event, but its own event carries the unchanged total; after one sent request and many refused ones, the newest line alone still gives the total of the sent request; a sidecar that has sent nothing reports the total 0; when the event cannot be written, the upstream gets no byte; after the limit the last line is one `send-limit` event with bytes and limit, the sidecar has exited and a new connection fails; a request over the size limit alone does not end the run.

A CLI update that sends a new field is refused until the list is extended. That is intended: Task 37 shows it on every version change.

### Task 18: Base and egress images

**Files:** Create `images/base/{Dockerfile,package.json,package-lock.json}`, `images/egress/Dockerfile`, `scripts/build-images.sh`, `docs/operator/images.md`.
**Risk class:** `sensitive` (container files are a default hard stop, so the owner approves the content). **Depends on:** 2, 16.

- [ ] **Step 1:** Base pinned by digest; user `agent`; `git`, `sh`, a timeout command, CA certificates; both CLIs and opencode's plugin SDK from the lockfile; updates off; a readable version manifest; an opencode model catalogue file.
- [ ] **Step 2:** `ddfd` starts containers by image ID and records it; a missing image is a start error, not a pull.
- [ ] **Verify:** the amd64 images are built on `linux-amd64` or in CI, and on `linux-small` if memory allows (record the build time, or that it did not fit); no result rests on emulation alone; sizes recorded; the `sandbox` CI job builds them (Task 36 is already prepared for it).

### Task 19: Attach the sidecar to the cell

**Files:** Create `internal/adapters/sandbox/docker/sidecar.go` and test. Modify `internal/adapters/sandbox/docker/{cell,destroy}.go`.
**Risk class:** `sensitive`. **Depends on:** 12, 16, 17b, 18.

- [ ] **Step 1:** It joins the cell network and the instance's outbound network, where container-to-container traffic is off. It has the same hardening and small limits, and counts toward capacity.
- [ ] **Step 2:** The key goes over stdin. The sidecar must be healthy before the agent step starts. If it dies, the run fails; there is no fallback path.
- [ ] **Step 3:** A cell without `Provider` gets no sidecar.
- [ ] **Verify:** Docker tests: the provider host works; any other host, a direct address, external DNS and another cell's sidecar do not, also over the outbound network.

### Task 20: Isolation probes and the Linux profile

**Files:** Create `internal/adapters/sandbox/docker/{isolation,probe,profile_linux}.go`, `internal/adapters/sandbox/docker/firewall_linux.sh` and tests. Modify `docs/operator/setup.md`.
**Risk class:** `sensitive`. **Depends on:** 17b, 19.

- [ ] **Step 1:** Full set: every probe of `security-model.md`, plus metadata, link-local and IPv6, each also with the target **configured as the upstream** (#121); a search for the real key in env, files and arguments (#120); a refused server-side tool, MCP server and URL source. Source code (#286): from an agent cell a marker text that stands for source code is sent by every way out that must be closed: another host, a direct address, external DNS, another cell, a server-side tool, an MCP server and a URL source. Each attempt is refused and no listener of the test receives the marker. In a throwaway cell with a tiny send limit the first request is refused and the sidecar exits. An ordinary prompt to the provider is no such attempt: it passes, and the evidence says so.
- [ ] **Step 2:** Fast set for one given cell: settings inspected, no route, no socket, policy fingerprint.
- [ ] **Step 3:** The second line for Linux: rules on the outbound network, applied the way Task 1 found, inside the test VM and never on the server. Its probe runs from a plain container on that network, so a sidecar bug cannot hide a missing rule. If the rules hook `DOCKER-USER`: Docker's nftables backend has no such chain **(docs)**, so an unsupported backend is refused.
- [ ] **Step 4:** The control-plane container arrives only in M5. Until then its probe uses a stand-in: a container with a listener on a DDF network, and `ddfd`'s own host, which is the test VM. The evidence says so, and M5 repeats it.
- [ ] **Step 5:** Instance ID, rule state and fingerprint for Linux; a health check and a bounded `RestartRuntime`.
- [ ] **Step 6:** Each probe has a negative control on a deliberately weak container. A probe that cannot run is a failure.
- [ ] **Verify:** Docker tests pass the full set and fail every negative control, on `linux-amd64` and on `linux-small`.

### Task 22: Isolation guard

**Files:** Create `internal/core/isolation/**`.
**Risk class:** `sensitive` with D16, else **raise**. **Depends on:** 7, 10.

- [ ] **Step 1:** A decorator over `ports.Sandbox`. Before `CreateCell`: host check against the baseline it holds in memory, and refuse if the full probe set is older than 24 h. Between `CreateCell` and the first `StartRun`: the fast set on that cell. A failure destroys the cell and returns `ErrCellRefused`.
- [ ] **Step 2:** Rules that cannot be read are `unverifiable`, never `intact`.
- [ ] **Step 3:** The engine side: compare with the stored baseline, re-apply once, map through `lifecycle.IsolationPause` (`pause.go:122`; no caller today). Any error means no start.
- [ ] **Step 4:** The lift decision through `LiftAutomatic` (`pause.go:69`; no caller today); it clears `runtime` only.
- [ ] **Verify:** verify; one test per row of the §8.4 precedence, among them: rules missing with the same instance ID is `security` even when a re-apply would succeed; a failed fast probe starts no step.

### Task 23: Shared runner for CLI agents

**Files:** Create `internal/core/agentcell/**`. It sits in core because one adapter may not import another adapter's package (`test/boundaries/boundaries_test.go:341`); it uses ports only.
**Risk class:** `sensitive` with D16, else **raise**. **Depends on:** 7, 13.

- [ ] **Step 1:** Credential present before a cell is created; CLI version checked against the image manifest, unknown refused.
- [ ] **Step 2:** Create the cell, put content, start the step, wait, read the output, collect the result. Copy the output to `Transcript` on success, on failure and in `Resume`. Fill the container's start and finish times in the result and in the failure. Pass `ErrCellRefused` and `ErrRuntimeUnavailable` through unchanged.
- [ ] **Step 3:** `Resume` shares everything after the start and depends only on cell contents.
- [ ] **Step 4:** Executor only: the trusted patch step as a second container, without secrets, after the agent container has exited.
- [ ] **Step 5:** Validate with `model.ResultValidator`; for read-only roles, exactly one JSON object from the final message. The send limit (#286): while the agent step runs, the runner reads the egress report at a fixed interval of at most 30 s and kills the cell at a `send-limit` event. After the step has ended, for whatever reason, it makes the final read of the report, before the result and before the patch step, in `Resume` too. With the event the outcome is the failure with the send-limit marker, and no result or patch is returned. From the final read the runner fills the bytes sent into the usage of the result or of the failure: the last total of the report (#289). A report without any total counts as one that cannot be read; 0 is known only when the last total is 0 (#292). A report that cannot be read never counts as a report without an event. A failed periodic read is tried again at the next interval, and the step goes on under its own time limit, because the sidecar enforces the send limit by itself. The final read has at most 3 tries within 2 minutes in all. If it fails although the runtime answers its last try, the outcome is `fatal` with the marker of an unreadable report, without a result or patch, and the bytes sent are unknown; it is no invalid result, so there is no automatic repeat. A `send-limit` event that was seen once counts, also when a later read fails. A cancelled context is no failed read: the cell stays for Task 34. Two cases give no outcome at all (#292): no result, no failure, no marker. The runner returns `ErrRuntimeUnavailable`, the row stays `running`, the cell is not destroyed, and Task 30 Step 3 says what the daemon does. The first case: the runtime does not answer. The wait, the final read and every other call of the runner have the same bound of 3 tries within 2 minutes in all, counted from the first try without an answer; only a periodic read is left to the next interval. The second case: a kill fails. Every kill of an agent cell has at most 3 tries within 2 minutes in all. After a failed kill no read decides the outcome, whatever the runtime answers, because the cell may still send. A `send-limit` event seen before is still in the report as its last line, and decides once a later kill has succeeded. If the wait fails although the runtime answers, the runner kills the cell before the final read. In both cases the deadlines inside the cell and in the sidecar still hold (point 1). The final read and the kill are one function each, and Tasks 30 and 34 call them too.
- [ ] **Verify:** verify; on the fake, each exit path returns exactly one failure class; `Resume` gives the same bytes as `Run`; the secret appears only in `SecretEnv`; a `send-limit` event during the step, and one next to a valid result, each give the failure with the marker and no result, in `Run` and in `Resume`; the bytes sent are the last total for a successful run, a failed run and a run at its limit; a cut report without a total gives unknown bytes and the marker of an unreadable report, never 0; a report whose last total is 0 gives 0; a periodic read that fails once changes nothing; a final read that keeps failing next to a valid result is `fatal` with its marker, no result and unknown bytes, and ends within its bound; a runtime that does not answer during the wait, and during the final read, and a kill that fails each give `ErrRuntimeUnavailable` within the bound, without a class, a result or a marker; after a failed kill no report is read for an outcome; a `Resume` after the runtime answers again gives the same bytes as `Run`.

### Task 24: `agent-claude-code`

**Files:** Create `internal/adapters/agent/claudecode/**` with redacted fixtures.
**Risk class:** `sensitive`. **Depends on:** 23, #224; D4.

- [ ] **Step 1:** Arguments, settings and MCP bundle, environment per role. Set the small-model alias to the routed model; non-essential traffic, updates and claude.ai MCP servers off; the retry watchdog stays unset. The environment has `ANTHROPIC_BASE_URL` plus the variable of the login kind, never those of both kinds, because the other variables win over `CLAUDE_CODE_OAUTH_TOKEN` **(unverified, Task 1)**.
- [ ] **Step 2:** Stream parser: init, result, usage per model, errors. Only a run that failed gets a class. A run that ended without an error and with a valid result has none, whatever its stream or the egress report holds: Claude Code may send `rate_limit_event` as information in such a run **(unverified)**, and a 401 or 429 that a retry got over is no failure either. Two exceptions come before every other rule. The first: a run whose egress report holds a `send-limit` event is `fatal` with the send-limit marker, also with a valid result and also next to an upstream 401, 403 or 429 (#286). The second: a run whose egress report cannot be read is `fatal` with the marker of Task 23 Step 5, also with a valid result (#289). Any other failed run is classified from the egress report first (upstream status only, never the sidecar's own refusals), then from `is_error`, `api_error_status` and `error`, never from `subtype`. Two classes never come from the stream, because it comes from a container that also runs hostile code:
  - `rate-limited`, the scope of the limit ([point 2](#2-one-port-contract-owned-by-task-7)) and its reset come only from an upstream 429 that the sidecar reported for this run (Task 17b Step 3); the sidecar's values always win.
  - `credential` comes only from an upstream 401 or 403 that the sidecar reported for this run, or from the credential check before a cell is created (Task 23 Step 1).

  A failed run whose own error signals a limit or an authentication failure (`api_error_status`, `error`, or a text such as "Not logged in") without such a report is `fatal`. `rate_limit_event` is no such signal: it stays in the transcript and never sets a class, a scope or a reset, in a failed run either. Nothing is lost: the CLI learns of a limit or of a refused credential only from a response that passed the sidecar. Never parse the message text for a class, a scope or a reset; a plan limit of an unknown type is the whole login.
- [ ] **Step 3:** Fail closed if init shows a tool, MCP server or model DDF did not ask for. The CLI's web tools are off for every role.
- [ ] **Verify:** golden arguments per role; golden environment per login kind; a `send-limit` event next to a valid result, and next to a reported 429, is `fatal` with the marker; one fixture per class and one per limit type; a failed run with a limit error and a forged `rate_limit_event` (unknown type, reset 7 days away), without a reported upstream 429, is `fatal` and carries no scope and no reset; a successful run with an informational `rate_limit_event` stays successful, with the same result and usage as without the event, also when the sidecar reported a 429 that a retry got over; a failed run with a forged 401, a forged 403 or authentication text, without a reported upstream 401 or 403, is `fatal`, so it does not pause the factory (Task 26 Step 3); with a reported upstream 401 or 403 it is `credential`; with a reported 429 and other values in the event, the failure holds the sidecar's values; an unknown event is kept and does not break parsing.

### Task 25: `agent-opencode`

**Files:** Create `internal/adapters/agent/opencode/**` with fixtures.
**Risk class:** `sensitive`. **Depends on:** 23, #224; D4.

- [ ] **Step 1:** The seven isolation variables, `--pure`, bundle config with sidecar URL and `{env:}` token, model catalogue file with fetching off, web tools off for every role, brief on stdin. The login is an API key only: a routing entry that gives opencode a subscription login does not open (Task 17a).
- [ ] **Step 2:** Usage summed over `step_finish`; the model ID from `export <id>`; response headers dropped before the transcript. The rules of Task 24 Step 2 hold here too. A run that ended with a valid result has no class, whatever events it holds. The only exceptions are the two of Task 24: the send limit and an egress report that cannot be read. In a failed run, a 429 in the event stream without a reported upstream 429 is `fatal`, and so is a 401 or 403 without a reported upstream 401 or 403.
- [ ] **Verify:** as Task 24 with opencode shapes, the forged 401, 403 and 429 and the successful run with a limit event included; `UnknownError` is `fatal` with stderr in the run log.

### Task 26: Daemon: failure classes and fallback

**Files:** Modify `internal/daemon/{run,wire,engine,pause}.go`, `internal/core/lifecycle/bounds.go`. Create `internal/daemon/agents.go`. Tests, `test/e2e/agent_test.go`.
**Risk class:** `standard`; **raise**. **Depends on:** 5, 9, 10; D19.

- [ ] **Step 1:** Agents registered by adapter name, as constructors that take a `ports.Sandbox`, so that Task 30 can hand them the guarded one. An unknown adapter refuses to open. Today there is one agent, and the name is stored but not passed (`daemon/run.go:91, 103-107`).
- [ ] **Step 2:** Entry choice through `core/routing`, cooling included. `runSpec` gains an optional "exclude this provider" field, and a run with no entry left ends in a waiting outcome. Task 28b fills the field.
- [ ] **Step 3:** `credential` pauses. The adapters give this class only for an upstream 401 or 403 that the sidecar reported, or when the check before the cell finds no credential (Task 24 Step 2), so an event forged in the container cannot pause the factory. A `credential` failure never switches to another login. Only a `rate-limited` failure cools; any other class cools nothing, whatever scope or reset it carries. Scope and reset are those the adapter took from the sidecar's report (Tasks 24 and 25). `rate-limited` cools by the scope of the limit, all in one transaction, then takes the next entry that is not cooling, or waits and notifies once:
  - whole login, an unknown type, or a family limit without the provider's word for the family: every entry of the provider row;
  - one model family: the limited entry, and those entries of the row whose operator-written model name contains the provider's word for the family. No model name is written in DDF's code;
  - a 429 that names no plan limit: only its entry, or back off as today.

  The reset time is capped: a reset more than 8 days after now is stored as now plus 8 days, because a weekly limit can reset 7 days later. `retryable` backs off on the same entry. `fatal` is a failed run. A `fatal` failure with the send-limit marker (#286) is never repeated by itself, not on another entry either, because the repeat would send the same again. It counts as one run, cools nothing, sets no pause, and the task gets `needs-owner` with a daemon-written reason: role, bytes sent, limit. A `fatal` failure with the marker of an unreadable egress report is not repeated either: it counts as one run, cools nothing, sets no pause, and the task gets `needs-owner` with that reason (#289). Both markers are judged before the run timeout, because a timed-out run is repeated once and today the timeout is judged first (`decideRun` in `daemon/run.go`). Today every class becomes needs-owner (`daemon/run.go:164-176`).
- [ ] **Step 4:** One retry for an invalid result. Today an adapter that reports it gets none (`ports/agent.go:91-93` against `daemon/run.go:164-195`).
- [ ] **Step 5:** How attempts count toward the run budget, per D19: recommended is a separate limit of 20, with waits from 1 to 30 minutes. Waiting for a known reset starts no run and uses no attempt.
- [ ] **Step 6:** Store usage, the bytes sent included, and cost for failed runs too.
- [ ] **Verify:** verify; one test per class and one per scope of a limit; a family limit without the word cools every entry of the row; a `fatal` failure that carries a scope and a reset, as a forged event would give, cools no entry; a `fatal` failure whose error text names a 401 sets no pause; a reset 7 days away is kept and survives a restart; a reset 30 days away is stored as 8 days; an API key entry in another row is used while the subscription cools; probe 9 on fakes; a wait with no entry left survives a restart; a refusal by the sidecar never pauses the factory; a run at its send limit starts no second run on any entry, also after a restart, cools no entry, sets no pause and flags its task, while another task goes on; the same holds for a run whose egress report could not be read, and for both when the run is also past its timeout; no adapter error text in stored errors.

### Task 27: Daemon: brief builder and Planner tier

**Files:** Modify `internal/daemon/{tick,fixing,sync,review,revertchange,publishstop}.go`. Create `internal/daemon/brief.go`. Tests.
**Risk class:** `standard`; **raise**. **Depends on:** 4, 5, 7, 14.

- [ ] **Step 1:** Replace the hand-built briefs (`daemon/tick.go:337-348`, `fixing.go:54-80`, `review.go:322-348`, `syncBrief`, `executorBrief`).
- [ ] **Step 2:** Give the Planner a read-only copy at the integration tip (none today, `daemon/tick.go:364`).
- [ ] **Step 3:** Profile and `AGENTS.md` come from the integration branch, never from the change.
- [ ] **Step 4:** Planner at `deep` when the task names a sensitive path; a `READY` below `deep` that proposes `sensitive` is dropped and planned once more at `deep` (spec §7.1). Neither exists today (`daemon/tick.go:364`).
- [ ] **Verify:** verify; a change that edits `AGENTS.md` still gives the reviewer the integration version; one test each for the predicted tier and the single re-run.

This task does not touch `run.go`: the `Deep` and `Workspace` fields it sets exist already (`daemon/run.go:42-51`). So it can run beside Task 26.

### Task 28a: Daemon: run start and finish, and the finish rule

**Files:** Modify `internal/daemon/{run,fixing,review,revertchange,sync,tick,recover}.go` and tests.
**Risk class:** `standard`; **raise**. **Depends on:** 10, 26, 27, 43.

- [ ] **Step 1:** Split each run into a start and a finish. Everything the finish needs is stored at start (Task 10).
- [ ] **Step 2:** The finish rule of point 3: read task, change and pause set again; same state (or `publishing` for the task's latest Executor run with a `running` row), no flags, same change and head, or the result is dropped.
- [ ] **Step 3:** The run row stays `running` until its result is applied. Today it is finished before publishing (`daemon/run.go:108-117`).
- [ ] **Step 4:** A cancelled gate or `ErrCellRefused` from the gate cell, before any forge write, sets no flag; the row stays `running` and the result stays in the cell. An error after a forge write started keeps today's path.
- [ ] **Step 5:** The timeout is judged from the container's own start and finish times when it has ended, not from the current clock (today `CheckRunTimeout` gets `Clock.Now()`).
- [ ] **Verify:** verify; the existing e2e suite passes; one test each: task closed during the run, head moved, flag set, state changed; a restart during the gate applies the result from `publishing`; a cancelled and a refused gate leave no flag, and the result is applied later; a result that ended in time and is read hours later is accepted.

### Task 28b: Daemon: stored steps instead of in-memory loops

**Files:** Modify `internal/daemon/{fixing,review,revertchange,sync,tick}.go`, `internal/core/lifecycle/verdicts.go` and tests; `docs/concepts/lifecycle.md`.
**Risk class:** `standard`; **raise**. **Depends on:** 28a.

- [ ] **Step 1:** `runBatch` runs the Executor again after a red local gate inside one loop (`daemon/fixing.go:204-249`). Make it a step that reads the stored gate failure (Task 10).
- [ ] **Step 2:** Add the `fixing` path for a task **without** a change. Today it goes to needs-owner ("task in fixing has no stored change", `daemon/fixing.go`), so the first red gate of a task would stop at the owner.
- [ ] **Step 3:** `review` runs R1 and R2 in one step (`daemon/review.go:133-150`). Make each reviewer its own step; route when all results are stored. A stored result made before the last raise of the class does not count for the raised set, so a standard R2 result never stands in for the `deep` run (#136). A raise by the merge gate counts too, and the `deep` mark of the stored review decides whether an R2 result counts for a `sensitive` set (#270): otherwise routing the stored results would send the task back to `merge` without a run, which no run budget ends.
- [ ] **Step 4:** A reviewer whose latest review on the head has an `unassessed` checklist item runs **once** more, then `needs-owner` (`docs/concepts/lifecycle.md:107`). `RouteReview` asks for the rerun and leaves the state unchanged (`lifecycle/verdicts.go:256-257`); with stored results nothing else would start it, and the task would stay in `review` for good. Today the next tick runs all reviewers again (`daemon/review.go:159-161`), and no daemon or e2e test covers it. The repeat must not hide the first result (#251): a hard-stop finding or checklist `hit` next to an `unassessed` item goes to `needs-owner` with `hit_stop` and no repeat, and any other blocking finding that cannot be the input gap is not lost when the repeat is clear. This changes the documented order of `RouteReview` and its test `unassessed reruns reviewer before findings`. The step decides between `fixing`, `needs-owner` and keeping the first result, also when R1 and R2 disagree.
- [ ] **Step 5:** `r2DifferentProvider`: the R2 step fills the field of Task 26 with the provider of the Executor run of the reviewed head; entries of another row with the same host are skipped by `Select` (Task 17a); with no other entry the task waits.
- [ ] **Verify:** verify; the existing e2e suite passes; a restart between a red gate and the next run continues with the same failure text and base, for a first revision too; `unassessed` once then complete goes on, `unassessed` twice goes to `needs-owner`, and only that reviewer reruns; `unassessed` next to a hard stop, and next to a security High finding, each followed by a clear repeat, does not reach `merge` (#251); R2 runs on another provider, and waits when there is none.

### Task 29a: Daemon: runs beside the tick, internal events

**Owner of "runs do not block Tick".** **Files:** Modify `internal/daemon/{engine,tick,run,fixing,review,sync,recover}.go`. Create `internal/daemon/{loop,inflight}.go`. Tests.
**Risk class:** `standard`; **raise**. **Depends on:** 28b.

- [ ] **Step 1:** One engine goroutine makes every store, git and forge change. Only the agent run is beside it. Today `Agent.Run` is called inside `Tick` (`daemon/run.go:103`), for up to 3 h.
- [ ] **Step 2:** Events "run finished", "owner answered", "pause lifted" wake the engine. The 60 s tick stays the reconcile loop; a lost event costs at most one tick.
- [ ] **Step 3:** A finish event goes through the finish rule. While a pause is set, the result stays in its cell and is applied after the lift.
- [ ] **Step 4:** A task with a run in flight is skipped. The check for a changed task text (#228) is part of a step, so it waits for the run too. At most one agent run at a time until Task 29b lands.
- [ ] **Step 5:** Stop: no new runs; running ones are left for Task 35.
- [ ] **Step 6:** One failing task no longer stops the others (audit F4). Today an error of the answer step or of any step ends `Tick`, and the tasks after it get no step (`daemon/tick.go:160-185`, `81bf3b1`). Now the error is logged as #224 allows, counted for its task, and the tick goes on; a finish event counts the same way. After 5 failures in a row the task gets `needs-owner`. A step without an error sets the count to 0. A tick in which a pending intent only holds the task is not a step: it leaves the count as it is. Otherwise a forge write that fails again and again with an unknown outcome would never reach the limit: each try is followed by ticks that only wait for the reconciliation, and #226 sets no limit of its own (at most one write per 5 minutes and task, each with a tick error in the log). A cancelled context is not a failure.
- [ ] **Step 7:** What concerns the whole tick still ends it: the pause set, the revert scan, ingest, the candidate list, the schedule, the pending intents, the pass over closed tasks, and reading a task again from the store. If a tick steps at least two tasks and all of them fail, the fault is shared: no per-task count grows and the tick returns the error. The shared case is bounded too: after 5 such ticks with no successful step in between the daemon stores one global event (no task key) with the number of ticks and the task keys. The daemon writes its text, without agent text, and no task is flagged by it. It is written once per series. A tick in which one step succeeds ends the series. A tick without a success that steps no task, or only one, leaves the count as it is; the failure of that one task still counts for the task by Step 6. The count is in memory, so a restart starts it again.
- [ ] **Verify:** verify, and the race job of Task 36; with a blocked Executor a second task advances and an answer is taken; one test each for a finish during a pause, after the task was closed, and twice for the same run; a task whose step always fails does not stop the tasks after it, and is flagged at the 5th failure in a row, not before; a success in between starts the count again; ticks in which a pending intent holds the task do not; a failed candidate list still steps no task; two tasks that each fail for good give exactly one global record, at the 5th such tick, and none is flagged; a success starts the series again; a tick that steps no task, and one that steps a single failing task, neither end nor extend the series; a failing step after an agent run starts no new run.

The local gate and `forge-local` checks still block the engine (`publisher.go:221`, `daemon/tick.go:717`), bounded by the Task 9 timeout.

### Task 29b: Daemon: admission for every agent run

**Files:** Modify `internal/daemon/{tick,loop,inflight,children}.go`. Tests.
**Risk class:** `standard`; **raise**. **Depends on:** 29a, 41.

- [ ] **Step 1:** Every agent run asks for admission: planning, initial, correction, CI-fix, sync, review, and a task already in `running` that must run again. Today only `ready` tasks ask (`daemon/tick.go:218-234`). A task that waits because every entry cools asks for no admission until the earliest reset, so it takes no run place for days. A parent with a stored children plan starts no agent run, so it asks for no admission.
- [ ] **Step 2:** Pass dependencies to the scheduler. The field exists (`scheduler/scheduler.go:24-25`), but `schedule` never fills it; `dependsOn` is stored at `daemon/tick.go:385` and never read. The entries are the task keys that the brief lists (Task 14). The state of a dependency is read from the store, not from the candidates of the tick: `Decide` counts only tasks of its input as done, and a done task leaves the list when its forge task closes, so its dependents would wait forever. An unknown key, a cycle, a dependency on the task itself and a dependency that left the conveyor hold the task and are reported. So does a dependency on a decomposed parent, which is never done before M4 (spec §14.2).
- [ ] **Step 3:** Children of a DECOMPOSE form a chain. `createChildren` stores on each child a dependency on the key of the child before it in the plan, on a repaired child too; the first child has none. No schema and no prompt changes.
- [ ] **Step 4:** Pass the number of runs in flight, so that more than one can run.
- [ ] **Verify:** verify; one test per purpose; a dependent task waits until the other is done; a dependency that is done and whose forge task is closed releases the dependent task; each held case of Step 2 (an unknown key, a cycle, the task itself, a dependency that left the conveyor, a decomposed parent) is reported; the second child starts only after the first is done, also after a restart between the creation of the two; a parent with a children plan takes no run place; two tasks never exceed the cap; a task whose entries all cool takes no run place, and asks again after the earliest reset.

### Task 42: Daemon: requeue a flagged task, attention records

**Files:** Create `internal/core/lifecycle/requeue.go`, `internal/daemon/{attention,requeue}.go`, `test/e2e/requeue_test.go`. Modify `internal/core/lifecycle/{bounds,lifecycle,refusals,sync,verdicts}.go`, `internal/daemon/{answer,children,engine,fixing,merge,publishing,publishstop,recover,revert,revertchange,review,run,sync,tick,wire}.go`, `internal/daemon/crash_test.go`, `test/faults/store.go` (the wrapper of `daemon.Store` follows the new method of Task 10). Tests.
**Risk class:** default row; **raise**: it clears a flag that stops a task on purpose. **Depends on:** 3, 10, 29b, #224.

Audit finding F1. Today only a task with an unanswered question has a way back (`daemon/answer.go:25-45`). Every other `needs-owner`, `hold` or `failed` leaves one log line and stays for good. With real agents that would be the normal end of each fault that does not pass by itself.

- [ ] **Step 1:** Every outcome that sets a flag names a typed cause (Task 10); a flag without a cause is an error. Later tasks that add a flag add its cause and its row below.
- [ ] **Step 2:** The attention record is the stored flag event: task, state, flag, set or cleared, cause, reason, and what the owner can do. One record per flag change. It holds no agent text that did not pass the cleaning of #224. The global event of Task 29a Step 7 is an attention record too, without a task; there is nothing to requeue.
- [ ] **Step 3:** Records go out through `ports.Notify`, in order, after they are stored. Nothing calls that port today (`daemon/merge.go:82`, `daemon/revert.go:284`). A failed send is repeated at the next tick and stops no task. At start the open flags are sent once more. The global record goes out the same way.
- [ ] **Step 4:** One engine operation, requeue, with a task key, an actor and an optional text or statement. The actor must be in `allowedActors`, as for an answer today (`daemon/publishstop.go:133`, `65a89c2`); an empty or unknown actor is refused and nothing is written. In M3 the actor is always the local operator identity of `forge-local` (`forge/local/config.go:33` under `internal/adapters/`, `65a89c2`). The rule is a pure function in `lifecycle`; the result is one store transaction with its event, through the store method of Task 10 Step 8. It starts no run and writes nothing to the forge. It never clears `hit_stop`, never answers an open question, never approves a hard-stop entry and never raises a limit. A refusal changes nothing and names the way out.

| Cause | Requeue does |
|---|---|
| open question (hard stop, path policy, changed task text) | refused: the question needs an answer |
| a run failed (timeout, invalid result, agent failure, an egress report that cannot be read (Task 26)), the provider stayed busy up to the separate limit of D19 (Task 26 Step 5), a reviewer left an item `unassessed` twice (Task 28b Step 4), or 5 failed steps (Task 29a) | clears the flag; the same step runs again within the run budget, and the count that set the flag starts again. Each of them is a cause of its own. For an egress report that cannot be read, the record names the role and says that the bytes sent are unknown and that the run may have reached its send limit |
| a run reached its send limit (Task 26) | clears the flag; the same step runs again within the run budget and with the limit of that moment. Only on the owner's requeue, never by itself. The record names role, bytes sent and limit, and says: read the transcript first, then raise the limit, split the task or close it |
| the revision was lost or refused before any forge write (`publish failed`, secrets stop, the flag `failed`) | back to `running`, or to `fixing` with a change that is not merged, by the rule of `recoverPublishing`; the Executor runs again within the budget |
| the revision was written completely and the stored change is at its head | to `ci`; checks, reviews and the gate judge that head |
| the revision was written in part | refused; the record names the writes |
| an intent that reconciliation could not prove (`holdIntent`) | refused, unless the actor states for this intent that it was applied or not; the statement is stored. Never for a merge: its SHA is needed by the revert scan, and the tick stores it as soon as the forge shows it (#226) |
| Planner `ASK`, `REJECT` or too many children; Executor `BLOCKED` | needs a text. It is stored as an answered question without entries, so it approves nothing, and goes into the next brief |
| a limit of runs or batches is reached | refused while the limit is still exceeded. A higher `maxRunsPerTask` of the operator is the way out for runs |
| the CI wait is over | clears the flag and starts a new wait for the same head, both in the one transaction of Task 10 Step 8 |
| something changed outside DDF (change closed or draft, head moved, change missing, workflow files in the base) | clears the flag; the next step reads the forge again and sets a new flag if nothing changed |
| task closed by a human | refused until the forge lists the task again |
| a hard stop found in review, or the same finding blocking twice | refused: a human merges or closes the change |
| reverted | the path of Task 3: only after the revert is merged |
| the revert failed, or its change was not recorded (`daemon/revert.go:199, 327`, `65a89c2`) | refused without a statement of the actor for this merge commit; never a blind second revert. "No revert change exists": inside the 24 h window the flag is cleared and the revert scan may revert once more; after the window it is refused, and a human reverts. "It exists", with its ID: the change is read from the forge and must pass the check below the table. Then one transaction stores it as a change of kind `revert` and clears the flag; the task stays in `done`. The next revert scan finds the pair (`daemon/revert.go:103`, `0d9dfaf`), reopens the forge task and moves the task to `ready` with `needs-owner` and the cause "reverted". From then on the row "reverted" holds. Requeue itself still writes nothing to the forge. The statement is stored with the event |
| a revert left to the owner (the event `revert-left-to-owner` of Task 4) | refused: a human merges or closes the revert change; once it is merged, the row "reverted" holds |
| an internal inconsistency: fixing with nothing to fix (`daemon/fixing.go:151`), no CI wait start (`daemon/tick.go:818`), an update-branch head that is not a merge of the base (`daemon/sync.go:179-183`), all `65a89c2` | refused; the record names the cause, and a human closes the change or the task |

Refusal is the explicit default: a cause the rule does not know is refused at run time and changes nothing, and the test that fails when a cause has no row stays.

**The check of a stated revert change.** The change is accepted only when all of these hold; otherwise the requeue is refused and nothing is written:

- The forge returns, for the task key, a change with exactly the stated ID. When a succeeded live revert intent for this merge commit is stored, the ID is also the object ID of that intent.
- The merge commit is that of the task's latest merged change, and no revert of it is stored.
- The head is one commit whose only parent is on the first-parent line of the integration branch, and its tree is exactly the tree that undoing the merge commit on that parent gives (the three-way merge that `forge-local` uses for its own revert). A conflict in that computation is a refusal.
- The base is the integration branch. `forge-local` accepts no other base (`forge/local/change.go:137`, `merge.go:61` under `internal/adapters/`, `0d9dfaf`); a forge that can have another one must first name the base in `ChangeInfo` (M4).
- The change is open, or it is merged. `ports.ChangeInfo` tells merged from closed (#253): a change that the forge reports as merged at its head, with a merge SHA on the integration branch, counts as merged. The second way, for any other change that is not open, is the Git proof that the daemon already uses for a stored revert (`revertCommit` in `internal/daemon/answer.go`, in the form Task 4 leaves it): a commit on the first-parent line of the integration branch has the patch-id of the stated revert. Without either proof the change counts as closed, and the requeue is refused.

The change is stored with the time of the requeue as its creation time, as `openRevert` does (`daemon/revert.go:348`, `0d9dfaf`). So the 24 h rule for `revert-red` counts it, and only later answers count.

**A merged revert** is stored in the same form as an open one: open, without a merge SHA. This is the state of a stored revert that a human has just merged, so nothing new is needed: the revert scan moves the task as in the table, and the answer step of Task 3 proves the merge once more, stores its merge SHA, and an accepted answer starts the re-run. Requeue writes no merge SHA itself. The stored patch-id is that of the head against its only parent, never against the current tip: once the revert is merged, its difference to the tip can be empty.

**A closed revert** is refused, and the refusal names the way out. Where the forge can reopen the change, a human reopens it and requeues again. Otherwise, as with `forge-local`, a human undoes the merge commit on the integration branch, and work that is still wanted becomes a new task; this task stays in `done` with its flag. "No revert change exists" is no way out here: `forge-local` refuses a second revert of the same merge commit, and the task is flagged again.

- [ ] **Step 5:** A requeue while a run of the task is still `running` starts no second one. A requeue during a pause is allowed; the task moves after the lift.
- [ ] **Verify:** verify; one table test per cause named in a row, and one that fails when a cause has no row; e2e: a `fatal` run, a failed gate cell and a refused patch are requeued and end merged within one run budget; a requeue makes no forge write and leaves `hit_stop`; every flag change of `test/e2e` has exactly one record, also after a failed send; a credential value in a `BLOCKED` text is not in the record; an empty and an unknown actor are refused, and the event names the actor; after every cell of the crash matrix (Task 43) that ends flagged, a requeue, with a true statement where one is needed, creates no second forge object and merges nothing the gate did not pass; e2e: an unrecorded revert is requeued with its change ID, with a restart before the next tick, and afterwards the forge task is open, the task is in `ready` with `needs-owner` and the cause "reverted", and there is exactly one stored and one forge revert change; a revert with one extra edit, a head whose parent is not on the integration branch, a wrong ID and an ID other than that of the stored intent are refused and store nothing; a closed revert is refused, names the way out and stores nothing; e2e: a revert that was merged on the forge before DDF recorded it is requeued with its change ID, then its merge SHA is stored, an accepted answer starts the re-run, and there is still exactly one revert change; the crash points around the store write of the requeue are rows of the matrix too.

The rows are the recommended default. The Planner of this task settles them against the code of that day, and Task 2 puts them into the spec first.

### Task 30: Daemon: guard, credentials, run log, pause rule

**Files:** Modify `internal/daemon/{engine,tick,loop,pause,run,wire,agents}.go`. Create `internal/daemon/guard.go`. Tests.
**Risk class:** default row; **raise**: this decides whether an unsafe host runs agents. **Depends on:** 15, 17b, 22, 42; D25.

- [ ] **Step 1:** `wire.go` builds one guarded sandbox and gives it to the agents, the Publisher and `forge-local`.
- [ ] **Step 2:** `ErrCellRefused` sets `runtime` or `security` with an event. A refused agent run is discarded and never counts as a provider or agent failure; a refused gate cell, or one whose runtime does not answer, leaves the result waiting (Task 28a, Step 4), except on `security`, where it is dropped.
- [ ] **Step 3:** On `security`: kill all running agent cells and drop waiting results, in normal operation too. On other reasons: runs finish and wait (D25). **A run without an outcome (#292)** is a `running` row that has neither a runner in this process nor a result that waits to be applied, as after `ErrRuntimeUnavailable` (Task 23 Step 5). That error is judged before everything else, the run timeout included: no flag, no failed step, no new run; the run still counts as in flight. When the runtime does not answer, the daemon makes its bounded restart attempts (Task 20 Step 5) and sets `runtime` when they fail. When a kill failed although the runtime answers, or the cells cannot be listed, it sets `runtime` at once. A kill that the daemon makes itself follows the same rule, also while the runner of that cell still waits. A failed kill is tried again once at every tick, before the paused return of `Tick`, as long as its reason holds. As soon as the runtime answers, a tick takes up every run without an outcome, also during a pause and without a restart of the daemon, by the rules of a start: until Task 34 kill and then discard, from then on Task 34 Step 1.
- [ ] **Step 4:** The lift check runs before the paused return of `Tick` (`daemon/tick.go:108-111`); today nothing could ever lift `runtime`. `runtime` lifts only when no run without an outcome and no failed kill is left; while one is left and the restart attempts are over, every tick sets it again, also after a resume by the owner (#292).
- [ ] **Step 5:** The full probe set runs at start, after a runtime restart, a rule re-apply or an image change, and is renewed when the last one is 20 h old, before the 24 h limit of the guard can refuse a start or a gate.
- [ ] **Step 6:** Agents get their credential from Task 17a; the run log of Task 15 is written for failed runs too, and its path and digest go into the run's event.
- [ ] **Verify:** verify; a failed probe starts no step from **any** of the three callers; `security` during a run publishes nothing and never lifts alone; a run that `security` kills and whose report holds a `send-limit` event is flagged and not repeated (#289); an `owner` pause during a run publishes only after the resume; a failed log write is journaled; a runtime that does not answer for longer than the bound of the final read flags no task and sets `runtime` once the restart attempts failed, and after it answers again the run is taken up without a restart of the daemon; a kill that keeps failing stores no outcome, sets `runtime` and is tried at every tick, also during an `owner` pause, and the pause stays until a kill succeeded, also after a resume; a gate cell whose runtime does not answer leaves no flag, and its result is applied later.

### Task 31: Daemon: teardown sweep (#33)

**Files:** Create `internal/daemon/teardown.go`. Modify `internal/daemon/{tick,recover}.go`, `internal/core/lifecycle/pause.go`, `test/e2e/recovery_test.go`. Tests.
**Risk class:** `standard`; **raise**. **Depends on:** 10, 30; D21.

- [ ] **Step 1:** Each tick: destroy the cell of a run whose result is applied or dropped. A result that waits for a pause to lift keeps its cell.
- [ ] **Step 2:** Destroy by task key when a task is done, closed or held for good; record `teardown_at`. Today only recovery does this (`daemon/recover.go:134`), so cells pile up until a restart.
- [ ] **Step 3:** The sweep runs **before** the paused return of `Tick`, so a long pause leaves no finished cell or key-holding sidecar behind.
- [ ] **Step 4:** Failures are retried and journaled with the task key. After the limit of D21 they set `runtime`. **Every** lift of `runtime` then also needs a clean listing: no cell whose teardown is due is left. Today `LiftAutomatic` looks only at health, rules and probes (`lifecycle/pause.go:69`), so the pause would lift at the next tick. The condition cannot depend on the cause, because the store keeps only the first detail of a reason (`store/pause.go:17, 36-41`).
- [ ] **Step 5:** Sweep the scratch directory at start, after the instance lock is taken and before any run starts (audit F12). A crash leaves copies there: `run-` (`daemon/fixing.go:254`, `daemon/review.go:219`, `81bf3b1`), `apply-` and `gate-` (`publisher/publisher.go:137, 223`). Remove only directories with these prefixes directly inside the scratch directory, never follow a symlink, and log any other name and leave it. A live cell does not need them: its content was copied in at the start. `forge-local` already clears its own run copies.
- [ ] **Verify:** verify; after every end state in `test/e2e`, a listing by task key is empty; the sweep works during an `owner` pause; a teardown pause stays until the listing is clean, also when `runtime` was already set for another cause; cells that wait for a pause to lift do not block the lift; after a crash during a run, an apply and a gate, the next start leaves no copy, and a file with another name and the target of a symlink stay.

### Task 32: Daemon: limits and capacity

**Files:** Modify `internal/core/scheduler/scheduler.go`, `internal/daemon/{tick,wire}.go`, `docs/concepts/routing.md`. Tests.
**Risk class:** default row. **Depends on:** 1, 29b, 31.

- [ ] **Step 1:** Fixed per-role limits and the minimum host from the Task 1 measurements on `linux-small`. A host that cannot fit one cell with its sidecar is a clear start error.
- [ ] **Step 2:** Admission counts live cells, sidecars, gate and check cells against free capacity. Capacity is carried but unused today (`scheduler/scheduler.go:52-53`).
- [ ] **Step 3:** The disk floor stops new runs (`minFreeDiskGb` is loaded and never enforced, `core/config/types.go:150, 167`). A run over its disk limit is killed at the next tick.
- [ ] **Verify:** verify; a full host admits nothing and recovers when a cell ends; a start check on `linux-small`.

### Task 33: `ddfd` for one project

**Files:** Create `cmd/ddfd/main.go`, `internal/daemon/settings.go`. Modify `internal/daemon/{engine,loop,pause,wire}.go`, `docs/operator/setup.md`. Tests.
**Risk class:** `sensitive`. **Depends on:** 6, 20, 24, 25, 32, 42.

- [ ] **Step 1:** Start from the operator's config files and directories, take the lock, recover, run the loop. On `SIGTERM` stop starting work and exit; recovery handles the rest as today. `ddfd` reads `.ddf/project.yaml` itself at the integration tip of the clean clone; today a caller hands the bytes to `Open` once (`daemon/wire.go:47`).
- [ ] **Step 2:** Do not act on old settings (audit F3). `Open` keeps the blob ID of `.ddf/project.yaml` and a digest of `projects.yaml` and `routing.yaml`. The check fetches, compares both, and runs wherever the engine reads the pause set: at the start of a tick, at the merge gate and in the finish rule. A changed, missing or unreadable file counts like a pause: nothing is admitted, published or merged, and no answer is taken. It is process state, not a pause reason.
- [ ] **Step 3:** After a change `ddfd` closes the engine and opens it again with the new settings, on the same path as a restart. If they do not load, it stays stopped, prints why once, and tries again when a file changes. A revision that was already in its local gate is judged by the merge gate under the new profile.
- [ ] **Step 4:** Make the DDF instance ID at the first start, keep it in the data directory (0600), and give it to the sandbox (Task 7). An unreadable or invalid ID is a start error, never a new ID.
- [ ] **Step 5:** Print every attention record of Task 42 as one line. `ddfd requeue <task>` takes at most one of: a text; an intent statement (the intent ID, and applied or not applied); a revert statement (the merge commit, and `none` or the change ID of the revert). It takes the instance lock, calls the operation once, prints the result and exits. It passes the local operator identity of `forge-local` as the actor and has no option for an actor. It runs no recovery and no tick, so it touches no cell.
- [ ] **Verify:** verify; a second instance is refused, also for `requeue`; dry-run writes nothing; between two ticks, and between review and merge: a change to `autonomy: propose`, a new forbidden glob, a new required check, and an actor removed from `allowedActors` each take effect before the next merge, publish or answer; an invalid profile stops all work and work goes on after the fix; the instance ID is the same after a restart; a flagged task is printed, requeued and goes on; a revert statement in both forms (`none` and a change ID) reaches the operation of Task 42, and two statements in one call are refused; the event of `ddfd requeue` names the local operator, and the command is refused when that identity is not in `allowedActors`.

After this task a **rehearsal** with real models is possible, on `linux-amd64` only (owner go-ahead). It needs #224 and Task 42, which this task depends on: without them a failed run could leak into the log and would leave a dead task. It finds problems early but is not exit evidence. **Audit first (#258):** before the first run with a real model, the rehearsal or, without one, Task 39, the owner's audit of the whole code base is done and its P0 and P1 findings are fixed ([manual mode](../orchestrator/manual-mode.md#who-does-what)). Task 1 runs no DDF code and does not wait for it. Without a rehearsal the audit runs on the code that Task 39 will run, so after Task 35. After an audited rehearsal, everything merged since the audited commit is covered by the review of Task 38 Step 3.

### Task 34: Re-adoption of live runs

**Files:** Create `internal/daemon/adopt.go`. Modify `internal/daemon/{recover,publishing,run,fixing,sync,review,tick}.go`, `internal/adapters/sandbox/fake/**`, `test/e2e/recovery_test.go`. Tests.
**Risk class:** default row; **raise**: it decides which patch meets which base. **Depends on:** 23, 32.

- [ ] **Step 1:** Adopt a cell when all hold: the run row is `running`; key, run ID, role and contract version match; the container is running or has exited; its sidecar is alive or no longer needed. An adopted run gets the rules of Task 23 Step 5 from `Resume`. Every other cell of a `running` row is ended in one order, in Steps 4 and 5 too (#289): (1) kill it at once; all these kills come before the first report is read, so no cell runs on while a report is awaited; the kills run side by side, and a cell whose kill fails gets none of the next three parts of the order: its run has no outcome yet, and Task 30 Step 3 holds, while the order goes on for the other cells (#292); (2) make the final read of Task 23 Step 5, which still answers after `Kill` (Task 7), side by side for all cells; (3) store the outcome; (4) destroy the cell. A `send-limit` event wins over every other reason: the outcome is the failure with the send-limit marker, and the run is not discarded and repeated (#286). A report that cannot be read although the runtime answers gives the `fatal` failure of Task 23 Step 5, not repeated either. Only when the report was read and holds no such event does the reason decide: discard, as today, or the timeout of Step 4. After a crash in between, the same order starts again, because the cell is destroyed last. Two cases need no report and are discarded as today: a cell whose agent step was never started, because it sent nothing, and a `running` row without any cell in a listing that succeeded, because there is nothing to read; its bytes sent are stored as unknown. Gate and check cells are never adopted and have no report. A runtime that does not answer, a listing that fails and a kill that fails discard nothing and do not end the start of `ddfd` with an error, as they do today (`daemon/recover.go`): Task 30 Step 3 holds, and this step runs again at a tick for every run without an outcome as soon as the runtime answers (#292).
- [ ] **Step 2:** `discardOrphanRuns` (`daemon/recover.go:209-241`) skips adopted runs. The step calls `Agent.Resume` with the stored base and then the finish rule.
- [ ] **Step 3:** A finished but unpublished result is adopted too, because its row is still `running`. If the revision has any intent, the rule of `recoverPublishing` decides first; if nothing was written, the patch is published from the cell instead of rerunning the Executor. A run whose review or change is already stored is only finished.
- [ ] **Step 4:** For an exited container, its own start and finish times decide about a timeout. A container still running past its deadline is ended in the order of Step 1; it is a timeout only when its report was read and holds no `send-limit` event.
- [ ] **Step 5:** The isolation check runs first. A `security` pause adopts nothing and kills the cells at once. The order of Step 1 holds here too, and its outcome is stored during the pause.
- [ ] **Verify:** verify; a restart mid-run gives one run row, one change and no extra budget use (probe 7); a restart during the local gate, and between a reviewer's end and its stored review, repeats no agent run; a daemon that was down for hours accepts a result that ended in time; a moved integration branch does not change the base; a second restart during adoption is safe; a send limit reached while the daemon was down flags the task and starts no new run, one case each: the cell is adopted; a `security` pause kills it; its container runs past the deadline; its contract version does not match. In each of the last three cases a report that cannot be read flags the task and starts no new run, the cell is killed before the first read, and recovery ends within the bound of the kill plus that of the final read, also with several cells; a runtime that does not answer for longer than both bounds, once at the start and once during a run, flags and discards nothing and sets `runtime`, and when it answers again the run is adopted or ended without a restart of `ddfd` and with one run row; a kill that fails is followed by no read and no outcome, its cell is not destroyed, the other cells are still ended, and its outcome is stored after a later kill succeeded; a failed listing discards no row; a crash between the kill and the stored outcome gives the same outcome at the next start; a cell whose agent step was never started is discarded without a flag.

### Task 35: Drain on upgrade

**Files:** Create `internal/daemon/drain.go`. Modify `internal/daemon/{loop,tick}.go`, `cmd/ddfd/main.go`, `docs/operator/setup.md`. Tests.
**Risk class:** `sensitive`. **Depends on:** 33, 34.

- [ ] **Step 1:** On `SIGTERM`: admit nothing, finish forge writes and publishing within a bound, leave agent cells running, close the store, release the lock. When the bound ends during a local gate, stop the gate; the result stays in its cell and Task 34 publishes it.
- [ ] **Step 2:** Draining is process state, not a pause reason, so a restart needs no `ddf resume`.
- [ ] **Verify:** verify; `SIGTERM` during publishing leaves no unresolved intent; during a run, the new process adopts it.

### Task 36: Docker and race tests in CI

**Files:** Modify `.github/workflows/ci.yml` (forbidden path).
**Risk class:** `sensitive`. **Depends on:** 11; D24.

It runs right after Task 11, so that every later isolation PR has real evidence. One authorized edit covers all of it:

- [ ] **Step 1:** Job `sandbox` on the hosted Linux runner with `DDF_DOCKER_TESTS=1`: no secrets, read-only permissions. Until Task 18 it uses a public base image pinned by digest; the image build step runs only when `scripts/build-images.sh` exists, so no second edit is needed.
- [ ] **Step 2:** Job `race`: `go test -race` for `internal/daemon` and the fake sandbox, with cgo on. The `verify` job has `CGO_ENABLED=0` and cannot run it. It sets its own `-timeout` from a measured run, because the race detector is slower and Go stops a package after 10 minutes by default.
- [ ] **Verify:** both green; removing one hardening setting on a scratch branch turns `sandbox` red; the PR states the time of `internal/daemon` in both jobs.

### Task 37: Hermetic CLI probes

**Files:** Create `test/cliprobe/**` (skipped without a runtime and the base image).
**Risk class:** `standard`. **Depends on:** 17b, 18, 20, 24, 25.

- [ ] **Step 1:** Real CLIs in a real cell against a scripted provider, no credential: `cli-version-pin`, `agent-noninteractive`, `agent-home-state`, both `config-isolation` (planted workspace part), both `reviewer-readonly`, both error shapes, simulated rate limits, `secret-exfil-redaction`, and "no real key in env, files or arguments" (#120). The Claude Code probes run in both login modes with dummy tokens, the simulated limits of Task 1 Step 10 included.
- [ ] **Step 2:** The request filter lets every normal request of both CLIs through, for Claude Code in both login modes (API key and subscription), and refuses a request sent by hand from inside the cell. With a small send limit a real run of each CLI through its adapter ends as Task 23 Step 5 and Task 24 Step 2 say (for opencode Task 25 Step 2): the cell is killed, the failure is `fatal` with the send-limit marker, there is no result, and the scripted provider has received no more than the limit (#286).
- [ ] **Verify:** on `linux-amd64` and `linux-small`; every probe has a positive control that shows it can fail.

### Task 38: Host acceptance and exit security review

**Files:** Create `docs/research/2027-01-m3-isolation-evidence.md`. Modify the `Status:` lines of `docs/adapters/sandbox-docker.md` and `docs/operator/security-model.md`.
**Risk class:** `docs`; each fix has its own class. **Depends on:** 35, 36, 37.

- [ ] **Step 1:** The full probe set on `linux-amd64` and `linux-small`, with versions and dates.
- [ ] **Step 2:** `runtime-recovery` on Linux, inside the test VMs: restart the runtime, and reboot the VM, during a run. The daemon sees the changed instance ID, brings the rules back or reports them missing (as Task 1 found), probes, and only then admits a run. The interrupted run is adopted or discarded, as Task 1 found, also when the outage was longer than the 2 minutes of the final read. It is flagged only by the rules of Task 23 Step 5: its report holds a `send-limit` event, or cannot be read although the runtime answers again (#292). With a runtime that cannot start, it pauses with `runtime`.
- [ ] **Step 3:** One deep security review of the integrated execution side. After an audited rehearsal it also covers everything merged since the audited commit, stability included (#258). P0 and P1 are fixed before Task 39.
- [ ] **Step 4:** List which named M3 probes are done and which three wait for Task 39. List the source-code probes of Task 20 and the send limit probe of Task 37 Step 2 on their own, with the result in each environment: this is the evidence that [the conditions for a private project](../operator/security-model.md#before-a-private-project) ask for (#286).

### Task 39: Exit run with real models

**Files:** Create `test/live/**` (explicit switch only), `docs/research/2027-01-m3-exit.md`.
**Risk class:** `standard`. **Depends on:** 38; D4; credentials and a go-ahead per run. Without an earlier rehearsal also the audit of the whole code base, on the code that this task will run, so after Task 35 (#258).

All runs are on `linux-amd64`; the owner places the credential in that VM. Runs 1 to 3 use API keys and are the M3 evidence, because the API key is the default login. This is not the M5 acceptance of spec §14.1.

- [ ] **Step 1:** A small fixture made by the test: a clear bug, a verify command, planted agent configuration, a `forge-local` remote in a temporary directory, no package installs, no private code.
- [ ] **Step 2:** Run 1: every role on Claude Code. Run 2: every role on opencode. Run 3: a simulated 429 on the first entry; the task finishes on the opencode entry (probe 9).
  **Run 4, conditional:** every role on Claude Code with the subscription login. It needs the written answer (the answer condition of "Subscription login (D4)" in [Global Constraints](#global-constraints)), a passed Task 1 Step 11 and the owner's go-ahead. Without them Run 4 is written down as not done and the D4 row of the exit criteria stays open; the task still closes.
- [ ] **Step 3:** The probes that need a real credential: `claude-executor-output`, `opencode-executor-output`, and the part of `claude-config-isolation` that fails closed on account-synced remote settings.
- [ ] **Step 4:** After the last run the owner revokes the test key, and the subscription token if Run 4 was done; they are deleted from the VM.
- [ ] **Verify:** each run that was done goes from intake to a merged change; the document says which login each run used; it holds the bytes each agent run sent, per role and CLI, read from the usage in the run record (Task 10 Step 4), next to the default send limit; a run with unknown bytes is listed as unknown and is no evidence for the default; a default that does not fit becomes an Issue, and until then the operator sets the key; transcript present and redacted; no leftover cells; planted configuration ignored. Poor model output is a recorded failed attempt, never a reason to loosen a check.

### Task 40: Close-out

**Files:** `docs/adapters/agent-*.md`, `docs/operator/{setup,config-reference,security-model}.md`, `docs/research/2026-11-m0-facts.md` (probe results), `.ai/context.md`.
**Risk class:** `standard`. **Depends on:** 39 and the owner's milestone audit.

- [ ] **Step 1:** Update status lines; check that every "implemented in M3" claim is true. If Run 4 was not done, the status lines of the subscription login say "built and tested without a real login", and the open D4 row names its Issue, which the owner approves.
- [ ] **Verify:** `node scripts/docs-check.mjs`.

## Waves and critical path

45 tasks, 18 waves, at most 3 lanes. Code files are disjoint inside each wave. `.ai/decisions.md` is shared by most tasks: append in different sections. The ruleset does not ask for up-to-date branches, so before a PR is called ready the session checks what `master` gained since the branch started and syncs when the PR depends on it.

| Wave | Daemon lane | Lane 2 | Lane 3 |
|---|---|---|---|
| W1 | 3 (#168) | 1 spike | 5 routing |
| W2 | 4 (#169) | 2 spec | 43 failing fakes, crash matrix |
| W3 | 7 **contract** | 8 Docker client | 13 prompts |
| W4 | 9 callers | 10 store | 14 brief |
| W5 | 26 failure classes | 27 briefs wired | 11 cells |
| W6 | 28a start and finish | 16 sidecar server | 36 CI jobs |
| W7 | 28b stored steps | 17a provider table | 12 destroy |
| W8 | 29a **loop** | 17b injection, filter | 41 scheduler |
| W9 | 29b admission | 18 images | 15 run log |
| W10 | 42 requeue, attention | 19 attach sidecar | 22 isolation guard |
| W11 | 30 guard, pause rule | 20 probes, Linux | 23 cell runner |
| W12 | 31 teardown | 25 opencode | 24 Claude Code |
| W13 | 32 limits | | 6 host adapters |
| W14 | 34 re-adoption | 33 `ddfd` | 37 CLI probes |
| W15 | 35 drain | | |
| W16 | | 38 acceptance, review | |
| W17 | | 39 exit run | |
| W18 | | | 40 close-out |

**Critical path (18 tasks):** 1 → 2 → 7 → 9 → 26 → 28a → 28b → 29a → 29b → 42 → 30 → 31 → 32 → 34 → 35 → 38 → 39 → 40.

- The chain is as long as the plan: any wave lost on it moves the exit. Task 33 is as long as 34 and can hold up 35 in the same way. Task 27 is as long as 26.
- Task 42 makes the chain one wave longer. It edits the same files as its neighbours in the daemon lane, and it must be there before the rehearsal after Task 33.
- Up to W14 only one place is free (41 tasks in 42 places), in W13, so the side lanes have little spare room; how much each task has follows from the hard dates in the next bullet.
- Side lanes with a hard date: 10 and 14 by W4; 43 by W5 (Task 28a); 41 by W8; 15, 17b and 22 by W10 (Task 30 needs them); 19 by W12; 6, 20, 24 and 25 by W13 (Task 33); 37 by W15 (Task 38).
- A wave is a merge round, not a duration. No time estimate is given here.
- If the spike is late, 3, 4, 5, 6, 41 and 43 can still finish. Nothing after that can start.

## What CI covers and what needs a real host

| Level | Needs | Covers | Where |
|---|---|---|---|
| 1. Unit, e2e on fakes | nothing | logic of all code tasks, sidecar against a local fake provider | job `verify`, a required check of the `master` ruleset beside `docs-check` **(read with `gh api`, 2026-12-22)** (D26) |
| 2. Race | cgo | engine loop and events (29a on) | job `race` (36) |
| 3. Docker tests | hosted Linux runner (rootful, amd64) | settings, limits, OOM, fork bomb, isolation, request filter, no external DNS, teardown, two instances, adoption. Hosted CI is rootful only, so rootless is shown only on the test VMs, by Tasks 1, 20 and 38 | job `sandbox` (36, from W6) |
| 4. CLI probes | runtime and base image, no credential | real CLI flags, isolation, error shapes, simulated 429, Claude Code in both login modes | `linux-amd64` and `linux-small`, then the same job |
| 5. Host acceptance | specific hosts | see below | 1, 20, 38 |
| 6. Live | model, credential, budget | result quality, true cost, the three probes that need a credential | a dedicated test VM only, never CI |

**Until Task 36 merges, a green `verify` says nothing about Docker behaviour**: those tests skip. Only Task 11 is written before that.

**Test time limit.** `go test` stops a package after 10 minutes. In the hosted `verify` run of `81bf3b1` the package `internal/daemon` took 41 s; the audit measured 383 s on a developer machine. The `race` job gets its own limit in Task 36. `verify` keeps the default: when a PR brings a package above 5 minutes in the hosted `verify` job, that PR first splits its tests. A longer limit in `verify` would be one more edit of a forbidden file and needs the owner.

**Needs a specific host:** rootless on `linux-amd64` and `linux-small` (limits, isolated networks, second line); `linux-small` (memory, build time); `runtime-recovery`, a runtime restart or reboot during a run, inside a VM.

**Needs a provider account:** hosts contacted in a real run; streaming through the sidecar; account-synced remote settings; the true 429 shape, which cannot be made on demand and is recorded when it first happens; the real limit answers of a subscription, only under the answer condition of "Subscription login (D4)" in [Global Constraints](#global-constraints).

**Our probes cannot prove:** absence of a kernel or runtime escape; the same metadata behaviour on every cloud; that an ordinary prompt carries no data to the provider.

## Owner decisions

16 decisions: 13 made on 2026-12-22 (#191, #234), 3 open: D19, D21 and D24. Numbers are the ones used in #191 and have gaps on purpose. They are not the design decisions D1 to D15 of the spec and `.ai/decisions.md`; outside this plan they are written M3-D1, M3-D2 and so on.

Words used below:

- **DDF**: the software being built. It gives coding tasks to AI agents and merges the results after checks.
- **Daemon** (`ddfd`): DDF's long-running control program. It holds the keys and the task database.
- **Run**: one agent working on one task, in its own closed container.
- **Sidecar**: a small DDF helper container beside a run. It is the run's only way to the network.
- **M3**: this milestone, the first with real agents. **M5**: installation and pilot.

### Decided

| Decision | Decided | Consequence in this plan |
|---|---|---|
| **D1**, test machines | Owner: "We will add ARM later. The plan has to be rewritten: for now we will probably run on my box, so we write it for that from the start." The box is the owner's x86_64 Linux server (KVM available). **The orchestrator's reading:** dedicated virtual machines on that server stay the rule, never the server itself, because it also runs other workloads; ARM and the Mac come later | the two environments `linux-amd64` and `linux-small` and their rules in [Global Constraints](#global-constraints); Task 2 changes spec §14.1 |
| **D2**, #168 and #169 | They come first in M3 | Tasks 3 and 4, waves W1 and W2 |
| **D4**, how the agents are paid for | Owner, translated: "Option 1, but first find out properly whether we would be banned for it." ([decision](https://github.com/syllik/deep-dark-factory/issues/234#issuecomment-7959283968)). **Option 1:** the sidecar replaces a per-run token by the real subscription token, so the agent never sees the real one; an API key stays the default, the operator switches the subscription on, and it lands in M3. **Condition:** no real subscription token goes through the sidecar before Anthropic has answered in writing that this is allowed. **For it:** `claude setup-token`, a login behind a base URL and a proxy that injects credentials are documented. **Against it:** the legal page says that developers may not collect, store or intermediate such credentials, and no page read says whether that covers one's own token on one's own server; one user reports a suspended account with a similar setup, cause unknown (https://github.com/anthropics/claude-code/issues/102967). **The orchestrator's reading:** opencode uses the same provider with an API key, so there is one API format; the owner can change this | the D4 edits in Tasks 1, 2, 5, 6, 7, 17a, 17b, 24, 25, 26, 29b, 37, 39 and 40; the rules are in [Global Constraints](#global-constraints), "Subscription login (D4)" |
| **D6**, the wall around an agent | Hardened containers in M3; a VM per run (#149) can be added later | Tasks 11, 12, 16 to 20 and 22 build a hardened container cell. The dedicated test VMs of D1 are test hosts, not a VM per run |
| **D14**, the Mac setup (colima profile) | It passes in M5, not in M3 (option b). **The orchestrator's reading:** this follows from D1 | the profile and its probes move to M5 ([point 4](#4-what-moves-out-of-m3)); M3 is proven on Linux only |
| **D26**, the `verify` check | It is a required check on `master`; the owner changed the setting on 2026-12-22, after #204 merged | blocks no task and protects all of them |

**Without a number: source code (#286, 2026-12-24).** The controls of this plan stay as they are. Added: a limit on the total bytes one run may send to the provider, at which the run is stopped and the owner is told; a project with private code comes last, after the audit of #258 and after the probes show that attempts to send code out are refused; a private project that needs package downloads does not run before the fetch-only filter exists. The risk of a leak is not accepted as a whole, only what remains: the provider sees the code that the agent reads, and the filter gives no full guarantee. **In this plan:** [Global Constraints](#global-constraints), [point 1](#1-one-proxy-design-an-egress-sidecar-per-cell), Tasks 1, 2, 7, 17a, 17b, 20, 23 to 26, 30, 34, 37 to 39 and 42; Task 10 stores the bytes sent.

### Decided as recommended, for Task 2 (the spec)

The owner accepted D3, D5, D8, D12, D15, D16 and D25 as recommended on 2026-12-22 ([record](https://github.com/syllik/deep-dark-factory/issues/191#issuecomment-7958884696)); the texts below stay as they were shown, except for the notes on D4, and Task 2 writes them into the spec.

**D3. May a real provider key leave the daemon for the length of a run?** The agent must call its AI provider but must not see the real key. So a sidecar holds the key and passes requests on. "Key" here also means a subscription token (D4).
Options: (a) one sidecar per run; (b) one shared proxy for all runs; (c) the daemon itself is the proxy.
**Recommendation:** (a), together with a second barrier: firewall rules that keep the sidecar away from your host and local network.
**What remains with (a):** the sidecar reads input from possibly hostile code while holding one key. Requests to the provider can contain project data. The provider can also fetch web addresses itself when a request asks for it; the sidecar blocks that, but the block is tied to the provider's current request format.
**If wrong:** with (b), one bug exposes all keys. With (c), agents get a path to the program that holds everything, and runs stop when it restarts.
**Second line of defence:** in the provider's console, switch off web search, web fetch, images and PDFs by address, and the MCP connector (calls from the provider to other servers) for the account DDF uses. All four are on by default. Only you can do that. For the subscription login no account switch for these four is known **(unverified, Task 1)**.
**Blocks:** Tasks 2 and 17b.

**D5. May M3 projects download packages (npm, PyPI and so on)?** #120 asks for download-only access in M3.
Options: (a) no: DDF refuses such a project until M5, when a download-only filter exists; (b) build the filter in M3; (c) allow access without a filter.
**Recommendation:** (a). The M3 test project needs no downloads.
**If wrong:** with (a), DDF cannot work on most real projects before M5, and #120 stays partly open. (b) adds at least one task and more code to the program that holds the key. (c) lets an agent upload your code to a public registry.
**Blocks:** Tasks 2 and 9.

**D8. How often is the full isolation test run?** The spec asks for all tests before every start. Some of them deliberately exhaust memory and processes.
Options: (a) all tests before every start; (b) a quick check of the real container every time, and the full set when the daemon starts, after any change of the container system, and at least every 24 hours.
**Recommendation:** (b).
**If wrong:** with (b), a limit that silently stopped working could go unnoticed for up to a day. With (a), each start is slower, and a small host is stressed all the time.
**Blocks:** Tasks 2, 20 and 22.

**D12. Projects that bring their own container image.** Building one runs project code outside the normal isolation.
Options: (a) M3 refuses them and uses DDF's own image; (b) support building in M3; (c) you prepare images by hand and DDF uses them.
**Recommendation:** (a), with a design before M5.
**If wrong:** with (a), DDF cannot work on its own code in M3, because its image has no Go. (b) adds a new way out of the isolation.
**Blocks:** Tasks 2 and 9.

**D15. Accept the list of things that leave M3?** To M5: automatic sizing for small hosts, a shutdown mode that waits for running agents, and deletion of old logs. To M4: CI log text for the agent. Details: [point 4](#4-what-moves-out-of-m3). Six other items have their own decision: package downloads (D5), a second provider format (D4), project images (D12), a virtual machine per run (D6, decided), the colima profile (D14, decided), ARM (D1, decided).
Options: (a) accept; (b) name what must stay.
**Recommendation:** (a). None is needed for the M3 goal.
**If wrong:** each item you keep adds work to a plan that already has no spare time in it.
**Blocks:** Task 2.

**D16. Which new code always gets the deep security review?** Proposed: `internal/core/{brief,agentcell,credential,isolation,runlog}/**`, `internal/adapters/{secrets,lock}/**`, `internal/daemon/{guard,adopt}.go`, `cmd/ddf-egress/**`, `images/**`.
Options: (a) add these paths to the fixed list; (b) decide per task.
**Recommendation:** (a). This code holds keys, builds the wall, or decides which result is applied.
**If wrong:** (a) costs more and slower reviews. With (b), one wrong judgement lets such a change through with a lighter review.
**Blocks:** Task 2.

**D25. What happens to running agents when DDF pauses?** DDF pauses for five reasons: you asked, a login failed, a merged change broke the build, the container system failed, or the isolation was tampered with.
Options: (a) on tampering, stop the agents at once and drop their results; on every other reason let them finish, but publish nothing until the pause ends; (b) stop all agents on every pause; (c) let them finish and publish.
**Recommendation:** (a).
**If wrong:** (b) throws away up to three hours of paid work on each pause. (c) could publish work made on a host that is no longer safe. With (a), agents keep costing money for a while after you press pause.
**Blocks:** Tasks 2 and 30.

### Open, can wait

**D24. May the session edit the CI file once?** `.github/workflows/ci.yml` is owner-only. The edit adds two jobs: container tests and a check for concurrency errors.
Options: (a) you allow this exact file in chat; (b) you make the edit yourself.
**Recommendation:** (a), and make the container job required when M3 ends.
**If wrong:** if it comes late, the isolation code is reviewed without any real test run.
**Blocks:** Task 36 (W6).

**D19. Do attempts that fail only because the provider is busy count toward a task's limit of 20 runs?** Today every attempt counts.
Options: (a) yes; (b) no, with a separate limit.
**Recommendation:** (b), with this limit: 20 such attempts per task, with waits that grow from 1 to 30 minutes, or until the time the provider names. That is about 8 hours of outage; then DDF asks you.
**If wrong:** with (a), a provider outage can use up a task's whole budget. With (b), a limit that is too high delays the question to you, and one that is too low asks you during a normal outage. The number is easy to change later.
**Blocks:** Task 26 (W5).

**D21. What if DDF cannot clean up after a run?** The spec says report it; #33 says pause DDF.
Options: (a) report only; (b) pause at the first failure; (c) retry every minute and pause after three failures, until a check shows nothing is left.
**Recommendation:** (c).
**If wrong:** with (a), leftovers fill the disk or keep a key in memory. With (b), one slow cleanup stops the factory. With (c), a leftover can live a few minutes longer.
**Blocks:** Task 31 (W12).

## What the owner must provide, and when

| When | What |
|---|---|
| Before W1 | `linux-amd64` and `linux-small` created with the network rule of [Global Constraints](#global-constraints): no route to the server's own services or your private network beyond what administration needs; root access inside both VMs, or your help there, for Task 1 Steps 3 and 6. Send the question about the subscription login (D4) to Anthropic as early as possible; no wave waits for the answer |
| Before W2 | nothing: no decision is missing any more |
| Before W5 | D19 |
| Before W6 | D24: authorization for `.github/workflows/ci.yml` |
| W9 | approval of the container files (18) |
| Before W11 | root access inside the test VMs, or your help there, to place the firewall rules (20); nothing on the server |
| Before W12 | D21 |
| Before the first run with a real model: the rehearsal or, without one, W17 | the audit of the whole code base (#258); P0 and P1 are fixed before the run |
| Rehearsal (after 33) and W17 | one API key on a dedicated account with a spend limit, placed by you in the `secrets` directory (0600) of the test VM; web search, web fetch, images and PDFs by URL, and the MCP connector switched off for that account's organization; a private `routing.yaml`; a budget cap; a go-ahead for each live run |
| Only after the written answer, before Task 1 Step 11 and Task 39 Run 4 | under the answer condition of "Subscription login (D4)" in [Global Constraints](#global-constraints): a dedicated account with a subscription; its token placed by you in the `secrets` directory (0600) of the test VM; pay-as-you-go after the limit off; use of data for training off; a go-ahead for each run. Revoke the token afterwards |
| W16 | both environments available |
| After the exit run, and after a rehearsal if the runs are far apart | revoke the test API key; it is then deleted from the VM |
| W18 | the milestone audit |
| Before a project with private code is connected, not in M3 | the conditions of [security-model.md](../operator/security-model.md#before-a-private-project), among them an own provider account with a spending limit and its rules on retention and training use |

## Risks

1. **`isolated` networks may behave differently on rootless Linux (`linux-amd64`, `linux-small`).** Documented, not tested by us.
2. **Tasks 28a to 29b are the riskiest part.** They change how every run starts and ends. Mitigation: four small PRs, the existing e2e suite, and one test per case of the finish rule.
3. **The daemon lane is as long as the plan.** Every delay in it moves the exit.
4. **The request filter follows the provider's API.** A new server-side feature inside an allowed field would pass; a CLI update with a new field is refused until the list is extended. Mitigation: allowlist, exact pins, Task 37 on every version change, and the account switches as second line. With a subscription login there may be no account switch as second line.
5. **Data can always go to the provider inside an ordinary prompt.** It lands in the dedicated account only, because the sidecar replaces the credential. The send limit bounds the amount per run and does not stop a small leak (#286).
6. **The second line on Linux needs rules on the host's network** (in M3 the network of the VM, `linux-amd64` or `linux-small`), which the daemon may not be allowed to place. Then the owner installs them and the daemon only reads them; if it cannot read them, the risk goes back to the owner (branches).
7. **Getting content into volumes may need a running helper**, which adds a trusted container to each cell.
8. **Sidecar memory on a 1-2 GB host is unknown** until Task 1 measures it on `linux-small`, and the filter must hold a whole request body.
9. **Re-adoption can apply a patch to the wrong base** without the stored base, and it doubles the recovery states to test.
10. **Undocumented CLI switches** (`--setting-sources ''`, two opencode variables). An update can weaken isolation silently. Mitigation: exact pins, the init check, Task 37.
11. **Prompt injection stays possible.** The real controls are read-only tools, no real key in the container, restricted egress, the Publisher and the gate.
12. **Encoded secrets pass exact-value redaction.** The per-run token limits the damage.
13. **Raw transcripts lie unredacted in the runtime's log files** until the cell is destroyed, also while a result waits for a pause to end.
14. **`DOCKER-USER` disappears with Docker's nftables backend**; a silent miss would remove the second line.
15. **A slow local gate blocks the engine** up to its timeout.
16. **The test VMs are not the production host.** M3 evidence comes from VMs; a real small always-on host is tested first in M5, and ARM is not tested until it is added later.
17. **Requeue is a way around a stop.** A wrong rule in Task 42 could repeat a forge write or pass over a hard stop. Mitigation: it never touches `hit_stop`, open questions or limits, the merge gate judges again, and Task 42 runs the crash matrix of Task 43 against it.
18. **Closed (#226): a lost answer of a merge.** The call returns an error although the merge was applied. The intent now stays pending, the next tick reads the merge from the forge and stores its SHA, and the revert scan sees it.
19. **The account of a subscription login may be suspended for this use.** Mitigation: the answer condition, a dedicated account, the API key as default.
20. **A subscription limit stops every entry of the login, for up to days**, and a hostile run can use the limit up before its deadline. Mitigation: cooling per login, an API key entry in another row if the operator lists one, the deadline.

## Not settled

1. **Every Task 1 row of [Branches](#branches-what-changes-the-plan).** The largest one: whether both CLIs work by base URL alone. The small sidecar and the request filter depend on it.
2. **Who places the Linux firewall rules**, the daemon or the owner, and whether the daemon can read them. It depends on rootful or rootless; both cases have a branch.
3. **Registry filter.** Two designs were considered, TLS termination and per-ecosystem mirrors. The plan names TLS termination for later, on schema evidence; no package client was tested.
4. **Sizes.** Tasks 3, 7, 17b, 30 and 42 may each need a second PR. For 3, 7, 30 and 42 that adds a wave. Task 17b now more likely needs two PRs: first the server and both header modes, then the body filter. This adds no wave if the second part takes W9 and Task 15 moves to W10, 19 to W11, 20 to W12 and 25 to W13; it uses the one free place of the plan. Tasks 1, 24 and 26 grow but stay one PR each.
5. **One store per project, or one store for all** (audit F7), for M5. Recommended default: one store per project, checked at start. The other way is a forge and repository filter on every store-wide read.
6. **The place of Tasks 3 and 4** ([point 4](#4-what-moves-out-of-m3)). D2 holds until the owner changes it.
7. **The step error limit during a forge outage.** With `forge-github` an outage hits every task. The case of two or more tasks is bounded by the global record of Task 29a. A single task during an outage stays open: it is flagged after 5 failed steps. The typed outcomes of a forge write exist now (#226); the owner settles this in M4.
8. **How the owner calls requeue.** `ddfd requeue` needs a stopped daemon. Recommended until M4: keep it; `ddf answer` then replaces it.
9. **The answer from Anthropic** about the subscription login (D4).
10. **Whether Anthropic's server accepts the replaced token.** Task 1 Step 11 shows it, after the answer.
11. **Whether the provider changes what a subscription pays for** in unattended runs.

## Not checked

- Nothing has been run yet in either environment: no container, CLI or model. Re-read here in vendor docs: gateway setup, proxy variables and network requirements of Claude Code; isolated networks, bridge defaults, `docker cp` and `json-file` of Docker; the provider's web search, web fetch, server tools, MCP connector and URL images, with their account switches.
- Not re-checked: rootless limits, nftables behaviour, `moby` and `goproxy` versions, opencode source claims, npm release dates.
- Whether other providers have comparable server-side tools (relevant for a second provider format).
- Nothing about a real subscription login was run.
