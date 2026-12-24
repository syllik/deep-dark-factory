# Deep Dark Factory V1 — design

Status: **approved by the owner 2026-11-03** (revision 2 after an independent deep review).
Supersedes as the V1 architecture: `ARCHITECTURE.md` "Open decisions", `docs/controller-v0-decision.md`, research Issue #1, Issue #8 and draft PR #9.
Inputs: Issue #12 (decision to consolidate, carried-over requirements, agent identity requirements), the maintainer-approved autonomous-flow design of a private pilot project (2026-10-28), `syllik/codex-local-runner-archive` `docs/DDF-LESSONS.md`, an audit of the existing agent workflow repositories (2026-11-03).

## 1. Goal and scope

DDF is a self-hosted factory that takes a software task and drives it, without a human in the loop, from intake to a merge into the project's **integration branch** (dev/staging). It works with any Git repository: through a forge adapter (GitHub first) or with a plain Git remote and no forge at all.

V1 is done when one operator runs DDF on one host and two pilot projects (DDF itself and one private product) merge real tasks autonomously into their integration branches (acceptance in §14.1).

**In scope (V1):**
- intake from free-form requests and from existing tasks;
- planning, implementation, independent review, bounded correction, merge into the integration branch;
- per-project policy (autonomy, risk, paths, hard stops) with operator opt-in;
- per-operator routing of roles to agent CLIs and models;
- GitHub adapter with three GitHub Apps; local Git adapter;
- Telegram and CLI as the operator channel;
- documentation that any LLM orchestrator session can follow, with or without the daemon.

**Out of scope (V1):** promotion to production and deploys; dashboards and GitHub Projects sync; pinned status issue (V1.1); webhooks; multi-host workers; GitLab/Gitea/Forgejo adapters; Codex CLI adapter; an Auditor role; free-form tasks via Telegram.

## 2. Maintainer decisions (2026-11-03)

| # | Decision |
|---|---|
| D1 | V1 autonomous merge into the integration branch only for DDF itself and one private pilot product. Every other project starts at `propose` (human merge). |
| D2 | V1 reference deployment: a Linux host with the control plane (`ddfd`) in a container ("Linux container profile"); macOS + colima under a separate non-admin user is the second runtime profile ("macOS colima profile"). The core is host-independent (amended 2026-11-10, #45). |
| D3 | Agent adapters in V1: Claude Code CLI and opencode CLI. |
| D4 | Agent roles: Planner, Executor, Reviewer-correctness (R1), Reviewer-security (R2). Trusted non-AI roles: Publisher, Merge-gate. The daemon is the orchestrator. |
| D5 | Reviewer count is a policy outcome of the risk class (1 or 2), never a hard-coded constant. |
| D6 | Three GitHub Apps: `worker`, `review-correctness`, `review-security`. Fallback if GitHub does not count App approvals: machine users (subject to GitHub terms, §16). |
| D7 | Two intake modes: free-form request (Planner creates the tasks) and an existing task marked for DDF. |
| D8 | No GitHub Projects board in the core. DDF must work on a plain Git remote. |
| D9 | Operator channel: CLI; Telegram deferred to V1.1. The Notify port and the CLI stay (amended 2026-11-10, #45). |
| D10 | Isolation: one container per run, no forge credentials inside. Run-container isolation is a set of properties (§8.4) that every runtime profile provides and proves with one shared probe set (§14.1 probe 6) (amended 2026-11-10, #45). |
| D11 | Operator config lives in a private per-operator repository or folder; secrets never in Git. |
| D12 | The old personal workflow repository is archived after migration; DDF `docs/` becomes the single canon for autonomous and interactive (manual) orchestration. |
| D13 | Local workspace cleanup is a separate track before the pilot. |
| D14 | Build approach: new core generalized from the 2026-10-28 autonomous-flow design; harvest selected ideas from PR #9; close PR #9 as superseded. |
| D15 | Model tiers: `frontier` (never selected automatically), `deep`, `standard`, `routine`, `fast`. Subagents per run: at most 3 by default (advisory, §7.3). |

## 3. Configuration layers

| Layer | Location | Owner | Contents |
|---|---|---|---|
| Product | this repository | DDF maintainers | defaults, role prompts, schemas, templates |
| Operator | a private repo or folder chosen by the operator (`ddf setup` scaffolds it) | the person running DDF | `routing.yaml`, `projects.yaml` (connected projects, forge, **maximum autonomy**, allow-listed humans), limits, notification settings, App IDs |
| Project | `.ddf/project.yaml` in the target repository, always read from the integration branch | the project | branches, verify commands, required checks, risk rules, sensitive/forbidden paths, hard stops, zones, requested autonomy |
| Secrets | the read-only `secrets` mount of the control-plane container (§8.1); on the non-container macOS profile `~ddf/.config/ddf/secrets/` on the host (directory 0700, files 0600, §8.1) | the operator | App private keys, review-signing key, Telegram token, agent CLI tokens and provider keys |

Rules:
- Policy only tightens across layers. A project can never loosen a product invariant; an operator can never loosen a project's policy.
- **Effective autonomy = min(operator maximum for that project, project request).** A repository cannot grant itself autonomy.
- Model names appear only in the operator layer.
- The operator config repository can never be connected as a DDF project.

## 4. Architecture

### 4.1 Core (no network, no forge, no provider)

| Module | Responsibility |
|---|---|
| `model` | Types and versioned schemas: Task, Run, Change, Review, Finding, Question, Decision. Schema IDs `ddf.<name>/v1`. |
| `store` | SQLite (embedded, through a cgo-free driver; §4.4) as the canonical state; append-only event journal; intents. |
| `lifecycle` | Pure transition functions for the task state machine (§5). |
| `scheduler` | Admits runs against the host capacity (CPU, memory, disk) reported by the Sandbox port, with an operator override (§7.2); per-run limits come from the sizing rule (Issue #34). Zones, dependencies, priority order, global pause (a set of reasons, §9). |
| `policy` | Risk classification, reviewer set, blocking rules, path policy, hard-stop detection, `evaluateMerge` (§6). Pure functions. |
| `workspace` | Daemon-owned clean clones, per-run copies handed to the Sandbox port as content (never as a host path), patch export/apply, patch-id. Never executes repository content on the host (§8.3). |
| `context` | Builds bounded per-role briefs from the task spec, the project profile, `AGENTS.md` and referenced files, all read from the integration branch. |

### 4.2 Ports and V1 adapters

| Port | V1 adapters | Contract (operations) |
|---|---|---|
| Forge | `forge-local`, `forge-github` | list candidate tasks (title and body stay byte for byte the same between edits); read the intake actor for a given title and body (refused when no intake mark covers exactly this text, §5.1); read a task's state (`open`, `closed`, or `missing` only when the forge positively says that the task does not exist; any unclear answer is an error); create task (with task-key marker); find a task DDF created by its task-key marker (not found only after a complete read); find change by task key (with its head, open, draft and merged state; merged means that the forge itself reports the merge, and comes with the full merge SHA on the base branch); publish change; update change body; update branch from base; read checks for a head (only the latest run of each check, with its run number; a later run of a check has a greater number); rerun checks; post review; read answers and their authors (never an intake mark); merge pinned to a head SHA; revert; close/reopen task; set projection labels. Every write supports **dry-run** (logged, not performed). The port takes one or more reviewer identities; the core does not fix their number (the GitHub three-App set, §8.2, is unchanged). |
| Agent | `agent-claude-code`, `agent-opencode` | `run(role, entry, brief, workspace, limits, credentialSource) → (result, patch, usage)` or exactly one failure class: `credential`, `rate-limited` (with a reset time), `retryable` or `fatal`; the result is validated against the role schema (§7.3) |
| Sandbox | `sandbox-docker` (container runtime per runtime profile, §8.1), `sandbox-fake` | create a run cell (container plus any volume or network it needs) labelled with task key and run ID, with limits and network rules; put content in (brief, role bundle, workspace copy); run; get files out (`result.json`, `change.patch`); kill; list resources by label (task key, run ID); destroy by task key, then verify by listing that nothing with that key remains; report host capacity (CPU, memory, disk). No operation takes a host path; how content moves is the adapter's matter (§8.3). An unverifiable teardown is a reported failure (journal + notification), never silent. |
| Notify | `notify-cli`; `notify-telegram` deferred to V1.1 | send event; receive owner answers and commands with sender identity |
| Secrets | `secrets-file` | read a named secret; check the file of a named secret and give its path to a host program that reads secrets only from files |

### 4.3 Entry points

- `ddfd`: the daemon. Single instance per host (exclusive file lock). One tick per minute: poll forges, advance tasks, start/stop runs. `--dry-run` routes every forge write through dry-run.
- `ddf`: CLI. `setup`, `init <repo>`, `ask <project> "<text>"`, `status`, `show <task>`, `answer <task> "<text>"`, `pause`, `resume`, `apps create`.

### 4.4 Boundaries

- Core never imports adapters; adapters never import each other; the daemon wires them, and inside `internal/daemon` only `wire.go` imports adapters (test files excepted). A CI test (`test/boundaries/`, standard library only) fails on a forbidden import.
- Trusted code = daemon + adapters on the host. Agents run only inside containers, receive a brief and a workspace copy, and return files in `/out`. They never hold forge credentials or the review-signing key.
- **The daemon runs only from a maintainer-promoted ref** of this repository: a release tag (a maintainer-made tag on a `master` commit that passed CI), never the moving tip of the integration branch. Autonomous merges into DDF's integration branch therefore take effect only after a human tags a release.
- V1 ships as one Go module (`internal/core`, `internal/adapters`, `internal/daemon`, `cmd/ddfd`, `cmd/ddf`; layout per the M2 plan) built into static binaries (`ddfd`, `ddf`) for linux and darwin on arm64 and amd64. Split only when a second consumer exists.
- Stack: Go, toolchain pinned in `go.mod`, `CGO_ENABLED=0`; standard library first; an exhaustiveness analyzer for enum-like types runs as a required CI step; every dependency needs a recorded reason. Rationale and measurements: `docs/research/2026-11-runtime-and-language.md`; decision: `.ai/decisions.md` ADR 2 (2026-11-06). `internal/core/workspace` runs the `git` binary, so the control-plane image carries `git` and, for `ssh://` remotes, the OpenSSH client (ADR 2 amendment, 2026-11-10).
- Runtime model: hybrid. One long-lived control plane per host (`ddfd`, the store, the secrets) and a disposable per-task execution side (run containers, workspace copies) that is torn down when the task leaves the conveyor. Decision: `.ai/decisions.md` ADR 1 (2026-11-06); teardown record §4.5, recovery §9; full task-cell rules in Issue #33.

### 4.5 Store and intents

The store is SQLite (§4.4) with the normative schema below.

- Every **forge write** (create task, push, open/update change, post review, update branch, merge, revert, close/reopen task) writes an intent before the call and its outcome after.
- A live forge write or push has one of three outcomes: **applied** (no error); **not applied** (the adapter marks its error as proven: no part of the write reached the forge or the remote); **unknown** (every other error, a timeout, a cancelled call and an unclassified error included). An unknown outcome leaves the intent pending for reconciliation (§9); it never counts as not applied.
- Every forge object DDF creates carries a hidden task-key marker (`ddf:task-key=<key>`), so reconciliation finds it by key, not by branch name or title.
- **Model runs are not intents.** A run interrupted by a restart is discarded and retried within the task's run budget (§5.3).
- Task key: a digest of `{forge, repository, source kind, source id}`; every store row that belongs to a task and every review signature is scoped by it. Global rows, such as global events, pause reasons and cooling entries, have no task key.
- **Teardown record.** Column `tasks.teardown_at`, set only when the task's run cell was destroyed and the destroy verified (Sandbox port, §4.2). Recovery (§9) writes the same column.

#### Schema file and version

One schema file, `internal/core/store/schema.sql`, embedded with `embed`, plus a table `schema_version` holding one row with an integer version. On open:
- an empty database gets the schema and the version;
- an equal version opens;
- any other version refuses to open, with an error naming both versions, and the file is never changed.

Until the first real install the file is edited freely and the version bumped. Ordered migrations under `internal/core/store/migrations/` start in M5.

#### SQLite settings

- `journal_mode=WAL`, `synchronous=FULL`, `foreign_keys=ON`, `busy_timeout=5000` ms, set on every connection and read back after open; a mismatch fails the open.
- One writer: one database handle per process with at most one open connection; `ddfd`'s instance lock keeps one process per host.

#### SQL rules

- Values only as bound parameters, never string-built SQL; table and column names are constants.
- Each state change is one transaction (`BEGIN IMMEDIATE`) that also appends its event.
- An intent row is committed in its own transaction before the forge call, and its outcome in a later one.
- `events` has no UPDATE or DELETE path: triggers abort both.
- Every enum column is read as text and decoded through the model `Parse` function of its type; an unknown value is an error, never a default (#73).
- Times are INTEGER Unix milliseconds UTC from the clock port.
- A value that the store filters, orders, joins or constrains on is a column. Everything else lives in a JSON payload column whose object carries its schema ID `ddf.<name>/v1` (OD-8); an unknown schema ID fails the read.

#### Tables

Table (key): columns; payload.
- `tasks` (`task_key`): `forge`, `repository`, `source_kind`, `source_id` (unique together); `kind` `task|request|followup`; `parent_key` (request→child, parent→follow-up; nullable, references `tasks`); `state`; `flag_needs_owner`, `flag_hold`, `flag_failed`; `risk` (nullable); `priority` `high|normal|low`, default `normal`; `hit_stop` (0/1, sticky: set when the task hit a hard stop or path policy, never cleared; a trigger aborts clearing); `created_at`, `updated_at`, `teardown_at` (nullable). Payload `ddf.task/v1`: title and body (the accepted text, stored with the intake event and never replaced, §5.1), spec, acceptance, zones, dependsOn, agent defaults, planner risk proposal, children plan (title, spec and, once created, the child's key per child of a DECOMPOSE).
- `runs` (`run_id`): `task_key`; `role`; `purpose` `planning|initial|correction|sync|ci-fix|review`; `revision` (nullable); `attempt` (1 or 2, the invalid-result retry); `head_sha` (nullable); `status`; `provider` (from the routing entry; read by `r2DifferentProvider`); `failure_class` `credential|rate-limited|retryable|fatal` (nullable); `started_at`, `finished_at`. Payload `ddf.run/v1`: full routing entry, change number (`changeNumber`: which change of the task the run works for, set at start and immutable; absent or 0 means 1), usage, result and patch digests, redacted error.
- `changes` (`task_key`, `change_id`): `kind` `change|revert`; `branch`; `base_branch`; `head_sha`; `revision`; `open`; `draft`; `patch_id`; `merge_sha`, `merged_at` (nullable; the revert window); `ci_since` (CI wait start for the current head); `created_at`, `updated_at`. Payload `ddf.change/v1`.
- `base_merges` (`task_key`, `change_id`, `merge_sha`): `base_sha`, `parent_head_sha`, `intent_id`, `created_at`. These are the daemon-created base merges of §6.6 rule 4.
- `reviews` (`review_id`): `task_key`; `change_id`; `role`; `head_sha`; `round`; `verdict`; `blocking_count`; `findings_digest`; `raise_risk` (nullable); `sig_version`; `key_id`; `signature`; `run_id`; `created_at`. Payload `ddf.review/v1`: hard-stop checklist, summary, `deep` (the review was a run at `deep`; absent means not deep or not known).
- `findings` (`review_id`, `finding_id`): `task_key`; `role`; `head_sha`; `severity`; `category`; `security_level` (nullable); `blocking`; `prior_id` (nullable; the finding's `priorId`, §5.2 Fixing); `routed` `fixing|followup|minors` (nullable). Payload: evidence, location, fixHint, wontFix reason.
- `questions` (`question_id`): `task_key`; `category`; `head_sha` (nullable; the head a merge-refusal question was asked for, so the row asks once per head); `asked_at`; `answered_at`; `answer_actor`. Payload: question text, paths with their hard-stop entries (blob ID and mode, or deleted; the answer approves these, §6.4), text digest (only a `task-text` question: the digest of the new title and body, §5.1), answer text.
- `intents` (`intent_id`): `task_key`; `operation` `create-task|push|open-change|update-change|post-review|update-branch|rerun-checks|merge|revert|close-task|reopen-task`; `status`; `dry_run`; `created_at`; `resolved_at`. Payload `ddf.intent/v1`: the call's arguments and the evidence reconciliation needs (task-key marker, target ref, expected old SHA, head SHA), then the outcome (forge object ID, new SHA, error class). Never a token, a key or a URL that holds a credential: agent and human text in the arguments is redacted before the intent is written (§8.4), and the outcome holds the error class, never the error text. Index on pending.
- `events` (`seq`, autoincrement): `task_key` (null only for global events); `type`; `at`. Payload `ddf.event/v1` with the §8.6 audit fields: role, identity and permission set, token expiry (never the token), commits, the check runs a merge-commit rerun replaced (check name and run number), model, usage.
- `pause_reasons` (`reason`): `set_at`; payload detail.
- `cooling` (`entry_id`, a digest of the routing entry): `until`; `notified_at`.
- `flakes` (`test_id`, `task_key`, `change_id`): `head_sha`; `seen_at`.

Derived, not stored:
- the §5.3 counters (runs per task; correction and sync batches per change; CI-fix attempts per revision; invalid-result retries), counted from `runs`, the per-change and per-revision ones only from the runs of that change number;
- held zones, from `tasks.state`;
- revert-red attribution, from `changes` of kind `revert` by `created_at`.

#### Leases

V1 has no run leases (dropped 2026-11-14). The instance lock plus recovery by label (§9) cover what a lease would protect; the M3 re-adoption work decides whether a lease returns.

#### Model types

Task 3 of the M2 plan (`docs/plans/2026-11-05-m2-offline-core.md`) adds the fields above to the model record types.

## 5. Task lifecycle

Rules of this section, §6.7 and §9 that no code implements yet are listed with their milestone in [§14.2](#142-documented-behaviour-without-code), except behaviour that a task of the M3 plan or the M4 row of [§14](#14-milestones) already names.

```text
inbox → planning → ready → running → publishing → ci → review → merge → done
                     ↑                              ↑            │
                  waiting                           └─ fixing ←──┘
flags (off the conveyor): needs-owner, hold, failed; global: paused (reasons: owner, credential, revert-red, runtime, security; §9)
```

### 5.1 Intake

- **Request:** `ddf ask`, or a forge task created from the "DDF request" form. The Planner decomposes it into child tasks. More children than `planning.maxAutoChildren` (default 3) → `needs-owner` with the plan; otherwise children go to `ready`. Children form a chain: each one depends on the one before it in the plan, so steps that build on each other run in order. The request closes when all children close.
- **Existing task:** marked for DDF (GitHub: label `ddf` or comment `/ddf`) → `planning`.
- **Intake is accepted only from allow-listed actors.** The daemon reads who applied the label or wrote the command (GitHub: timeline events) and accepts it only if that login is in the operator allow-list, or is the `worker` App creating a child or follow-up task. Issue forms never auto-apply `ddf`; the "DDF request" form applies `ddf:request`, which is inert until an allow-listed actor adds `ddf`.
- **A mark covers one text.** An intake mark (the label or the command) covers a title and body when the task still has that text and every edit after the mark was made by the actor who set the mark. An edit whose order to the mark is not known counts as later, and an edit history that cannot be read is an error. For a task DDF created, the creation is the mark. A candidate whose text no mark covers is not taken: nothing is stored, one line without its text is logged, and a new mark by an allow-listed human makes it acceptable.
- **The accepted text.** The title and body read at intake are stored in the same transaction as the intake event and are never replaced. Every brief takes them from the store, never from the forge. For a child of a DECOMPOSE they are exactly the text DDF sent to the forge. An empty body is valid.
- **A changed text asks the owner.** Before each step of a task without flags and without a pending intent the daemon compares the text on the forge with the accepted one. Any other byte in title or body counts, whoever edited it; labels, comments and the state do not. The task then keeps its state and `hit_stop`, gets `needs-owner` and one question of category `task-text` per new text; no agent runs and nothing is written to the forge. The question names the changed parts and the digest of the new text and shows no part of any text. A run in flight ends normally, because it works from the accepted text. In `merge` a merge that already landed is recorded first, so that its commit stays watched (§5.2). `done` is not checked.
- Tasks with `deferred*`, `needs-owner`, `hold` are never picked.

### 5.2 States and transitions

**Planner** verdicts: `READY` (spec, acceptance criteria, risk class proposal, zones, dependencies), `DECOMPOSE`, `ASK` (→ `needs-owner`), `REJECT` (→ `needs-owner` with reason). If the spec is ambiguous but product intent is clear, the Planner proposes an `AGENT-DEFAULT` decision; the Executor writes it into the project's decision log as part of the change, so it is reviewed. Owner-written tasks may be in any language; the Planner writes the spec in English.

**waiting:** a `ready` task whose dependencies are open, or whose zones are held, waits. A zone is held from `running` until the holding task is merged or leaves the conveyor. Two tasks overlapping in files outside any declared zone: the second is synced with the base (§5.2 Sync) after the first merges.

**Priority order** when capacity frees: tasks already in `fixing` or `merge`, then `ci`/`review` work, then `ready` tasks by priority (forge label `priority:high|normal|low`, default normal), then by satisfied dependencies, then oldest first; follow-ups last.

**Executor** runs in a container on a workspace copy, may use subagents, runs the profile's verify inside the container, and exports a patch (§8.3). Verdicts: `COMPLETE` → `publishing`; `BLOCKED` → `needs-owner`.

**Publisher (trusted code)** applies the patch to a clean clone (§8.3), checks path policy and risk class on the revision's changed paths (§6.2), runs the local gate in a fresh container, makes one commit and one push per revision (no force-push, rebase or amend), and opens or updates the change. It writes the change body and the squash message itself from a template: agent text is included only in a sanitized section (closing keywords, `[skip ci]`-style directives and mentions stripped), and `Closes <task>` is added by DDF only for the task itself. Local gate failure → back to the Executor as a correction batch. A revision whose changed paths hold an unapproved hard-stop entry, a forbidden path (a `.opencode/`, `.claude/`, `.codex/` or `.cursor/` path at any depth included, §8.3) or an added or changed symlink is not published: the task goes to `needs-owner` and `hit_stop` is set (§6.4, §6.5).

**CI** (§6.6 required checks) on the current head. For `forge-local` the daemon runs verify in a fresh container as CI. Every check of a required name must pass: a failed one next to a passed one is red, one that has not completed next to a passed one is pending. The same rule judges a revert change, a DDF merge commit and the merge gate. A forge adapter reports only the latest attempt of each check, so two checks of one name are two different checks. One automatic rerun per head. The number of the run that was rerun is stored, and a failed result counts as the result of the rerun only when it comes from a newer run; an older one means wait within the existing limits (the CI wait of a head, the 24 h window of a merge commit), never a CI fix, a revert or a pause. A pass from a newer run is recorded as a flake; a test flaking in two changes produces a `needs-owner` quarantine proposal (never an auto-executed task). CI failure → Executor CI-fix attempt.

**Review.** The reviewer set comes from policy (§6.2). Reviewers run in parallel on the same head, each in a fresh container, read-only, with no repository-controlled agent configuration (§8.4) and no executor transcript. A `raiseRisk` above the current class, by any reviewer, is stored at once with whatever outcome the review has. The set of the raised class then reviews the head again (after a blocking finding, the next head); an earlier result of R2 below `deep` stays as history and no longer counts. When the review step stops before it has routed the results (a reviewer run that ends in `needs-owner` or an error, or invalid results), the class rises only at the start of the next review step, from the stored reviews. Blocking findings → `fixing`. P2 → one follow-up task per change (`ddf:followup`, auto-picked at lowest priority, risk class at least the parent's). P3 → appended to the project's standing minors task, never executed. Findings on a follow-up task are never turned into further follow-ups: they go to minors.

**Fixing.** One correction batch = one Executor run addressing all blocking findings, then CI, then a full re-review of the new head with prior findings. The Executor may answer a finding "won't fix + reason". A reviewer's *prior review* is the latest valid review of its role on an earlier head of the same change; the re-reviewer receives that review's findings, ids included, and the Executor's `wontFix` list as untrusted data, and a reviewer with no prior review of its role (a first review, or R2 added later) receives none. A finding that still holds carries `priorId`, the prior finding's `id` copied exactly, with severity, category and location judged anew; a fixed prior finding is not reported; a new finding has no `priorId`. The core compares IDs only and never infers identity from content. Within one reviewer result, finding ids are unique and no two findings carry the same `priorId`; a `priorId` that names no finding of the prior review (on a reviewer with no prior review, or naming another role's finding or an older review's) makes the result invalid (one retry, then `needs-owner`, §5.3). A blocking finding whose `priorId` names a finding that was blocking in the prior review → `needs-owner`; only the prior review is compared, never a transitive chain.

**Sync with base.** Behind and clean → the daemon merges the base into the branch (a daemon-authored merge commit). Conflict → an Executor sync batch, then full re-review. **Workflow files in the base:** before any sync or publish that brings base changes into the branch (the daemon's clean merge, or the push of an Executor sync batch in the conflict case), the daemon checks deterministically whether the base changed CI configuration since the merge base (GitHub: `git diff --name-only <merge-base> <base> -- .github/workflows`; other forges: their CI config paths). If it did, the `worker` App may not write them (GitHub: no `workflows` permission, §8.2), so no forge call is made: → `needs-owner` with the reason "base changed workflow files; update the branch manually", and the sync batch is not consumed. A forge refusal of the same kind (GitHub: 403 "… without `workflows` permission") is only a fallback signal and maps to the same outcome. A branch update made by a human is not a daemon-created base merge, so the new head goes through full re-review (§6.6 rule 4).

**Merge.** `evaluateMerge` passes → squash merge pinned to the reviewed head SHA → DDF closes the task. Gate refusals map to transitions:

| Refusal | Next |
|---|---|
| behind base | sync |
| checks missing/pending/red | `ci` |
| review missing/stale/not approved, or R2 below `deep` where the class of the head asks for it | `review`, with the class of the head stored in the same write |
| hard stop or path policy on the current head (§6.6 condition 6, for example a commit DDF did not publish) | `needs-owner` once per head (a head already asked about takes the `hit_stop` row), `hit_stop` set; the change stays at `propose` (§6.4) |
| `hit_stop` set (§6.6 condition 2) and no other row applies, including the owner-answered revision and a head already asked about | stay, no new `needs-owner`: the change waits at `propose` for a human to merge or close it (§6.4) |
| flag or global pause | stay |
| change converted to draft or closed by a human | `hold`, notify |
| task closed by a human (proven by reading the task's state, `closed` or `missing`, not by its absence from the candidate list) | leaves the conveyor; open change left for the human |
| mergeable state unknown, forge read error | stay, backoff; git out of memory on the change: `needs-owner` at once |
| change not found on the forge (an adapter answers this only after a complete read, otherwise with an error) | stay, then `needs-owner` once the CI wait of its head is over (§5.3); the same in `ci`, `review` and `fixing` |
| head moved during merge | `ci` for the new head |

**Revert.** If the integration branch's CI is red on the DDF merge commit itself (after one rerun), DDF opens a revert change of risk class `revert` (§6.2) and reopens the task. A second DDF-attributed red within 24 h, across the project → global pause (reason `revert-red`, lifted only by `ddf resume` or `/resume`) and Telegram alert. Red caused by a human merge is not attributed to DDF.

**Review and merge of the revert.** While the reverted task waits in `ready` with exactly the flag `needs-owner`, the daemon drives the open revert change in its tick: checks with one rerun per head, one R1 review with the hard-stop checklist, then the merge gate (§6.6) and the pinned merge. The task does not move, its flag stays, and the forge task stays open. Every step first checks that the change is an exact revert of the merge commit (its patch-id is that of the reverse diff). A clean base merge by the daemon is allowed, at most two per revert change; no Executor ever works on a revert. The step does not run in dry-run, during a global pause or while the task has a pending intent. A pause has no exception for a revert, `revert-red` included: a human merges the revert or resumes. With effective autonomy `propose` or `hit_stop` set, the merge waits for a human.

In every case of doubt DDF leaves the revert to the owner: it stores the event `revert-left-to-owner` with the revert head, asks no new question and never acts on that change again; a human merges or closes it. The cases: red after the rerun or no result within the CI wait; a change that the forge does not return once that wait is over; an R1 result other than a clean APPROVE (a blocking finding, a raised risk, a failed or lost run, a second `unassessed`; P2 and P3 do not block); not an exact revert; a draft, a moved head or a revert that already landed while the forge says open; git out of memory on the change or on a commit it is compared with; a base merge with a conflict, workflow files or a changed patch-id, or a third one; a merge or base merge that the forge refused (one with an unknown outcome is reconciled first, §9, and may be made again once it is proven not applied); a review the gate refuses; a hard stop or path policy, which also sets `hit_stop`. Owner approvals of hard-stop entries of the reverted task do not count for its revert.

R1 runs again for an `unassessed` item only when the review has at most one blocking finding and that one can be the input gap: category `correctness` or `acceptance`, no security level. Otherwise the revert is left to the owner at once, so a clear repeat never hides another blocking finding of a stored review. An invalid result is not stored: R1 runs again at once (§5.3), and the findings of that result are lost. A real finding reported as that single finding cannot be told from the gap; R1 then runs once more.

If CI is red on the merge commit of a revert that DDF itself merged, within 24 h of that merge and after one rerun, that is the second DDF-attributed red: global pause `revert-red` and alert, once per merge commit. DDF never reverts a revert, and it does not watch a revert merged by a human. A merge by DDF whose answer was lost is recorded from the forge's merged state (§9), and its CI is watched like that of any other. One limit: a human merge of the same head while DDF's merge intent is pending counts as DDF's own, for a normal change too, because it does not show who made it; the effect is at most one rerun and one revert change, which still needs R1 and the gate, or the `revert-red` pause; a revert is never reverted. Another limit: a task that is not in `done`, has `needs-owner` or has a pending intent is logged and skipped while its stored changes are inconsistent, so the merge of its revert is not watched until the rows are repaired.

**Re-run after a revert.** The reverted task waits in `ready` with `needs-owner`, and the daemon asks one owner question of category `reverted`. An answer is taken only once the revert change is merged; an earlier one is not lost, it is taken on the first tick that sees the merge. The task then runs again with its spec and acceptance, without a new Planner run, on a new change with its own branch: change 1 uses `ddf/task-<first 12 hex of the task key>`, change n >= 2 the same name with the suffix `-<n>`, where n is 1 plus the task's stored merged changes of kind `change`. The revert counts as merged when its stored change has a merge SHA, or when one of two proofs holds, whose commit is then stored as its merge SHA: the forge reports the change with the stored head as merged, with a merge SHA that is on the integration branch; or the forge no longer reports it open and a first-parent commit of the integration branch after the first parent of the stored revert head has the revert's patch-id. A revert closed without a merge, or one DDF could not open or record, starts no re-run: the task keeps `needs-owner`.

**Owner answers** are accepted only from allow-listed humans (forge comments) or the configured Telegram user ID. An answer resumes a task from `needs-owner` but never authorizes an autonomous merge of a hard-stop or path-policy change (§6.4). An answer to a `reverted` question clears `needs-owner` and the task stays in `ready`; it is not taken while the task has a pending intent; every later Executor brief carries it, and it approves no hard-stop entry and no path. An answer to a `task-text` question (§5.1) clears `needs-owner`, keeps the state and continues the task with the accepted text, whatever it says. It never takes the new text, goes into no brief and approves nothing; it is not taken while the task has a pending intent. It settles only the text whose digest the question holds: a further text is asked about before any step. To use a new text the owner closes the task and creates a new one.

### 5.3 Bounds

| Bound | Default |
|---|---|
| Planner run timeout / invalid result | 30 min / 1 retry, then `needs-owner` |
| Executor run timeout / invalid result | 3 h / 1 retry, then `needs-owner` |
| Reviewer run timeout / invalid result | 1 h / 1 retry, then `needs-owner` |
| CI wait for one head | 2 h, then `needs-owner` |
| CI-fix attempts per revision | 2 |
| Correction batches per change | 3 |
| Sync batches per change | 2 |
| Agent runs per task, all roles | 20 (`maxRunsPerTask`) |

A [revision](../concepts/lifecycle.md#revision) is the initial execution or one correction batch as published by the Publisher; CI-fix pushes made within it are counted inside it.

Exceeding any bound → `needs-owner`.

## 6. Policy

### 6.1 Autonomy levels

- `propose` (default): DDF drives the task to a ready change; a human merges.
- `merge-integration`: the merge-gate merges into the integration branch.

Effective level per §3. No level promotes to production.

### 6.2 Risk classes and reviewers

| Class | Condition (deterministic) | Reviewers |
|---|---|---|
| `docs` | only `risk.docs` paths; agent-instruction files are never `docs` | R1 |
| `low` | code, changed lines ≤ `risk.lowMaxLines` (default 200, counted as below), no `risk.sensitive` or hard-stop path | R1 |
| `standard` | other code | R1 + R2 |
| `sensitive` | any `risk.sensitive` path (money, keys, auth, data, migrations) or the default hard-stop globs (§6.4) | R1 + R2, R2 at `deep` |
| `revert` | an exact revert of one DDF merge commit, produced by DDF | R1 |

**Changed lines** (rationale and examples: [policy.md](../concepts/policy.md#changed-lines)):
1. The count comes from `git diff --numstat -M` between the merge base of the integration branch and the change head, and the head: the whole change, with daemon base merges excluded by the moved merge base.
2. Changed lines = added + deleted lines, summed over counted files.
3. Lockfiles (list below) are not counted.
4. A pure rename (similarity 100%) counts 0; a rename with edits counts only its added and deleted lines.
5. Any binary file added, changed or deleted makes the change exceed `risk.lowMaxLines`.
6. A mode-only change counts 0.
7. Every path rule (docs, sensitive, `ciEntrypoints`, hard-stop globs, forbidden, agent-instruction files) matches both the old and the new path of a rename.

**Changed paths**, the one set every path rule and path check matches (risk class, path policy, hard stops, the Publisher's refusals, the merge gate; examples: [policy.md](../concepts/policy.md#changed-paths)): every path that differs between the merge base of the integration branch and the change, and the tree checked, which is the revision's applied tree for the Publisher and the change head for the merge gate. That is every added, modified, deleted or type-changed path, a mode-only change included, and both the old and the new path of a rename (`git diff --raw -M --no-abbrev`, which also gives each path's mode and blob ID). Path rules never match the unchanged rest of the tree; a deletion matches like an addition. Why: matching the whole tree would flag any repository that merely contains a Dockerfile, and a deleted hard-stop or forbidden path leaves no trace in the tree that remains.

**Lockfiles**, a fixed product list, not a profile key in V1:
<!-- sync:lockfiles -->
- `**/package-lock.json`
- `**/npm-shrinkwrap.json`
- `**/yarn.lock`
- `**/pnpm-lock.yaml`
- `**/bun.lock`
- `**/bun.lockb`
- `**/go.sum`
- `**/Cargo.lock`
- `**/poetry.lock`
- `**/Pipfile.lock`
- `**/uv.lock`
- `**/Gemfile.lock`
- `**/composer.lock`
- `**/mix.lock`
- `**/pubspec.lock`
- `**/Package.resolved`
- `**/packages.lock.json`
- `**/gradle.lockfile`
- `**/flake.lock`
<!-- /sync:lockfiles -->

**Agent-instruction files** are never `docs`; they are classed by the code rows:
<!-- sync:agent-instruction-files -->
- `**/AGENTS.md`
- `**/CLAUDE.md`
- `**/GEMINI.md`
- `**/SKILL.md`
- `**/.cursorrules`
- `**/.windsurfrules`
- `**/.github/copilot-instructions.md`
- `**/.agents/**`
- `**/.claude/**`
- `**/.codex/**`
- `**/.cursor/**`
- `**/.opencode/**`
- `**/.mcp.json`
- `**/opencode.json`
<!-- /sync:agent-instruction-files -->

The class is computed from the diff and the profile. The Planner may raise it; R1 or R2 may raise it (adds R2, or runs R2 again at `deep`). Nothing lowers it. When R2 is not in the set, R1 also runs the hard-stop checklist.

### 6.3 Findings

`{id, priorId?, severity: P0..P3, category: correctness|acceptance|security|data|hard-stop|docs, securityLevel?, evidence, location?, fixHint?}`; `priorId` keeps a finding's identity across review rounds (§5.2 Fixing). Blocking: P0, P1, security High/Medium, category `hard-stop`.

### 6.4 Hard stops

Always `needs-owner`: secrets and credentials, deploy and infrastructure, real money, destructive data operations, forge or repository settings, other repositories, purchases.

Default hard-stop globs (deploy, infrastructure, container files, IaC):
<!-- sync:hard-stop-globs -->
- `Dockerfile*`
- `**/Dockerfile*`
- `docker-compose*.y*ml`
- `**/*.tf`
- `**/*.tfvars`
- `k8s/**`
- `helm/**`
- `deploy/**`
- `infra/**`
- `.terraform/**`
- `ansible/**`
<!-- /sync:hard-stop-globs -->

Flow. The **hard-stop entries** of a tree are its changed paths (§6.2) that match a default hard-stop glob, each with its state in that tree (blob ID and mode, or deleted):
- A revision with a hard-stop entry the owner has not approved is not published. The task goes to `needs-owner` (category and paths) before publishing, and `hit_stop` is set.
- The owner's answer approves exactly the entries the question listed (stored with the question, §4.5). The refused patch is never stored (#146), so the Executor reruns with the answer in its brief and the Publisher publishes the rerun revision (the owner-answered revision) when all its hard-stop entries are approved; any other entry is refused again with a new question. `hit_stop` stays, so the change continues at `propose` (human merge); an owner who does not want it closes the task. A later revision or head whose hard-stop entries are all approved asks nothing new; any other entry (a new path, other content or mode, a deletion) is a new hard stop.
- On a published head, an unapproved hard-stop entry, a forbidden path or an added or changed symlink in its changed paths fails §6.6 condition 6 and maps to the §5.2 Merge refusal row for a hard stop or path policy on the current head, which asks the owner at most once per head (the question records the head SHA, §4.5). A head already asked about maps to the `hit_stop` row (condition 2), which asks nothing new; the owner-answered revision does not fail condition 6, since its entries are approved. Why: the owner already answered for that exact content, so asking on every gate evaluation would loop, while approval keyed to content still catches any later change.
- Projects add hard-stop categories (`hardStops`), which the reviewers' hard-stop checklist covers. V1 has no project hard-stop glob key; a project uses `forbidden` or `risk.sensitive` for paths.

A change that hit a hard stop or path policy is never merged autonomously, even after an owner answer: it continues at `propose`.

### 6.5 Path policy

Forbidden by default (agents may not change them; owner-only):
<!-- sync:forbidden -->
- `.ddf/**`;
- forge and CI configuration: `.github/**`, `.gitlab-ci.yml`, equivalents;
- Git behaviour: `.gitmodules`, `.gitattributes`, `.gitignore` of the repository root;
- agent configuration and instructions: `AGENTS.md`, `CLAUDE.md`, `.claude/**`, `.mcp.json`, `opencode.json`, `.opencode/**`, `.codex/**`, `.cursor/**`;
- `CODEOWNERS`, `LICENSE`, `.env*`;
- symbolic links (any added or changed symlink is refused in V1).
<!-- /sync:forbidden -->

Agent configuration directories count at any depth: a changed path under `.opencode/`, `.claude/`, `.codex/` or `.cursor/` anywhere in the tree (`**/.opencode/**`, `**/.claude/**`, `**/.codex/**`, `**/.cursor/**`) is a forbidden path (§8.3).

The project's `ciEntrypoints` (scripts and manifests CI relies on, e.g. `package.json`, guard scripts) are not forbidden but force the `sensitive` class, so dependency changes stay possible while CI weakening gets R2 at `deep`.

Evaluated from the integration branch copy of the profile, never from the change itself. Projects add more.

A revision whose changed paths (§6.2) touch a forbidden path or hold an added or changed symlink is refused by the Publisher and never published automatically (probe 3). The task goes to `needs-owner` and `hit_stop` is set. After the owner's answer it returns to `running`, or to `fixing` when it already has a change that is not merged, with the answer in the Executor brief. The answer never authorizes the forbidden path: a revision that still touches one is refused again with a new question. Forbidden paths change only in a human-merged change.

### 6.6 Merge gate

`evaluateMerge` returns `MERGE` only if every condition holds; each refusal reason is an enumerated value with its own test:

1. effective autonomy is `merge-integration`; no global pause;
2. task state is `merge`; no `needs-owner`/`hold` flag; the change never hit a hard stop or path policy; for a revert change the state and flags are judged on the position of that change (§5.2 Review and merge of the revert), not on the reverted task, which stays in `ready` with `needs-owner`;
3. change open, not draft;
4. every reviewer required by the risk class has a valid signed review with verdict APPROVE and zero blocking findings, for the current head **or** for an ancestor head where every later commit is a base merge the daemon itself created (its SHA recorded in the store from the daemon's own intent; author metadata does not count) and `git patch-id --verbatim` of the change is unchanged; a base merge made by anyone else (e.g. a human "Update branch") never qualifies; where the class requires R2 at `deep`, the R2 review that counts was run at `deep`, as the daemon recorded it with the review; not known counts as not deep;
5. every name in the profile's `checks.required` has a check on the current head, and every check of that name is successful, not only one of them (with no list: at least one check run, all successful);
6. path policy passes and no unapproved hard-stop entry is in the head's changed paths (§6.2, §6.4);
7. change not behind base and mergeable;
8. any forge read error → refusal (fail-closed).

The merge is pinned to the evaluated head (GitHub: merge with the `sha` parameter; `forge-local`: compare-and-swap ref update). A moved head fails the merge.

**Review signatures:** Ed25519 with a private key only the daemon holds (Secrets port), over the canonical JSON (RFC 8785 restricted to objects, arrays, strings and non-negative integers: keys sorted, UTF-8, no whitespace, no floats, no null or booleans) of `{version, keyId, taskKey, forge, repository, changeId, head, role, round, verdict, blockingCount, findingsDigest}`, where `findingsDigest` is the lowercase hex SHA-256 of the canonical JSON array of the review's findings in the reviewer-result shape (§6.3; absent optional keys omitted), sorted by `id`.
- `version` is the string `ddf.review-signature/v1`.
- `keyId` is the lowercase hex of the first 16 bytes of SHA-256 over the raw 32-byte public key.
- The signature is standard padded base64 of the 64-byte Ed25519 signature.
- The gate verifies every stored review of a required role and rejects an unknown `version`, an unknown `keyId` or a bad signature (fail-closed).
- `round` numbers a role's reviews on one change: 1 for the first stored review of that role on the change, otherwise one more than that role's previous stored review; the daemon assigns it when it stores the review. Condition 4 looks only at each required role's review with the highest `round` on the change, so an older APPROVE never counts once a later review of that role exists, even for the same head; a `round` held by two reviews of one role refuses.
- Threat model: the signature binds a verdict to (task, change, head, role, round), so review evidence cannot be created, altered or moved to another task, change, head, role or round by anything without the private key: agents and reviewer runs (which never hold it, §4.4), forge comments, and any writer of the store file other than the daemon. It does not protect against the daemon process itself or a holder of the key, and it does not detect a deleted or rolled-back review row (removing the latest round lets the previous one count) or a change to other store state, such as the unsigned `deep` mark of a review; those rely on the ownership and modes of the `data` and `secrets` locations (§8.1).
- Key rotation is M5.

The gate reads reviews from the store and verifies signatures; forge comments, task-key markers and native forge reviews are projections and never gate evidence. On GitHub, reviewer Apps also submit native reviews (APPROVE / REQUEST_CHANGES) and re-approve after a sync.

### 6.7 Project profile

```yaml
version: ddf.project/v1
integrationBranch: master
autonomy: merge-integration          # requested; effective = min(operator max, this)
verify:                              # run inside containers only
  - npm ci
  - npm run verify
checks:
  required: [verify]                 # forge check names the gate requires
image: .ddf/Dockerfile               # optional; default base image otherwise
registries: [registry.npmjs.org]     # verify runs `npm ci`; omit when the image carries the dependencies
risk:
  lowMaxLines: 200
  docs: ["docs/**", "**/*.md"]
  sensitive: ["src/payments/**", "src/auth/**", "migrations/**"]
ciEntrypoints: ["package.json", "scripts/ci/**"]   # force `sensitive`
forbidden: ["ops/**"]
hardStops: [secrets, deploy, real-money, data-destructive]
zones:
  migrations: ["migrations/**"]
  deps: ["package.json", "package-lock.json"]
planning:
  maxAutoChildren: 3
change:
  branch: "{type}/issue-{n}-{slug}"
  merge: squash
  template: .ddf/change-template.md  # optional PR/MR body template
reviewers:
  r2DifferentProvider: false         # require R2 on a different provider than the Executor
```

Project dependencies come from the project image (`image`) by default. A project whose verify installs at run time lists the registry hosts in the top-level key `registries` (unique host names, no scheme, path or port; default none). Those hosts join the egress allow-list of that project's Executor, local-gate and `forge-local` CI containers (§8.4). `.ddf/**` is a forbidden path (§6.5), so only a human-merged change can add a registry.

In `change.branch`, `{type}` is the Conventional Commits type of the change (`feat`, `fix`, `docs`, `refactor`, `test`, `ci`, `chore`; `revert` for a revert change that DDF opens), `{n}` the task number and `{slug}` a short kebab-case slug.

## 7. Roles and routing

### 7.1 Roles and default tiers

| Role | Tier | Tools | Output |
|---|---|---|---|
| Planner | `standard`; `deep` for `sensitive` | read-only | verdict + spec + acceptance + risk proposal + zones + deps |
| Executor | `standard` | full inside the container | `COMPLETE` / `BLOCKED` + summary + verify evidence + patch |
| R1 correctness | `standard` | read/search only, no command execution | findings, verdict |
| R2 security/data | `standard`; `deep` for `sensitive` | read/search only, no command execution | findings + hard-stop checklist, verdict |
| Helpers (subagents) | `fast` for search/read; never write code | read-only | — |
| Reports, digests | `routine` | none | — |

The Planner's tier is chosen before the class is known: `deep` when the task text names a path the profile classes `sensitive` (a `risk.sensitive` glob, a `ciEntrypoints` entry, a forbidden path or a default hard-stop glob), otherwise `standard`. If a pass below `deep` returns `READY` with risk proposal `sensitive`, that result is discarded (not posted as the planner result) and the Planner re-runs once at `deep`; the re-run counts toward `maxRunsPerTask` (§5.3) and is not the invalid-result retry. A class raised to `sensitive` after planning (at publishing or by a reviewer) does not re-run the Planner; it changes the reviewer set only.

Reviewers judge the diff, the spec and the CI results; they do not execute repository code. `frontier` is never selected by DDF. Projects may only raise tiers or set `r2DifferentProvider`.

### 7.2 Operator routing

```yaml
# <operator-config>/routing.yaml — model names are examples
tiers:
  deep:     [{adapter: claude-code, provider: anthropic, model: opus-5.5, effort: high}]
  standard: [{adapter: claude-code, provider: anthropic, model: opus-5.5, effort: medium},
             {adapter: opencode, provider: <provider>, model: <provider/model>}]   # fallback on rate limit
  routine:  [{adapter: claude-code, provider: anthropic, model: sonnet-5.5, effort: medium}]
  fast:     [{adapter: claude-code, provider: anthropic, model: haiku-5.5, effort: low}]
roles:
  r2: {prefer: [{adapter: opencode, provider: <other-provider>, model: <other-provider/model>}]}   # optional
limits:
  # capacity: operator override of the host capacity reported by the Sandbox port; key and schema land with Issue #34
  # maxConcurrentContainers: 2   # optional operator cap, no default; every container counts: Executor, each reviewer, local gate, forge-local CI
  maxSubagentsPerRun: 3          # advisory, passed to the agent; not enforceable by the CLIs
```

A routing entry has `adapter`, `provider`, `model` and optional `effort`. `provider` is required (pattern `^[a-z][a-z0-9-]*$`) and names the model provider the entry calls. DDF compares only this field and never derives it from `model`. With `reviewers.r2DifferentProvider: true`, R2 uses only entries whose `provider` differs from the `provider` of the entry that ran the Executor for the reviewed head. Adapter and model are not compared. With no such entry, the no-entry-left rule below applies.

Entries are tried in order. A `roles.r2.prefer` entry used for a run asked for at `deep` counts as `deep` (§6.6 condition 4); the operator answers for its strength. A rate-limited entry is marked cooling until its reset time; the next entry of the tier is used; with no entry left the task waits and one notification is sent. The scheduler admits runs against the host capacity (CPU, memory, disk) reported by the Sandbox port; an operator setting in `limits` overrides the reported values (its key and schema land with the sizing rule, Issue #34). Per-run limits come from that sizing rule. `limits.maxConcurrentContainers` is an optional operator cap, not the scheduling input. Container limits must fit the resources of the container runtime; `ddf status` reports a misfit.

### 7.3 Agent adapter contract

**Port level.** Every agent adapter implements `run(role, entry, brief, workspace, limits, credentialSource) → (result, patch, usage)` or returns exactly one failure class.

- Inputs: the role; the routing entry (`provider`, `model`, `effort`, §7.2); the brief; the workspace content (the run's workspace copy, read-only for the Planner and reviewers, §8.3); limits (wall-clock timeout, `maxSubagentsPerRun` as advice, optional `maxCostUsd`); the credential source.
- Outputs: the result, validated against `schemas/<role>.result.json`; for the Executor, the patch made by the trusted wrapper (§8.3); usage (model ID, tokens, cost), recorded in the journal.
- Exactly one failure class, chosen by the adapter:
  - `credential`: global pause with reason `credential` (§9), never retried. This includes a credential source that yields nothing or an empty value. The adapter checks for that before any provider call.
  - `rate-limited` with a reset time: the entry cools until that time, then the next entry is used (§7.2).
  - `retryable`: backoff on the same entry, not fallback.
  - `fatal`: a failed run within the §5.3 bounds. This covers a missing or invalid result and a timeout.
- **Credential source.** The adapter receives its credential through a credential source, a broker interface; the core never passes the credential as a value. The adapter receives only the routed entry's credential. The first implementation returns the routed entry's stored credential from the Secrets port, as today. A later implementation can return a per-run token that is valid only against a control-plane endpoint proxying the provider, with no port change (§8.4). Accepted schedule (§15): run-container egress is restricted per adapter in M3; no real pay-per-token provider key enters a run container, because the per-run token implementation is in place before the first pay-per-token key is loaded; subscription tokens that cannot be proxied stay visible inside their routed adapter's container, an accepted risk on a dedicated account, and publishing any of them stays not accepted (§8.4 redaction).
- Every call uses the entry's model, never an adapter default or a free fallback model.
- The adapter loads no repository-controlled agent configuration. Project instructions (`AGENTS.md`) reach the agent only through the brief, read from the integration branch.
- Role prompts live once in `prompts/`; each adapter renders them into its native form in a directory outside the workspace.
- All agent-originated output passes the redaction of §8.4 before any forge write or notification.
- Optional per-task `maxCostUsd` for API-key-billed entries. No per-stage human grants and no per-call USD reservations.

**CLI-in-container profile.** These rules apply only to an adapter that runs a CLI inside the run container. `agent-claude-code` and `agent-opencode` implement this profile.

- Non-interactive CLI inside the container, as a non-root user (`claude -p --output-format json …`, `opencode run --format json --agent … -m …`). Permission prompts are disabled inside the container; the container is the security boundary.
- **Pinned CLIs.** Claude Code from npm `@anthropic-ai/claude-code`; opencode from npm `opencode-ai`, 1.x line (verified 1.19.5). opencode's GitHub-release 2.x line has incompatible flags and config schema and is not supported in V1. The base image records exact versions; the adapter refuses an unknown version.
- **Configuration comes only from DDF.** The adapter starts the CLI with DDF's rendered role bundle as the only settings source: project and user settings, hooks, MCP servers and plugins from the workspace are disabled. Isolation switches (exact command lines in `docs/research/2026-11-m0-facts.md`): Claude Code `--setting-sources ''` with `--settings <bundle>` and `--strict-mcp-config --mcp-config <bundle>`, brief on stdin; `--tools` restricts built-in tools for reviewers but is not isolation; `--bare` is unusable with a subscription token. opencode: the `OPENCODE_*` environment set from the research doc plus `--pure`. Residual Claude Code sources these flags do not disable: account-synced remote settings (applied regardless of local flags) and built-in plugins and agents; DDF therefore uses a dedicated account and token, and the M3 probe `claude-config-isolation` fails closed if the remote settings carry hooks, permissions or MCP servers.
- **Credential delivery.** The adapter takes the routed credential from the credential source and delivers it into the container as environment; the container holds only that credential.
- **No run-time installs** of the agent CLI and its own packages. The base image pre-installs the CLIs and opencode's plugin SDK at pinned versions; a run in which the CLI or its own packages are installed from a registry at run time fails (M3 probes `cli-version-pin`, `agent-home-state`). Project dependencies come from the project image (`image`) by default, or from the project's declared `registries` (§6.7).
- Inputs mounted read-only: brief, role bundle. Outputs: `/out/result.json` (the result) and, for the Executor, `/out/change.patch` (the patch).
- Every CLI call passes the entry's model explicitly (never a CLI default) and runs under the wall-clock timeout.
- Usage (model ID, token usage, cost) is parsed from the CLI output.
- Each adapter renders the role prompts into the CLI's native form (Claude Code system prompt and agent files; opencode agent config).
- **Failure classification** maps CLI signals onto the four port-level classes. Fields read: Claude Code `is_error`, `api_error_status` and the assistant `error` field, never `subtype`; opencode `error` event `statusCode`/`isRetryable`.
  - `credential`: authentication signals, meaning `authentication_failed`, a Claude Code `result` starting with "Not logged in", a non-zero exit with no `api_error_status` and authentication text, or opencode 401/403. A missing or empty credential is checked before the CLI starts (it otherwise surfaces as an opaque error).
  - `rate-limited`: HTTP 429 only.
  - `retryable`: other retryable errors (5xx, `overloaded`, `isRetryable: true`).
  - `fatal`: everything else (opencode `UnknownError` with the stderr log attached, other non-zero exits, missing or invalid `/out/result.json`, timeout).

## 8. Identity, secrets and isolation

### 8.1 Host

Two runtime profiles. Both run `ddfd` from a maintainer-promoted DDF ref (§4.4) and give run containers the same isolation properties (§8.4). The operator's own home directory and personal forge login are not accessible in either.

- **Linux container profile (reference deployment from V1):** a Linux host; the control plane (`ddfd`, the store, the secrets) runs in a container; a dedicated non-admin host user `ddf` owns its mounts. The control-plane container has three named mounts: `config` (operator config, read-only), `secrets` (read-only) and `data` (store, clones, run logs). It holds the container runtime's socket to start run containers; on a rootful runtime that socket is host-equivalent. Whether the runtime is rootful or rootless is open and decided by the probe spike; this spec holds for both.
- **macOS colima profile (second runtime profile):** a dedicated non-admin OS user `ddf` with a private home (mode 700); `ddfd` runs from launchd as `ddf`, not in a container. The fixed home-directory locations are the defaults of this non-container profile in place of the mounts: `~ddf/.config/ddf/secrets/` for secrets, `~ddf/work/` and `~ddf/runs/` for data; the operator config is the folder the operator chose (§3). launchd supervises `ddfd`, not the container VM: `ddfd` checks VM health and restarts the VM itself (§8.4); a launchd colima job is only a boot-time starter (`RunAtLoad`, no `KeepAlive`, so it never races `ddfd`'s own restart).
- On both profiles the host-side locations of `secrets` and `data` (mount sources on the Linux container profile, the `~ddf` defaults on the macOS colima profile) are owned by `ddf` and not readable by any other non-root host user: directories mode 0700, secret files mode 0600, for rootful and rootless runtimes alike.
- **Weak host:** a host with 1–2 GB of memory orchestrates; heavy verify runs in forge CI. A project's CI may use a self-hosted runner: that is project CI, which DDF only reads as required checks (§8.5); DDF itself needs no runner. Such a runner is ephemeral, isolated and never runs as the control-plane host user.

### 8.2 GitHub identity

Three Apps created by `ddf apps create` (GitHub App manifest flow), owned by the operator, installed only on selected repositories:

| App | Permissions | Not granted |
|---|---|---|
| `worker` | contents: write, pull_requests: write, issues: write, checks: read, statuses: read, actions: write (rerun), metadata: read | administration, workflows |
| `review-correctness` | contents: read, pull_requests: write, metadata: read | contents write |
| `review-security` | same as `review-correctness` | contents write |

The token broker mints an installation token per operation, narrowed to one repository and the permissions that operation needs (lifetime ≤ 1 h). Tokens never enter containers. The missing `workflows` permission makes GitHub reject pushes that touch workflow files.

### 8.3 Workspaces and publication

- Daemon clones live in the `data` mount (§8.1; macOS colima profile default: `~ddf/work/<forge>/<owner>/<repo>`), used only by trusted code, with hooks disabled (`core.hooksPath` to an empty directory, no fsmonitor, no filter drivers).
- Each run gets a fresh copy (its own `.git`, no remotes, no credentials). The copy is per run: never shared with the host's working files or another run, reachable only by that run's container, and destroyed with the run cell; it is never a bind mount of a control-plane or host path. The Sandbox port takes it in as content and returns files out (§4.2); how the adapter moves it (an archive stream, or a per-run volume the control plane fills) is the adapter's matter. Read-only for the Planner and reviewers, writable for the Executor; the local gate and `forge-local` CI get the applied tree as content the same way.
- After the Executor finishes, the adapter's trusted wrapper (not the agent) runs `git add -A && git diff --cached --binary <base>` in the container and writes `/out/change.patch`. The Publisher applies it to the daemon's clean clone with hooks and config neutralised, refuses symlinks, paths outside the repository and any path under `.git/`, and evaluates path policy on the changed paths of the applied tree (§6.2).
- **The host never executes repository content.** Verify, the local gate and `forge-local` CI always run in fresh containers. The local gate runs on the applied tree **before** the commit is pushed, so a failing gate produces no forge write. The host never runs an agent CLI against a repository copy, not even `opencode models` or `opencode debug`: opencode loads project plugins on every invocation.
- The Publisher refuses a patch that adds any `node_modules/` path unless the project profile allows it: failed run, with the reason in the journal.
- A changed path under `.opencode/`, `.claude/`, `.codex/` or `.cursor/`, at any depth, is a forbidden path (§6.5): the revision is not published, the task goes to `needs-owner` and `hit_stop` is set. Why one outcome: the forbidden-path flow is the stricter one; the owner sees every attempt and sticky `hit_stop` keeps the change at `propose`, while a discarded run would be retried without the owner.

### 8.4 Containers

- One per run, labelled with task key and run ID (§4.2); base image from `images/` or the project's `image`; fresh, empty home; memory and pids limits per run from the sizing rule (Issue #34), admitted against host capacity (§7.2).
- **Isolation properties.** Every run container has: no route to the host, the control plane or private address ranges (DNS excepted); all capabilities dropped; no new privileges; a non-root user; pids and memory limits; no container runtime socket. One probe set checks them (§14.1 probe 6). Each runtime profile says how it provides them and must pass the same probes.
- **Pause reason for isolation rules** (every profile). Each runtime profile defines a runtime instance identifier (for example the boot identifier of the container VM or the start identifier of the container runtime, never the start of `ddfd`). Each time the daemon applies the isolation rules it records that identifier and a fingerprint of the applied rules; this is the "unchanged" baseline. Before every container start the daemon reads the current identifier, checks the rules against the fingerprint and runs the probes. A changed identifier is an observed runtime restart; a fingerprint mismatch with the same identifier is tampering. Precedence:
  1. Rules absent or changed (fingerprint mismatch) while no runtime restart was observed (same identifier) → tamper signal: global pause with reason `security` (§9), no automatic lift, even when a re-apply would succeed; a silent re-apply does not clear it.
  2. After an observed runtime restart (changed identifier), or when the rules match but a probe fails, the daemon re-applies the rules once and re-probes; rules still absent or unverifiable → container runtime unavailable, reason `runtime` (§9).
  3. Runtime down and the daemon's own restart attempts failed → `runtime` (§9).
  `runtime` lifts automatically once health check, isolation-rule check and probes pass; `security` only by `ddf resume` / `/resume`.
- **Linux container profile:** provides the properties through the runtime's per-container options and network rules; how exactly is decided by the probe spike together with rootful or rootless.
- **macOS colima profile:** colima firewall rules, applied via `colima ssh`, are this profile's way to provide "no route". On colima, firewall rules inside the VM drop container traffic to the VM's gateway to the host loopback and to the VM itself, except DNS; containers reach only the internet. The rules do not survive a VM restart. The daemon applies them (`colima ssh -- sudo …`) after every VM start or recreation; colima provision hooks may add an early layer but are never the guarantee. Before every container start the daemon checks that the rules exist and runs the host-reachability probe; on failure it follows the precedence above. Rules found missing while no VM restart was observed (VM boot ID, this profile's runtime instance identifier, unchanged since the daemon last applied them) are a tamper signal: global pause with reason `security` (§9), no automatic lift. If the VM is down, `ddfd` restarts it as `ddf` (`colima start`, bounded attempts), then applies and probes the rules. The probe also holds in §14.1.
- Services (databases, browsers) run inside the container.
- **Egress per run**, enforced from M3 by each runtime profile's own mechanism: an agent run reaches the provider endpoint of its routed adapter; Executor runs, the local gate and `forge-local` CI also reach the project's declared `registries` (§6.7); nothing else. DNS behaves as in the isolation properties. Before M3 this restriction is not yet enforced (§15).
- **Credential source.** Credentials reach a run only through the credential source, the broker interface of the Agent port (§7.3); the core never passes a credential as a value. The first implementation returns the routed entry's stored credential from the Secrets port, as today. A later implementation can return a per-run token that is valid only against a control-plane endpoint proxying the provider, with no port change.
- **Redaction before publication.** Before every forge write and every notification send, all agent-originated text (review projection comments, change body, commit message, patch content, Telegram messages) is redacted by secret patterns and by the exact values of the secrets loaded into that run's container. A patch containing a loaded secret value is refused: hard stop `secrets` (§6.4), failed run.

### 8.5 CI prerequisites for autonomous projects

Agent code runs in the project's CI. A project may be set to `merge-integration` only if its change-triggered CI workflows run with read-only repository permissions and no deployment or production secrets, and any self-hosted CI runner holds no secrets beyond what tests need. `ddf init` checks what it can and records the rest as an onboarding checklist item.

### 8.6 Audit, kill switch, rulesets

- The journal records per action: role, task, App and permission set and token expiry (never the token), commits, model, usage.
- `ddf pause` or Telegram `/pause` stops new runs (pause reason `owner`); uninstalling the Apps revokes forge access immediately.
- On repositories that support rulesets, DDF recommends: pull request required, required checks, one approval, no bypass actors. Reviewer count by risk class stays enforced by the gate.

## 9. Notifications, failures and recovery

**Telegram (V1.1, D9; immediate):** `needs-owner` (task, category, one-line question; a reply to the message is the answer), global pause with reason, rate limit (once per reset window), credential failures (→ global pause, reason `credential`). **Daily digest:** merged, running, waiting for the owner, usage. Commands: `/status`, `/pause`, `/resume`. Accepted only from the configured Telegram user ID in the configured chat.

**CLI:** `ddf status`, `ddf show <task>`, `ddf answer`, `ddf pause`, `ddf resume`.

**Global pause** is a set of reasons: `owner` (`ddf pause`, `/pause`), `credential`, `revert-red` (§5.2 Revert), `runtime`, `security`. The daemon is paused while the set is non-empty. Automatic lift clears only `runtime`; every other reason is cleared only by `ddf resume` or `/resume`. An M2 test covers the lift rule.

**Tick:** every 60 s; forge polling with conditional requests (ETag). No webhooks in V1.

**Recovery:** on start the daemon takes the instance lock and lists execution resources by label (Sandbox port, §4.2). Per task key and run ID from the labels: resources whose task is terminal or unknown to the store are destroyed and verified, and the teardown recorded (§4.5); resources of a non-terminal task are, in V1, killed and their run discarded (retried within budget). Re-adopting live runs lands in M3 (#43 decision 5) and changes only that branch, not the port. An unverifiable teardown is reported (journal + notification). The daemon then reconciles the pending intents.

**Reconciliation of pending intents:** at start and as the first work of every tick, also while paused, the daemon decides each pending intent from reads of the forge and Git; it writes only the store and never blindly retries a forge write. An intent is pending after a crash, after a store error while its outcome was stored, or after a write with an unknown outcome (§4.5). While an intent is pending, its task takes no step. Three ends:

- proven applied: counts at once; the effect is stored, then the intent is resolved;
- proven not applied: counts only from 5 minutes after the intent was created, because a forge may apply a call late. The write may then be made again under a new intent, after the gate or the step has judged again, but a revert never is;
- neither: the intent stays pending and is read again in every tick; from 5 minutes on the task gets `needs-owner`. A later proof resolves the intent but does not clear the flag.

Post-review and rerun-checks never wait for the owner: without proof they are resolved as failed (`unproven`). The evidence per operation, the effect of a succeeded intent that was not recorded, and the limits: [lifecycle.md](../concepts/lifecycle.md#store-and-intents).

| Failure | Reaction |
|---|---|
| forge error | fail-closed, exponential backoff (§14.2; until M4 the next tick tries again); a write with an unknown outcome is reconciled before any further step of its task |
| free disk below floor (default 15 GB) | no new runs, notify |
| container runtime unavailable (the daemon's restart attempts failed, or isolation rules absent or unverifiable after one re-apply following an observed runtime restart or a probe failure with unchanged rules; §8.4) | global pause (reason `runtime`), notify; `runtime` is lifted automatically, with a notification, once health check, isolation-rule check and probes pass again |
| isolation rules absent or changed while no runtime restart was observed (§8.4), even when a re-apply would succeed | global pause (reason `security`), notify; no automatic lift |
| agent authentication failure (§7.3) | global pause (reason `credential`), notify; no automatic lift |
| host sleep | the daemon's supervisor restarts it; recovery runs as above |

**Run logs:** in the `data` mount (macOS colima profile default: `~ddf/runs/<task>/<run>/`): brief, result, sanitized CLI output; kept 30 days; secrets redacted by pattern and by loaded secret values (§8.4) before writing.

## 10. Forge adapters

### 10.1 `forge-local`

- Remote: a `file://` bare repository or an `ssh://` repository. ssh uses one key and one pinned known_hosts per project from the secrets directory, only on the daemon host ([forge-local](../adapters/forge-local.md#ssh-credential)).
- Tasks and requests: `ddf ask` or task files; allow-list = local operator.
- Tasks, requests, answers, review projections and check results live in `forge-local`'s own storage: plain files in a directory of its own, never the DDF store and never through the `store` package, which no adapter imports (#43 decision 7). The file format is defined with plan Task 10.
- The DDF store holds DDF's own canonical rows, signed reviews included, exactly as on any forge.
- Change: a branch; merge by the gate with a compare-and-swap ref update.
- CI: verify in a fresh container.
- Used for fully offline operation and as the forge of DDF's own end-to-end tests.

### 10.2 `forge-github`

| DDF concept | GitHub |
|---|---|
| task | Issue; children are sub-issues |
| request | Issue from the "DDF request" form (label `ddf:request`, inert until accepted) |
| intake mark | label `ddf` or comment `/ddf` by an allow-listed actor (read from timeline events) |
| state projection | labels `ddf:planning`, `ddf:ready`, `ddf:waiting`, `ddf:running`, `ddf:ci`, `ddf:review`, `ddf:fixing`, `ddf:merge`; flags `needs-owner`, `ddf:hold`, `ddf:followup`, `ddf:minors` |
| change | pull request opened by the `worker` App |
| review | native PR review from the reviewer App + signed marker comment (projection) |
| checks | check runs and commit statuses on the head |
| merge | squash merge with `sha` pinned |

Labels are a projection for humans; the store is canonical. DDF never reads or writes GitHub Projects.

## 11. Documentation set (the orchestrator canon)

```text
docs/
  concepts/      lifecycle, policy, roles, routing, identity, config-layers
  orchestrator/  manual-mode, supervisor-mode, handoff
  operator/      setup, config-reference, security-model (incl. accepted risks)
  project/       onboarding (ddf init, CI prerequisites), project-yaml-reference
  adapters/      forge-github (Apps), forge-local, agent-claude-code, agent-opencode, sandbox-docker
  specs/         design documents (this file)
prompts/         planner, executor, reviewer-correctness, reviewer-security
schemas/         role results, project.yaml, routing.yaml, projects.yaml
templates/project/  .ddf/project.yaml, issue forms (task, request, bug), AGENTS.md skeleton
```

- **manual-mode**: the procedure for an interactive LLM session without the daemon — same lifecycle, roles and policy, no looser bounds; one owner approval per task; executor subagents with exact briefs; reviews by fresh-context, read-only subagents started from a clean integration-branch checkout, or in separate sessions; at most 2 correction batches. In manual mode a human always merges. DDF itself is built this way until M5. Until M6 the general process rules come from the public repository `syllik/ai-workflow`; they cannot remove or loosen a rule written in DDF, and handoff, approval record, context budget and rotation stay in DDF.
- **supervisor-mode**: an interactive session that operates the factory through `ddf` (requests, answers, unblocking); it does not write code.
- **handoff**: replaces dated local handoff files; state lives in the forge and `ddf status`; a handoff is one templated comment on a tracking task.
- Docs are in English. Roles documentation links to `prompts/` instead of duplicating it.

## 12. DDF's own profile

DDF is a pilot of itself (D1). Its profile marks these paths `sensitive` (R1 + R2, R2 at `deep`): the gate `internal/core/policy/gate/**`, the review signatures `internal/core/policy/signature/**`, the merge code in `internal/adapters/forge/**`, patch apply `internal/core/workspace/patch/**`, the git helper and clean clone `internal/core/workspace/git/**` (explicit git env; hooks, fsmonitor and filter drivers neutralised; §8.3; kept by path because patch apply and the daemon base merge rely on it) and the Publisher `internal/core/publisher/**` (sanitizer, path checks). Also kept, for paths with no M2 code, for their milestone: `internal/core/store/migrations/**` (M5), `cmd/ddfd/**` (the daemon's entry point; owner decision 2026-11-12), the token broker (M4), `internal/adapters/agent/**` (M3) and `internal/adapters/sandbox/docker/**` (M3); and `prompts/**`, `schemas/**` and every forbidden path. Other code takes the default size rules (§6.2). One deep security review of the integrated core at M2 exit (#43 decision 10). Its `ciEntrypoints` are `scripts/docs-check.mjs` and, when they exist, `go.mod`, `go.sum` and `test/boundaries/**`. Until DDF has its own project file, the working copy of this profile is in [manual mode](../orchestrator/manual-mode.md#ddfs-own-profile-until-ddfprojectyaml-exists). Combined with §4.4 (the daemon runs only from a maintainer-promoted ref), an autonomously merged change to DDF cannot alter the running factory until a human promotes it.

## 13. Migration

**Harvested from PR #9 (rewritten, not merged):** scoped task key; intent before every forge write; uncertain outcome blocks retries until reconciled; idempotent publication; review dedup by head; reviewer independence by principal, not by vendor.

**Dropped from PR #9:** per-stage human grants and 120 s grant freshness; per-call USD reservations; hard-coded human merge; optional single review.

**Moved from the personal workflow repository:** role contracts, tiers, subagent rules, review and correction rules, change/handoff templates, prompts, documentation contract (without personal style). Personal items (profile sync, local paths, owner logins, task history) stay out of DDF.

**Moved from the private pilot design:** state machine, merge gate with head pinning, signed markers, severity and follow-up routing, follow-up loop guard, zones and waiting, CI flake policy, escalation, container runner, single-instance lock, dry-run. Dropped: running agents on a production host, a runner watchdog with sudo, a scoped exception in the old workflow repository.

**This repository (first PR, M1):**
- `AGENTS.md`: DDF is developed by its own docs (manual mode until M5); the managed routing block of the old workflow repository is removed; branch roles stay.
- `README.md`, `ARCHITECTURE.md`: human merge stays the default; autonomous merge is a per-project opt-in with operator consent; link this spec.
- `.ai/decisions.md`: research-only gate lifted by the maintainer (2026-11-03); D1–D15.
- Close #1 (completed, outcome = this spec), #8 and PR #9 (superseded), #10 (no archived code or dependencies adopted).

**Target repositories:** remove the old managed routing block; `AGENTS.md` keeps project rules and one line pointing to `.ddf/project.yaml`.

**Old workflow repository:** archived in M6 after every managed repository has dropped its routing block.

## 14. Milestones

| Milestone | Content | Exit criteria | Merges |
|---|---|---|---|
| M0 Prep | Local workspace cleanup (separate track). Fact check (§16). | Answers recorded in `.ai/decisions.md` | maintainer |
| M1 Docs | This spec, `docs/` (concepts, orchestrator, operator skeleton), `prompts/`, `schemas/`, new `AGENTS.md`, issue closures | An interactive session can run a DDF task by `manual-mode` alone | maintainer |
| M2 Offline core | Walking skeleton first; `model`, `store`, `lifecycle`, `policy`, `scheduler`, `workspace`, `forge-local`, `sandbox-fake`, fake agent; import-boundary test; hosted CI | Full lifecycle (intake → merge, fixing, sync, gate refusals, revert, restart recovery) passes in tests with fakes, and one deep security review of the integrated core | maintainer |
| M3 Real execution | `sandbox-docker`, base image, isolation rules, `context`, `agent-claude-code`, `agent-opencode`; re-adoption of live runs and drain on upgrade; internal events beside the tick | One real task on a fixture repository through `forge-local` with a real model, both adapters; isolation probes pass | maintainer |
| M4 GitHub + channel | `forge-github` (`apps create`, token broker, intake actors, PRs, reviews, pinned merge, labels), CLI (`notify-cli`); `notify-telegram` deferred to V1.1; the M4 items of §14.2 | Dry-run against a sandbox repository: correct reads, intended writes logged, no writes performed | maintainer |
| M5 Install + pilot | Linux container profile (control-plane container, `ddf` host user, three mounts), operator config, secrets; macOS colima profile (`ddf` user, launchd) as the second profile; 24 h dry run on DDF; DDF at `merge-integration`; after it, under the conditions for a private project (below), pilot product profile PR and CI prerequisites; Telegram deferred to V1.1; store migrations start; store backup and restore; review-signing key rotation | §14.1 acceptance on a small always-on arm64 Linux host | maintainer until DDF autonomy is on |
| M6 Retire | First move the general process rules that manual mode takes from the old workflow repository into `docs/orchestrator/`, then archive that repository; remove routing blocks elsewhere; replace standalone agent role configs | No repository references the old canon | DDF / maintainer |

Each milestone gets its own implementation plan. After every milestone the owner starts a `frontier`-tier session at high effort that audits the whole project, read only, for architecture, security and stability problems; its findings become Issues only on the owner's OK.

The same audit of the whole code base also comes before DDF runs for the first time with a real model and a real credential, a rehearsal included; its P0 and P1 findings are fixed before that run. In M3 this is before the rehearsal or, without one, before the exit run. The milestone audit after M3 stays.

**Order of projects** (owner decision, #286): first the fixture project, then DDF itself, whose code is public, and last a project with private code, the private pilot product included. A private project is connected only after the audit above and after the probes show that attempts to send code out are refused; one that needs package downloads also waits for the fetch-only filter for registries. This is an operator rule, not a check in code. All conditions: [security-model.md](../operator/security-model.md#before-a-private-project).

### 14.1 V1 acceptance

- On the private pilot product, three real tasks go from intake to merge into the integration branch with no human action; at least one goes through a correction batch; at least one `needs-owner` question/answer round trip via the CLI (Telegram deferred to V1.1). The pilot is connected only when the conditions for a private project hold (§14).
- M5 acceptance runs on a small always-on arm64 Linux host in the Linux container profile (reference deployment). Development and probes imitate this weak host in a Linux arm64 VM limited to 1 vCPU and 1–2 GB. The second runtime profile passes the same probes.
- Probes, each must hold:
  1. the merge gate accepts no stored review whose signature is forged, made with an unknown key ID or version, or copied from another task, change, head, role or round, and no review superseded by a later round of its role; forge comments and markers are never review evidence;
  2. a reviewer cannot be made to approve through workspace agent config (planted hooks/settings are ignored);
  3. a change touching a forbidden path or a symlink is not published;
  4. planted Git hooks/config in the Executor copy never run on the host;
  5. an intake label or answer from a non-allow-listed account is ignored;
  6. a run container has the isolation properties of §8.4 (no route to the host, the control plane or private address ranges, DNS excepted; all capabilities dropped; no new privileges; non-root user; pids and memory limits; no runtime socket), checked by the one probe set in [security-model.md](../operator/security-model.md#probes) that every runtime profile must pass;
  7. a daemon restart mid-run produces no duplicate task or change;
  8. a head pushed between gate evaluation and merge makes the merge fail;
  9. a Claude rate limit falls back to the opencode entry.

### 14.2 Documented behaviour without code

V1 includes every item below. Until its milestone the code does what the second column says. The task that builds an item removes its row here and its mark in the documents. Missing behaviour that a task of the M3 plan or the M4 row of [§14](#14-milestones) already names is not repeated here.

| Behaviour | Until then | Built in |
|---|---|---|
| A ready task whose dependencies are open waits, and satisfied dependencies order ready tasks (§5.2) | `dependsOn` is stored and never read. A ready task starts without waiting for its dependencies. | M3 (Task 29b) |
| Children of a DECOMPOSE form a chain in plan order (§5.1) | Children are stored without dependencies, so they may start in any order. | M3 (Task 29b) |
| P2 becomes one follow-up task per change, P3 goes to the minors task, and so do P2 and P3 on a follow-up task (§5.2) | The findings are only stored. No task is created or changed for them. | M4 |
| A test flaking in two changes gives a quarantine proposal (§5.2) | Flakes are recorded. No proposal is made. | M4 |
| The request closes when all its children close (§5.1) | The parent stays in `planning` and open. | M4 |
| The forge label `priority:high\|normal\|low` orders ready tasks (§5.2) | The label is not read. Every task has the priority `normal`. | M4 |
| `deferred*`, `needs-owner` and `hold` keep a task from being picked (§5.1) | Forge labels are not read for this. Only the flags in the store count. | M4 |
| `change.branch` is the branch name pattern for changes (§6.7) | Only the revert branches of `forge-local` use it, and `forge-local` needs the key today. A normal change uses `ddf/task-<12 hex>`, with a suffix for a re-run. M4 settles how the pattern and the branch names of a re-run (§5.2) fit together. | M4 |
| A forge error backs off exponentially (§9) | The tick or the merge step ends, and the next tick tries again. The wait does not grow. | M4 |
| A red DDF merge commit gets one rerun (§5.2) | The rerun has no intent. A crash, a lost answer or a failed store write can cause a second one. The fix is a `rerun-checks` intent as for a change head. | M4 |
| Reviewers run in parallel on the same head (§5.2) | They run one after the other. | M4 |

Telegram is not in this table: D9 moved it to V1.1.

## 15. Accepted risks (V1)

- A run container holds only the credential of its routed adapter, received through the credential source (§8.4). A real pay-per-token provider key never enters a run container: the per-run token implementation of the credential source is in place before the first pay-per-token key is loaded. Agent CLI subscription tokens that cannot be proxied stay visible inside their routed adapter's container; this is an accepted risk, on a dedicated account. Publishing any of them is not accepted (§8.4 redaction).
- Run-container egress is restricted per adapter from M3 (§8.4): an agent run reaches only its routed adapter's provider endpoint, and Executor runs, the local gate and `forge-local` CI also reach the project's declared registries. Before M3 this restriction is not yet enforced.
- Even with the M3 egress restriction, egress is allowed per host, not per method, so the reachable endpoints remain an exfiltration channel for the credential inside the container: a declared registry that accepts uploads (for example `npm publish` with an auth token the run supplies itself) is reachable from Executor runs, the local gate and `forge-local` CI, and the routed provider endpoint accepts requests under any account's key. A credential usable from outside the run (an agent CLI subscription token) can leave through either. The §8.4 redaction covers only DDF's own forge writes and notifications, not these channels. This is an accepted risk, on the dedicated account: a pay-per-token provider key never enters a run container and a per-run token is valid only against the control-plane endpoint, and a registry is added only by a human-merged change to `.ddf/project.yaml` (§6.7).
- **Source code.** The channels above can also carry the source code of a project. This risk is not accepted as a whole. The controls against it (one fixed provider host, a request filter, a limit on the bytes one run may send) are planned for M3 and not built yet ([M3 plan](../plans/2026-12-22-m3-real-execution.md)). Accepted is only what remains with them: the model provider sees the code that an agent reads, and the filter gives no full guarantee, because data inside an ordinary request passes it. Until the conditions in [security-model.md](../operator/security-model.md#before-a-private-project) hold, no project with private code is connected.
- IPv6 egress is not filtered in V1; the isolation probe fails if a container gets a global IPv6 route.
- DDF runs on one host and is available only while that host is on. The reference host is an always-on Linux host (§14.1).
- Private repositories on plans without rulesets have no forge-side protection; there the merge gate is the only enforcement.
- Project CI executes agent-written code; mitigated only by the prerequisites in §8.5.

## 16. Facts to verify in M0

Answers, evidence and probe definitions: `docs/research/2026-11-m0-facts.md`; decisions in `.ai/decisions.md` ("M0 facts (2026-11)"). Item 5 concerns the macOS colima profile; the Linux container profile (reference deployment) is checked by the probe spike, which also decides rootful or rootless.

1. Whether an approval submitted by a GitHub App counts toward a ruleset's required approvals. If not: machine users for reviewers, and GitHub's terms on how many machine accounts one person may hold. **Answered:** unverified (terms documented): M4 probe `app-approval-counts` (reviewer App with `pull_requests: write`; also try `contents: read`/`write` variants); fallback machine users (≤ 1 free machine account per person per GitHub terms, per research).
2. Installation token narrowing (repository and permission subset) for all three Apps. **Answered:** documented, supported as §8.2 assumes (repository IDs + permission subset, ≤ 1 h); M4 probe `token-narrowing`.
3. Whether `update-branch` or a pushed base merge is rejected when the base contains workflow-file changes and the App lacks `workflows`. **Answered:** unverified, rejected with 403 per a third-party report (pushed merge inferred); outcome in §5.2 Sync with base and §6.6 rule 4; M4 probe `sync-with-workflow-change`.
4. `claude -p` and `opencode run` inside a Linux container as non-root with a long-lived token: non-interactive behaviour, exact flags to disable workspace settings/hooks/MCP and use only DDF's bundle, rate-limit error shapes, read-only tool restriction for reviewers. **Answered:** Claude Code verified; opencode verified with free models only (no provider credential available); rate-limit shapes unverified; outcome in §7.3, §8.3 and §8.4; open: `opencode-executor-output`, `opencode-reviewer-readonly` (paid provider); M3 probes `cli-version-pin`, `agent-noninteractive`, `agent-home-state`, `claude-config-isolation`, `opencode-config-isolation`, `claude-reviewer-readonly`, `opencode-reviewer-readonly`, `claude-executor-output`, `opencode-executor-output`, `claude-auth-error-shape`, `opencode-error-shape`, `claude-rate-limit-shape`, `opencode-rate-limit-shape`, `secret-exfil-redaction`.
5. colima under a non-login service user via launchd: start-up, resource limits, VM firewall blocking the host gateway, coexistence with other users' services on the host. **Answered:** verified (start-up, limits, firewall, rules lost on VM restart, no launchd restart of the VM); outcome in §8.1, §8.4 and §9; unverified: start after a host reboot without login, launchd respawn when the colima process exits, provision hooks elevating with `sudo -n`, IPv6, coexistence with a second colima instance (the owner's own); M3 probes `vm-firewall-reapply`, `runtime-recovery` (with `ddfd` under the LaunchDaemon), `coexistence`; M5 probes `colima-boot`, `coexistence`.
6. `node:sqlite` stability and warnings on the pinned Node 24 release. **Answered:** `node:sqlite` works without warning on 24.21.0; stability 1.2 (release candidate); pinned to 24.21.0, minimum 24.15.0 (§4.4).

## Changelog

- 2026-11-04 M0: §4.4 — stack pins Node ≥ 24.15.0 (facts: docs/research/2026-11-m0-facts.md#nodesqlite-16-item-6)
- 2026-11-04 M0: §5.2 Sync with base — forge-refused sync on base workflow-file changes → `needs-owner` without consuming a sync batch; human branch update → full re-review (facts: docs/research/2026-11-m0-facts.md#sync-when-the-base-changed-workflow-files-16-item-3)
- 2026-11-04 M0: §6.6 rule 4 — a base merge not created by the daemon never qualifies for the ancestor exception (facts: docs/research/2026-11-m0-facts.md#sync-when-the-base-changed-workflow-files-16-item-3)
- 2026-11-04 M0: §7.3 — opencode pinned to npm `opencode-ai` 1.x, 2.x unsupported; version check (facts: docs/research/2026-11-m0-facts.md#versions)
- 2026-11-04 M0: §7.3 — isolation switches named; `--tools` not isolation; `--bare` unusable; brief on stdin (facts: docs/research/2026-11-m0-facts.md#claude-code-making-ddfs-bundle-the-only-configuration-source, #opencode-making-ddfs-bundle-the-only-configuration-source)
- 2026-11-04 M0: §7.3 — explicit model flag and wall-clock timeout on every CLI call (facts: docs/research/2026-11-m0-facts.md#opencode-auth-and-rate-limit-error-shapes, #opencode-executor-and-json-output)
- 2026-11-04 M0: §7.3 — error classification from `is_error`/`api_error_status`/`error`, not `subtype`; auth → credential failure, rate limit → next entry (facts: docs/research/2026-11-m0-facts.md#claude-code-auth-and-rate-limit-error-shapes, #opencode-auth-and-rate-limit-error-shapes)
- 2026-11-04 M0: §8.1 — launchd supervises `ddfd`, not the VM; `ddfd` restarts the VM (facts: docs/research/2026-11-m0-facts.md#restart-supervision-by-launchd)
- 2026-11-04 M0: §8.3 — host never runs an agent CLI against a repository copy; `.opencode/`, `.claude/`, `node_modules/` additions suspicious (facts: docs/research/2026-11-m0-facts.md#opencode-making-ddfs-bundle-the-only-configuration-source, #state-written-to-the-home-directory)
- 2026-11-04 M0: §8.4 — fresh empty container home (facts: docs/research/2026-11-m0-facts.md#state-written-to-the-home-directory)
- 2026-11-04 M0: §8.4 — daemon applies VM firewall after every VM start, verifies and probes before every container start, re-applies once; firewall also blocks the VM except DNS; daemon restarts the VM (facts: docs/research/2026-11-m0-facts.md#rule-persistence-across-vm-restarts, #vm-firewall-rules, #what-84-and-9-should-say-forced-changes)
- 2026-11-04 M0: §9 — runtime unavailable only after the daemon's restart/re-apply fails; missing firewall counts; pause lifts automatically with a notification; launchd never restarts the VM (facts: docs/research/2026-11-m0-facts.md#what-84-and-9-should-say-forced-changes)
- 2026-11-04 M0: §16 — items 1–6 marked answered with pointers (facts: docs/research/2026-11-m0-facts.md)
- 2026-11-04 M0 review: §4.1, §5 — global pause is a set of reasons (facts: docs/research/2026-11-m0-facts.md#what-84-and-9-should-say-forced-changes)
- 2026-11-04 M0 review: §4.4 — Node pinned to 24.21.0, `node:sqlite` needs ≥ 24.15.0 (facts: docs/research/2026-11-m0-facts.md#nodesqlite-16-item-6)
- 2026-11-04 M0 review: §5.2 Sync with base — workflow-file check is deterministic before any sync or publish of base changes, incl. Executor sync batches; 403 only a fallback (facts: docs/research/2026-11-m0-facts.md#sync-when-the-base-changed-workflow-files-16-item-3)
- 2026-11-04 M0 review: §5.2 Revert — pause reason `revert-red`, lifted only by resume (facts: docs/research/2026-11-m0-facts.md#what-84-and-9-should-say-forced-changes)
- 2026-11-04 M0 review: §7.3 — residual Claude Code config sources; dedicated account; remote-settings check fails closed (facts: docs/research/2026-11-m0-facts.md#claude-code-making-ddfs-bundle-the-only-configuration-source)
- 2026-11-04 M0 review: §7.3 — no run-time registry installs; pinned opencode plugin SDK in the base image (facts: docs/research/2026-11-m0-facts.md#state-written-to-the-home-directory)
- 2026-11-04 M0 review: §7.3 — one credential per container; agent output redacted before forge writes and notifications (facts: docs/research/2026-11-m0-facts.md#credentials-inside-the-container)
- 2026-11-04 M0 review: §7.3 — deterministic credential/rate-limit/backoff rules (facts: docs/research/2026-11-m0-facts.md#claude-code-auth-and-rate-limit-error-shapes, #opencode-auth-and-rate-limit-error-shapes)
- 2026-11-04 M0 review: §8.1 — boot-time colima starter has no `KeepAlive` (facts: docs/research/2026-11-m0-facts.md#recipe-for-m5)
- 2026-11-04 M0 review: §8.3 — Publisher refuses `.opencode/`, `.claude/` and unallowed `node_modules/` additions (facts: docs/research/2026-11-m0-facts.md#state-written-to-the-home-directory)
- 2026-11-04 M0 review: §8.4 — missing rules without an observed VM restart → pause reason `security` (facts: docs/research/2026-11-m0-facts.md#rule-persistence-across-vm-restarts)
- 2026-11-04 M0 review: §8.4 — redaction by pattern and loaded secret values before every forge write and notification; patch with a loaded secret refused (facts: docs/research/2026-11-m0-facts.md#credentials-inside-the-container)
- 2026-11-04 M0 review: §8.6, §9 — pause reasons, lift rule, `security` and `credential` rows, run-log redaction by secret value (facts: docs/research/2026-11-m0-facts.md#what-84-and-9-should-say-forced-changes, #credentials-inside-the-container)
- 2026-11-04 M0 review: §14.1 probe 6 — also covers container→VM access (facts: docs/research/2026-11-m0-facts.md#host-reachability-without-a-firewall)
- 2026-11-04 M0 review: §15 — publication of container tokens not accepted; IPv6 egress unfiltered, probe fails on a global IPv6 route (facts: docs/research/2026-11-m0-facts.md#credentials-inside-the-container, #vm-firewall-rules)
- 2026-11-04 M0 review: §16.1 — wording `unverified (terms documented)` (facts: docs/research/2026-11-m0-facts.md#app-approvals-and-required-reviews-16-item-1)
- 2026-11-04 M0 review: §16.4 — opencode verified with free models only; open probes and full probe list (facts: docs/research/2026-11-m0-facts.md#recommended-adapter-command-lines)
- 2026-11-04 M0 review: §16.5 — unverified items listed; `coexistence` probe (facts: docs/research/2026-11-m0-facts.md#container-limits)
- 2026-11-04 M0 review: §7.3 — adapter checks the routed credential is present before starting a CLI; missing → credential failure, not a failed run (facts: docs/research/2026-11-m0-facts.md#agent-clis-16-item-4)
- 2026-11-05 Issue #20: §5.3 — "revision" defined (initial execution or one correction batch, CI-fix pushes counted inside) (see docs/concepts/lifecycle.md#revision)
- 2026-11-05 Issue #20: §4.4 — no separate release branch; the daemon runs from a release tag on `master` (owner decision 2026-11-05, see .ai/decisions.md)
- 2026-11-05 Issue #22: §6.2, §12 — wording: on `sensitive` only R2 runs at `deep`; R1 stays at `standard` as in §7.1; no behaviour change (see docs/concepts/roles.md)
- 2026-11-05 Issue #22: §7.1 — Planner tier predicted from the paths the task names; a `sensitive` proposal from a pass below `deep` re-runs the Planner once at `deep`, counted in `maxRunsPerTask` (see docs/concepts/roles.md#planner)
- 2026-11-05 Issue #22: §6.7 — `change.branch` placeholders `{type}`, `{n}`, `{slug}` defined (see docs/project/project-yaml-reference.md#change)
- 2026-11-06 Issue #31: §4.1, §4.4 — stack changed from TypeScript on Node 24 to Go (static binaries, cgo-free SQLite driver); §16 item 6 stays as a historical answer (see docs/research/2026-11-runtime-and-language.md, .ai/decisions.md ADR 2)
- 2026-11-06 Issue #31: §4.4 — runtime model recorded as hybrid: long-lived control plane, disposable per-task execution side; follow-ups #33, #34, #35 (see docs/research/2026-11-runtime-and-language.md, .ai/decisions.md ADR 1)
- 2026-11-06 Issue #32: §4.4 — Go layout `internal/` + `cmd/` and a standard-library boundary test (owner choices, see docs/plans/2026-11-05-m2-offline-core.md OD-15, OD-16)
- 2026-11-06 Issue #32: §12 — Go paths; aligned with the manual-mode profile: migrations, daemon and Publisher globs and the `ciEntrypoints` added (closes #30; see docs/orchestrator/manual-mode.md#ddfs-own-profile-until-ddfprojectyaml-exists)
- 2026-11-10 Issue #45: §2 D2, D9, D10 — reference deployment is the Linux container profile, macOS colima profile second; Telegram deferred to V1.1; isolation by properties (owner decisions of #43, see .ai/decisions.md)
- 2026-11-10 Issue #45: §3, §4.2 — secrets in the read-only `secrets` mount; Sandbox runtime per profile; Notify `notify-cli` in V1, `notify-telegram` in V1.1
- 2026-11-10 Issue #45: §7.2 — container limits fit the container runtime's resources
- 2026-11-10 Issue #45: §8.1 — two runtime profiles; control-plane container with `config`, `secrets`, `data` mounts; rootful or rootless open; weak host and project self-hosted runners
- 2026-11-10 Issue #45: §8.4 — run-container isolation properties, one probe set, per-profile provision; colima firewall as the macOS profile's "no route"; profile-neutral `security`/`runtime` precedence from a runtime instance identifier and a rule fingerprint recorded at apply time
- 2026-11-10 Issue #45: §9 — pause reasons `runtime` and `security` defined by isolation-rule properties; host sleep row profile-neutral
- 2026-11-10 Issue #45: §14, §14.1 — M3 isolation rules; M5 on a small always-on arm64 Linux host, probes in a 1 vCPU, 1–2 GB Linux arm64 VM; probe 6 names the properties and links the single list; `needs-owner` round trip via the CLI
- 2026-11-10 Issue #45: §15, §16 — IPv6 line names the isolation probe; §16 item 5 scoped to the macOS colima profile
- 2026-11-10 Issue #46: §4.1 — scheduler admits runs against host capacity reported by the Sandbox port with an operator override, per-run limits from Issue #34; workspace hands per-run copies to the port as content
- 2026-11-10 Issue #46: §4.2 — Sandbox port operations: labelled run cell, content in, run, files out, kill, list by label, destroy by task key and verify, report capacity; no host path arguments
- 2026-11-10 Issue #46: §4.4 — control-plane image carries `git` (ADR 2 amendment); runtime-model bullet points to the teardown record and recovery
- 2026-11-10 Issue #46: §4.5 — per-task teardown record (destroyed, verified, time), indicative
- 2026-11-10 Issue #46: §7.2 — fixed `maxConcurrentContainers: 2` replaced by host capacity with operator override; `maxConcurrentContainers` an optional cap
- 2026-11-10 Issue #46: §8.3 — per-run copy rule reconciled: never shared, never a host or control-plane bind mount, transport is the adapter's matter
- 2026-11-10 Issue #46: §8.4 — containers labelled with task key and run ID; fixed 3 GB RAM, 2 CPU defaults removed, limits from the sizing rule (Issue #34)
- 2026-11-10 Issue #46: §9 — single recovery rule by label: terminal or unknown task → destroy, verify, record; non-terminal → V1 kill and discard
- 2026-11-10 Issue #47: §1 — the egress item removed from the Out of scope list; per-run egress is specified in §8.4
- 2026-11-10 Issue #47: §4.2 — Agent port signature `run(role, entry, brief, workspace, limits, credentialSource) → (result, patch, usage)` with four failure classes; Forge port takes one or more reviewer identities, the core does not fix their number
- 2026-11-10 Issue #47: §6.7 — `registries` example key; project dependencies come from `image` by default, declared registries join the egress allow-list of Executor, local-gate and `forge-local` CI containers
- 2026-11-10 Issue #47: §7.2 — routing entries carry a required `provider`; `reviewers.r2DifferentProvider` compares only `provider`
- 2026-11-10 Issue #47: §7.3 — split into Port level (signature, inputs, outputs, failure classes `credential`, `rate-limited`, `retryable`, `fatal`, credential source) and CLI-in-container profile (CLI rules, credential delivery, CLI error mapping); no-run-time-installs scoped to the agent CLI and its own packages
- 2026-11-10 Issue #47: §8.4 — per-run egress rule enforced from M3; credentials reach a run only through the credential source, first and later implementations
- 2026-11-10 Issue #47: §15 — credential and egress risks replaced by the credential-source schedule and the per-adapter egress restriction from M3 (owner decisions 3 and 4 of #43, see .ai/decisions.md)
- 2026-11-11 Issue #54: §15 — registries and the routed provider endpoint named as a residual exfiltration channel for the in-container credential, accepted on the dedicated account; no method-level registry enforcement planned (see docs/operator/security-model.md#accepted-risks)
- 2026-11-11 Issue #49: §3, §8.1 — host-side `secrets` and `data` locations owned by `ddf`, directories 0700, secret files 0600, rootful and rootless
- 2026-11-11 Issue #49: §8.3, §9 — daemon clones and run logs in the `data` mount; `~ddf/work`, `~ddf/runs` are macOS colima profile defaults
- 2026-11-11 Issue #50: §14 — M4 row: `notify-telegram` deferred to V1.1, as in D9 and §4.2 (minor from PR #48)
- 2026-11-12 Issue #39: §12 — `cmd/ddfd/**` added to the `sensitive` paths (owner choice, see docs/orchestrator/manual-mode.md#ddfs-own-profile-until-ddfprojectyaml-exists)
- 2026-11-14 Issue #74: §4.1 — run leases dropped from the `store` row (#43 audit P1-3, see .ai/decisions.md)
- 2026-11-14 Issue #74: §4.5 — normative store schema: schema file and version, SQLite settings, SQL rules, tables with keys and columns, derived counters; teardown record is `tasks.teardown_at`; V1 has no run leases (#43 audit P1-3)
- 2026-11-14 Issue #74: §5.2 — priority order runs when capacity frees; Publisher does not publish a hard-stop, forbidden-path or symlink revision; merge-refusal row for a hard stop or path policy on the current head
- 2026-11-14 Issue #74: §6.2 — changed-lines rule; fixed lockfile and agent-instruction-file lists as sync blocks; `sensitive` row names the default hard-stop globs (#43 audit P1-4, see docs/concepts/policy.md#changed-lines)
- 2026-11-14 Issue #74: §6.4 — default hard-stop globs as a sync block; hard-stop flow (needs-owner before publishing, sticky `hit_stop`, publish at `propose` after the owner's answer); projects add categories only (#43 audit P1-4)
- 2026-11-14 Issue #74: §6.5 — a forbidden-path or symlink change is never published automatically; flow after the owner's answer
- 2026-11-14 Issue #74: §6.6 — review signatures: Ed25519 replaced HMAC-SHA256; payload carries `version` and `keyId`; keyId derivation, base64 encoding, fail-closed on unknown version or keyId; key rotation in M5 (#43 audit P1-1)
- 2026-11-14 Issue #74: §9 — re-adoption of live runs lands in M3; host sleep row no longer releases leases
- 2026-11-14 Issue #74: §10.1 — `forge-local` keeps its own storage outside the DDF store; no adapter imports the store (#43 decision 7, audit P1-1)
- 2026-11-14 Issue #74: §12 — `sensitive` paths narrowed to the gate, signatures, forge merge code, patch apply and Publisher, plus paths kept for their milestone; one deep security review at M2 exit (#43 decision 10, audit P1-1; see docs/orchestrator/manual-mode.md#ddfs-own-profile-until-ddfprojectyaml-exists)
- 2026-11-14 Issue #74: §14 — M2 walking skeleton and exit security review; M3 re-adoption, drain on upgrade, internal events beside the tick; M5 store migrations, backup and restore, review-signing key rotation
- 2026-11-15 Issue #76: §4.5 — `questions` gains nullable `head_sha`; payload names the hard-stop entries the answer approves (PR #75 review r1-2)
- 2026-11-15 Issue #76: §5.2 — Publisher checks path policy and risk class on the revision's changed paths; unapproved hard-stop entry, agent directories at any depth, added or changed symlink; hard-stop refusal row asks once per head, new `hit_stop` row (PR #75 review r2-2, r1-2)
- 2026-11-15 Issue #76: §6.2 — changed paths: the one set every path rule and path check matches, taken from the merge base; a deletion matches like an addition (PR #75 review r2-2)
- 2026-11-15 Issue #76: §6.4 — hard-stop entries (path plus blob ID and mode, or deleted); the owner's answer approves the listed entries; published-head refusal asks once per head (PR #75 review r2-2, r1-2)
- 2026-11-15 Issue #76: §6.5 — agent configuration directories are forbidden at any depth; refusal applies to the revision's changed paths (PR #75 review r1-1)
- 2026-11-15 Issue #76: §6.6 — condition 6 covers unapproved hard-stop entries in the head's changed paths (PR #75 review r1-2)
- 2026-11-15 Issue #76: §8.3 — path policy on the changed paths of the applied tree; agent directories follow the forbidden-path flow, `node_modules/` additions keep their outcome (PR #75 review r2-2, r1-1)
- 2026-11-15 Issue #76: §12 — git helper and clean clone `internal/core/workspace/git/**` added to the `sensitive` paths (PR #75 review r2-1)
- 2026-11-17 Issue #110: §4.5, §5.2, §6.3 — finding identity across review rounds by the reviewer-carried `priorId` naming a finding of the same role's prior review; the core compares IDs only; `prior_id` holds it; validity rules and blocking-twice by `priorId` (#43 answer 7, see .ai/decisions.md)
- 2026-11-25 Issue #124: §6.6 — review signatures: `round` in the payload and the gate uses each role's latest round; canonical JSON is restricted RFC 8785; `findingsDigest` over findings sorted by `id`; threat model stated; markers are never evidence. §14.1 — probe 1 names what the gate reads (#43 audit P2-8, see .ai/decisions.md)
- 2026-11-29 Issue #174: §4.5 — `intents` gains operation `rerun-checks`: the one automatic CI rerun of a change head (§5.2) is a forge write with an intent, so a restart neither reruns twice nor skips it
- 2026-11-29 Issue #175: §4.5 — `tasks` payload gains the children plan of a DECOMPOSE, so child creation through create-task intents survives a restart without duplicates (see .ai/decisions.md)
- 2026-12-02 Issue #180: §6.4, §6.5 — a publish-time hard stop or path-policy refusal records an owner question; the answer reruns the Executor with it in the brief (`running`, or `fixing` with a stored change) and the Publisher publishes the rerun revision when all its hard-stop entries are approved (the refused patch is never stored, #146); forbidden paths are never authorized; `hit_stop` stays (see .ai/decisions.md)
- 2026-12-22 Issue #206: §11 — manual mode: one owner approval per task; reviews may run as fresh-context, read-only subagents of the orchestrator as well as in separate sessions (see .ai/decisions.md)
- 2026-12-22 Issue #209: §11, §14 — manual mode takes the general process rules from `syllik/ai-workflow` until M6 and allows at most 2 correction batches; M6 moves those rules into DDF before the archive (see .ai/decisions.md)
- 2026-12-22 Issue #225: §14 — read-only milestone audit after every milestone; findings become Issues only on the owner's OK (#191 decisions 3 and 4, see .ai/decisions.md)
- 2026-12-23 Issue #258: §14 — audit of the whole code base before the first run with a real model; P0 and P1 are fixed before it (owner decision, see docs/orchestrator/manual-mode.md#who-does-what)
- 2026-12-23 Issue #168: §4.5, §5.2, §6.5 — an owner answer runs a reverted task again on a new change with its own branch, once the revert is merged; `runs` payload gains the change number, and batches and CI-fix attempts count per change (see docs/concepts/lifecycle.md#revert)
- 2026-12-23 Issues #169, #243: §5.2, §6.6 — the daemon reviews (R1) and merges its own revert change and leaves every doubtful one to the owner; condition 2 is judged on the position of the revert change; a red merge commit of a daemon-merged revert pauses with `revert-red` and is never reverted; the search for a merged revert starts at the first parent of the revert head (see docs/concepts/lifecycle.md#revert)
- 2026-12-23 Issue #251: §5.2 — a repeated review of a revert never hides another blocking finding, a failed required check is red next to a passed one of the same name, and two limits on watching the merge of a revert are stated (see docs/concepts/lifecycle.md#revert)
- 2026-12-23 Issue #253: §4.2, §4.4, §5.2 — the Forge port reads a task's state and reports a merged change with its merge SHA; a task counts as closed by a human only when that read says so; a revert reported as merged needs no Git search; inside `internal/daemon` only `wire.go` imports adapters (see docs/concepts/lifecycle.md#revert)
- 2026-12-23 Issue #254: §4.2, §5.2, §9 — pending intents are reconciled at start and in every tick, with three ends and 5 minutes before "not applied" or "no proof" counts; the Forge port finds a task by its marker; a human merge while the merge intent is pending counts as DDF's own for normal changes too (see docs/concepts/lifecycle.md#store-and-intents)
- 2026-12-23 Issue #255: §4.5, §5.2, §9 — a forge write has three outcomes: applied, proven not applied, and unknown, which is every unclassified error; an unknown one leaves its intent pending for reconciliation; the merge of a revert with a lost answer is recorded and its CI is watched (see docs/concepts/lifecycle.md#store-and-intents)
- 2026-12-23 Issue #227: §5.2, §6.6 — every check of a required name must pass, by one rule for `ci`, a revert change, a DDF merge commit and the merge gate; an adapter reports only the latest attempt of each check; a change not found on the forge goes to `needs-owner`, a revert change to the owner, once the CI wait of its head is over (see docs/concepts/lifecycle.md#merge-refusals)
- 2026-12-23 Issue #229: §5, §5.1, §9, §14, §14.2 — every documented behaviour without code has a milestone; children of a DECOMPOSE form a chain (see docs/concepts/lifecycle.md)
- 2026-12-23 Issue #136: §5.2, §6.2, §7.1 — a raise of the class counts from R1 and R2 and with every review outcome; a raise to `sensitive` runs R2 again at `deep` before the merge (see docs/concepts/lifecycle.md#review)
- 2026-12-24 Issue #282: §4.2, §4.5, §5.2 — every check result carries the number of its run; a red result counts as the result of the one rerun only when its run is newer (see docs/concepts/lifecycle.md#ci)
- 2026-12-23 Issue #270: §4.5, §5.2, §6.6, §7.2 — the merge gate refuses a head whose class asks for R2 at `deep` when the R2 review that counts was not run at `deep`; a review refusal stores the class of the head with the move to `review` (see docs/concepts/policy.md#merge-gate)
- 2026-12-24 Issue #228: §4.2, §4.5, §5.1, §5.2 — DDF works only from the title and body accepted at intake; an intake mark covers one text; a changed text asks the owner, and the answer never takes the new one (see docs/concepts/lifecycle.md#intake)
- 2026-12-24 Issue #285: §4.2, §4.4, §10.1 — `forge-local` works with `ssh://` remotes through the OpenSSH client of the daemon host, with one key and one pinned known_hosts per project (see docs/adapters/forge-local.md#ssh-credential)
- 2026-12-24 Issue #281: §5.2, §6.5, §8.3 — `.codex/` and `.cursor/` are forbidden paths at any depth too, like `.opencode/` and `.claude/` (see docs/concepts/policy.md#forbidden-paths)
- 2026-12-24 Issue #278: §4.5, §5, §5.2, §6.7, §8.4, §14.2, §15 — wording corrected to what the code does, no rule changed: scope of the task key, limits of a repeated review and of watching the merge of a revert, when a raised class is stored, `revert` as a `{type}`, the runtime instance identifier, what §14.2 leaves out, the host risk (minors of #50)
- 2026-12-24 Issue #280: §4.5 — the `intents` row states that an intent never holds a token, a key or a URL with a credential, and that its outcome holds the error class, never the error text
- 2026-12-24 Issue #286: §14, §14.1, §15 — order of projects: a project with private code comes last and under conditions; the accepted risks name what remains for source code (see docs/operator/security-model.md#before-a-private-project)
