# Task lifecycle

Purpose: the operational rules for how a DDF task moves from intake to merge, with every bound and every gate refusal.

Status: normative

Rationale and full design: [spec §5](../specs/2026-11-03-ddf-v1-design.md#5-task-lifecycle). Policy referenced here lives in [policy.md](policy.md); roles in [roles.md](roles.md). A rule marked (not built: M3) or (not built: M4) has no code yet; [spec §14.2](../specs/2026-11-03-ddf-v1-design.md#142-documented-behaviour-without-code) says what happens until then. Telegram comes with V1.1.

## Conveyor

```text
inbox → planning → ready → running → publishing → ci → review → merge → done
                     ↑                              ↑            │
                  waiting                           └─ fixing ←──┘
flags (off the conveyor): needs-owner, hold, failed; global: paused (reasons: owner, credential, revert-red, runtime, security; §9)
```

The store is canonical; forge labels are only a projection ([spec §10.2](../specs/2026-11-03-ddf-v1-design.md#102-forge-github)).

## Intake

1. **Request** (`ddf ask`, or a forge task from the "DDF request" form): the [Planner](roles.md#planner) decomposes it into child tasks.
   - More children than `planning.maxAutoChildren` (default 3) → `needs-owner` with the plan.
   - Otherwise children go to `ready`, each one dependent on the one before it in the plan (not built: M3). The request closes when all children close (not built: M4).
2. **Existing task** marked for DDF (GitHub: label `ddf` or comment `/ddf`) → `planning`.
3. Intake is accepted only from allow-listed actors: the daemon reads who applied the label or wrote the command (GitHub: timeline events) and accepts it only if that login is in the operator allow-list, or is the `worker` App creating a child or follow-up task. The mark must cover the text as read: no edit of title or body after it by anyone but the actor who set it. Otherwise the task is not taken and only a log line is written, until an allow-listed human marks it again.
4. Issue forms never auto-apply `ddf`. The "DDF request" form applies `ddf:request`, which is inert until an allow-listed actor adds `ddf`.
5. Tasks with `deferred*`, `needs-owner` or `hold` are never picked. Forge labels are not read for this yet (not built: M4); the flags in the store count.
6. **Accepted text:** the title and body read at intake are stored with the task and never replaced; every brief uses them (for a child: the text DDF sent to the forge). Before each step of a task without flags and without a pending intent the daemon compares them with the forge; in `merge` it first records a merge that landed, and `done` is not checked. Any other byte, by any editor, gives `needs-owner` and one [`task-text` question](#owner-answers) per new text, with the changed parts and a digest but no task text. The state and `hit_stop` stay, no agent runs and nothing is written to the forge. A run in flight ends normally.

Rationale: [spec §5.1](../specs/2026-11-03-ddf-v1-design.md#51-intake).

## States

Rationale for every rule below: [spec §5.2](../specs/2026-11-03-ddf-v1-design.md#52-states-and-transitions).

### planning

The [Planner](roles.md#planner) returns one verdict:

| Verdict | Next |
|---|---|
| `READY` (spec, acceptance criteria, risk class proposal, zones, dependencies) | `ready` |
| `DECOMPOSE` | children created (see [Intake](#intake)) |
| `ASK` | `needs-owner` |
| `REJECT` | `needs-owner` with reason |

- Ambiguous spec but clear product intent → the Planner proposes an `AGENT-DEFAULT` decision; the Executor writes it into the project's decision log as part of the change, so it is reviewed.
- Owner-written tasks may be in any language; the Planner writes the spec in English.

### ready and waiting

- A `ready` task whose dependencies are open (not built: M3), or whose zones are held, is `waiting`.
- A zone is held from `running` until the holding task is merged or leaves the conveyor.
- Two tasks overlapping in files outside any declared zone: the second is synced with the base (see [sync](#sync-with-base)) after the first merges.

**Priority order** when capacity frees:

1. tasks already in `fixing` or `merge`, and a task in `running` that needs another run;
2. `ci` / `review` work;
3. `ready` tasks by priority (forge label `priority:high|normal|low`, default normal) (not built: M4);
4. then by satisfied dependencies (not built: M3);
5. then oldest first;
6. follow-ups last (not built: M4).

### running

The [Executor](roles.md#executor) runs in a container on a workspace copy, may use subagents, runs the profile's verify inside the container, and exports a patch ([identity.md](identity.md#workspaces-and-publication)).

| Verdict | Next |
|---|---|
| `COMPLETE` | `publishing` |
| `BLOCKED` | `needs-owner` |

### publishing

The [Publisher](roles.md#publisher) (trusted code):

1. applies the patch to a clean clone;
2. checks path policy and risk class ([policy.md](policy.md));
3. runs the local gate in a fresh container;
4. makes one commit and one push per revision (no force-push, rebase or amend);
5. opens or updates the change.

<a id="revision"></a>A **revision** is the initial execution or one correction batch, as published by the Publisher (one commit and one push, with CI-fix pushes made within it counted inside it, so "CI-fix attempts per revision" in [Bounds](#bounds) is bounded per revision, not per head).

The Publisher writes the change body and squash message from a template; agent text appears only in a sanitized section (closing keywords, `[skip ci]`-style directives and mentions stripped); `Closes <task>` is added by DDF only for the task itself. Local gate failure → back to the Executor as a correction batch.

- **Redaction before publication.** Before every forge write and every notification send, all agent-originated text (review projection comments, change body, commit message, patch content, Telegram messages) is redacted by secret patterns and by the exact values of the secrets loaded into that run's container. A patch containing a loaded secret value is refused: hard stop `secrets` ([policy.md](policy.md#hard-stops)), failed run.
- **Hard stops and forbidden paths.** The Publisher checks the revision's [changed paths](policy.md#changed-paths); a deletion counts. A revision with an unapproved [hard-stop entry](policy.md#hard-stops) is not published: `needs-owner` before publishing, `hit_stop` set; the owner's answer approves exactly the listed entries and the Executor reruns with the answer in its brief (the refused patch is never stored); the Publisher publishes the rerun revision when all its hard-stop entries are approved, without a new question, and the task continues at `propose`; any other entry is refused again with a new question. A revision touching a forbidden path (a `.opencode/`, `.claude/`, `.codex/` or `.cursor/` path at any depth included) or holding an added or changed symlink is never published automatically: `needs-owner`, `hit_stop` set, and after the answer the task returns to `running` (or `fixing` with a change that is not merged) with the answer in the Executor brief; the answer never authorizes the forbidden path, so a revision that still touches one is refused again with a new question. `hit_stop` is sticky ([policy.md](policy.md#hard-stops), [policy.md](policy.md#forbidden-paths)).
- The Publisher refuses a patch that adds any `node_modules/` path unless the project profile allows it: failed run, with the reason in the journal.
- A changed path under `.opencode/`, `.claude/`, `.codex/` or `.cursor/`, at any depth, is a [forbidden path](policy.md#forbidden-paths): the revision is not published, the task goes to `needs-owner` and `hit_stop` is set. Why one outcome: the forbidden-path flow is the stricter one; the owner sees every attempt and sticky `hit_stop` keeps the change at `propose`, while a discarded run would be retried without the owner.
- **Restart in publishing.** A task left in `publishing` by a restart has lost its patch, which is never stored. The interrupted revision's forge writes are the task's intents created since its latest Executor run started. If every one of them was proven not applied by [reconciliation](#store-and-intents) or was dry-run, the task returns to `running` (no change, or only merged ones) or `fixing` (a change that is not merged exists) and the Executor reruns within the [run budget](#bounds). Otherwise, or with no Executor run, `needs-owner`; never a blind retry. The open change of a succeeded open-change intent of that revision is stored first. When a task returned to `fixing` has no failed check, no blocking finding and no conflict with the base, for example because the lost batch answered a local gate failure, it gets `needs-owner` (`fixing with nothing to fix`).

Rationale: [spec §8.3](../specs/2026-11-03-ddf-v1-design.md#83-workspaces-and-publication), [spec §8.4](../specs/2026-11-03-ddf-v1-design.md#84-containers).

### ci

- Required checks ([policy.md](policy.md#merge-gate) condition 5) run on the current head. For `forge-local` the daemon runs verify in a fresh container as CI. Every check of a required name must pass: a failed one next to a passed one is red, one that has not completed next to a passed one is pending. One rule serves `ci`, a revert change, a DDF merge commit and the merge gate. A forge adapter reports only the latest attempt of each check, so two checks of one name are two different checks. Every result names the number of its run; a later run of the same check has a greater number.
- One automatic rerun per head. DDF stores the number of the run it reran, with the rerun. A failed result counts as the result of the rerun only when it comes from a newer run. An older one means wait, never a CI fix, a revert or a pause: for a head up to the CI wait ([Bounds](#bounds)), for a merge commit up to the end of its 24 h window. When the forge proved that it started no rerun of a head, the red result counts at once. A pass from a newer run is recorded as a flake. A test flaking in two changes → `needs-owner` quarantine proposal (never an auto-executed task) (not built: M4).
- CI failure → Executor CI-fix attempt (bounded, see [Bounds](#bounds)).

### review

- The reviewer set comes from the risk class ([policy.md](policy.md#risk-classes)). A `raiseRisk` above the current class, by any reviewer, is stored at once with whatever outcome the review has; the set of the raised class then reviews the head again (after a blocking finding, the next head), and an earlier result of R2 below `deep` stays as history. Any other raise is ignored. When the review step stops before it has routed the results (a reviewer run that ends in `needs-owner` or an error, or invalid results), the class rises only at the start of the next review step, from the stored reviews.
- Reviewers run in parallel (not built: M4) on the same head, each in a fresh container, read-only, with no repository-controlled agent configuration and no executor transcript.
- Any hard-stop checklist item `unassessed` means the review inputs were incomplete: that reviewer is rerun once with complete inputs (this counts as its invalid-result retry, see [Bounds](#bounds)), then `needs-owner`. It never causes a correction batch, and the input-gap `P1` that accompanies it is not routed to `fixing`. A clear repeat never hides another blocking finding of a stored review of a [revert](#revert). For a normal change it still can, because the second result replaces the first one as a whole, until Task 28b of the [M3 plan](../plans/2026-12-22-m3-real-execution.md). An invalid result is not stored, so its findings are lost when the reviewer runs again, for a revert too.
- Blocking findings ([policy.md](policy.md#findings)) → `fixing`.
- P2 → one follow-up task per change (`ddf:followup`, auto-picked at lowest priority, risk class at least the parent's); until M4 the finding is only stored (not built: M4).
- P3 → appended to the project's standing minors task, never executed (not built: M4).
- Findings on a follow-up task never become further follow-ups: they go to minors (not built: M4).

### fixing

- One correction batch = one Executor run addressing all blocking findings, then CI, then a full re-review of the new head with prior findings.
- The Executor may answer a finding "won't fix + reason".
- Finding identity: a reviewer's prior review is the latest valid review of its role on an earlier head of the same change; the re-reviewer gets its findings, ids included, and the `wontFix` list as untrusted data (none on a first review or for R2 added later). A finding that still holds carries `priorId`, the prior finding's `id` copied exactly (severity, category and location judged anew); a fixed one is not reported; a new one has no `priorId`. The core compares IDs only, never content.
- Within one result, finding ids and `priorId`s are unique, and every `priorId` names a finding of that prior review; otherwise the result is invalid (one retry, then `needs-owner`, see [Bounds](#bounds)). A blocking finding whose `priorId` names a finding blocking in the prior review → `needs-owner`; no transitive chains.

### sync with base

- Behind and clean → the daemon merges the base into the branch (a daemon-authored merge commit).
- Conflict → an Executor sync batch, then full re-review.
- **Workflow files in the base:** before any sync or publish that brings base changes into the branch (the daemon's clean merge, or the push of an Executor sync batch in the conflict case), the daemon checks deterministically whether the base changed CI configuration since the merge base (GitHub: `git diff --name-only <merge-base> <base> -- .github/workflows`; other forges: their CI config paths). If it did, the `worker` App may not write them (GitHub: no `workflows` permission, [identity.md](identity.md#github-apps)), so no forge call is made: → `needs-owner` with the reason "base changed workflow files; update the branch manually", and the sync batch is not consumed.
- A forge refusal of the same kind (GitHub: 403 "… without `workflows` permission") is only a fallback signal and maps to the same outcome.
- A branch update made by a human is not a daemon-created base merge, so the new head goes through full re-review ([policy.md](policy.md#merge-gate) condition 4).

### merge

`evaluateMerge` ([policy.md](policy.md#merge-gate)) passes → squash merge pinned to the reviewed head SHA → DDF closes the task. Refusals: see [Merge refusals](#merge-refusals).

### revert

- If the integration branch's CI is red on the DDF merge commit itself (after one rerun; a crash, a lost answer or a failed store write can cause a second one, and the guard is (not built: M4)), DDF opens a revert change of risk class `revert` and reopens the task.
- A second DDF-attributed red within 24 h, across the project → global pause (reason `revert-red`, set once per merge commit, lifted only by `ddf resume` or `/resume`) and Telegram alert.
- Red caused by a human merge is not attributed to DDF. The merge of a revert has one exception, described below.
- The daemon drives the open revert change itself while the reverted task waits in `ready` with exactly the flag `needs-owner`: checks with one rerun per head, one R1 review with the hard-stop checklist, the [merge gate](policy.md#merge-gate), the pinned merge. The task does not move, its flag stays, and the forge task stays open. The transitions of [Merge refusals](#merge-refusals) do not apply to it.
- Every step first checks that the change is an exact revert of the merge commit: its patch-id is that of the reverse diff. If the base moved, the daemon may merge it in cleanly, at most twice per revert change. No Executor ever works on a revert.
- The step does not run in dry-run, during a [global pause](#global-pause) or while the task has a pending intent. A pause has no exception for a revert, `revert-red` included: a human merges the revert or resumes. With effective autonomy `propose` or `hit_stop` set, the merge waits for a human.
- In every case of doubt DDF **leaves the revert to the owner**: it stores the event `revert-left-to-owner` with the revert head, asks no new question and never acts on that change again. A human merges or closes it. The cases:
  - checks red after the rerun ([ci](#ci)), or no result within the CI wait ([Bounds](#bounds)), or the forge does not return the change and that wait is over;
  - R1 gives anything but a clean APPROVE: a blocking finding, a raised risk, a failed or lost run, a second `unassessed`, an exhausted run budget (P2 and P3 do not block). The reviewer runs again for an `unassessed` item only when the review has at most one blocking finding and that one can be the input gap: category `correctness` or `acceptance`, no security level. Otherwise the revert is left to the owner at once. A real finding reported as that single finding cannot be told from the gap, so the reviewer then runs once more;
  - the change is not an exact revert, is a draft, has a moved head, or already landed while the forge says that it is open, or git runs out of memory on it or on a commit it is compared with;
  - a base merge has a conflict, workflow files or a changed patch-id, or a third one is needed;
  - the forge refused a merge or base merge. One with an unknown outcome is [reconciled](#store-and-intents) first and may be made again once it is proven not applied;
  - the gate refuses the review, or finds a hard stop or path policy. A hard stop or path policy also sets `hit_stop`; owner approvals of hard-stop entries of the reverted task do not count for its revert.
- If CI is red on the merge commit of a revert that DDF itself merged, within 24 h of that merge and after one rerun, that is the second DDF-attributed red: global pause `revert-red` and alert, once per merge commit. DDF never reverts a revert, and it does not watch a revert merged by a human.
  - A merge by DDF whose answer was lost is [recorded from the forge's merged state](#store-and-intents), and its CI is watched like that of any other.
  - One limit: a human merge of the same head while DDF's merge intent is pending counts as DDF's own, because it does not show who made it. This holds for a normal change too. The effect is at most one rerun and one revert change, which still needs R1 and the merge gate, or the `revert-red` pause; a revert is never reverted. Another limit: a task that is not in `done`, has `needs-owner` or has a pending intent is logged and skipped while its stored changes are inconsistent, so the merge of its revert is not watched until the rows are repaired.
- The reverted task waits in `ready` with `needs-owner`, and the daemon asks one [owner question](#owner-answers) of category `reverted`. An answer starts the re-run only once the revert change is merged; one given earlier is taken on the first tick that sees the merge.
- The revert counts as merged when its stored change has a merge SHA, or when one of two proofs holds; the commit it names is then stored as its merge SHA:
  - the forge reports the change with the stored head as merged, with a merge SHA that is on the integration branch;
  - the forge no longer reports it open, and a first-parent commit of the integration branch after the first parent of the stored revert head has the revert's patch-id.
- A revert closed without a merge starts no re-run: the task keeps waiting with `needs-owner`.
- The re-run keeps the spec and acceptance, has no new Planner run, and publishes a new change on its own branch. Change 1 uses `ddf/task-<first 12 hex of the task key>`; change n >= 2 adds the suffix `-<n>`, where n is 1 plus the task's stored merged changes of kind `change`. If that change is reverted too, the same rules apply to the next one.
- A revert that DDF could not open or record leaves the task in `done` with `needs-owner`; no question is asked and an answer does nothing.

### owner answers

- Accepted only from allow-listed humans (forge comments) or the configured Telegram user ID.
- An answer resumes a task from `needs-owner` but never authorizes an autonomous merge of a hard-stop or path-policy change ([policy.md](policy.md#hard-stops)).
- An answer to a publish-time hard-stop or path-policy question returns the task to `running`, or `fixing` when it has a change that is not merged, and every later Executor brief carries it (`ownerAnswers`). It never authorizes a forbidden path or symlink. A secrets stop asks no question.
- An answer to a `reverted` question clears `needs-owner` and the task stays in `ready`, from where it runs again ([revert](#revert)). It is not taken while the task has a pending intent. Every later Executor brief carries it too; it approves no hard-stop entry and no path. An answer to a `task-text` question ([intake](#intake)) also waits for a pending intent; it clears `needs-owner`, keeps the state and always continues with the accepted text. It goes into no brief and approves nothing. A further text is asked about again; to use a new text the owner closes the task and creates a new one.

## Merge refusals

Gate refusals map to transitions ([spec §5.2](../specs/2026-11-03-ddf-v1-design.md#52-states-and-transitions)):

| Refusal | Next |
|---|---|
| behind base | sync |
| checks missing/pending/red | `ci` |
| review missing/stale/not approved, or R2 below `deep` where the class of the head asks for it | `review`, with the class of the head stored in the same write |
| hard stop or path policy on the current head (§6.6 condition 6, for example a commit DDF did not publish) | `needs-owner` once per head (a head already asked about takes the `hit_stop` row), `hit_stop` set; the change stays at `propose` (§6.4) |
| `hit_stop` set (§6.6 condition 2) and no other row applies, including the owner-answered revision and a head already asked about | stay, no new `needs-owner`: the change waits at `propose` for a human to merge or close it (§6.4) |
| flag or global pause | stay |
| change converted to draft or closed by a human | `hold`, notify |
| task closed by a human | leaves the conveyor (`hold`, no forge write); open change left for the human. Proven by reading the task's state (`closed` or `missing`), not by its absence from the candidate list: a task that is open but not listed stays on the conveyor and gets no step in that tick, and a read error ends the tick |
| mergeable state unknown, forge read error | stay, backoff: the next tick tries again; growing waits (not built: M4). Exception: git out of memory on the change is `needs-owner` at once, because it would fail again |
| change not found on the forge | stay, then `needs-owner` once the CI wait of its head is over; the same in `ci`, `review` and `fixing`. An adapter answers not found only after a complete read, otherwise with an error: after the wait, one wrong answer flags a healthy task |
| head moved during merge | `ci` for the new head |

## Global pause

**Global pause** is a set of reasons: `owner` (`ddf pause`, `/pause`), `credential`, `revert-red` (§5.2 Revert), `runtime`, `security`. The daemon is paused while the set is non-empty. Automatic lift clears only `runtime`; every other reason is cleared only by `ddf resume` or `/resume`.

| Reason | Set by | Lifted |
|---|---|---|
| `owner` | `ddf pause`, Telegram `/pause` | `ddf resume` / `/resume` |
| `credential` | agent authentication failure ([routing.md](routing.md#agent-adapter-contract)) | `ddf resume` / `/resume` |
| `revert-red` | second DDF-attributed red within 24 h ([revert](#revert)) | `ddf resume` / `/resume` |
| `runtime` | container runtime unavailable: the daemon's own runtime restart failed, or isolation rules absent or unverifiable after one re-apply following an observed runtime restart or a probe failure | automatically, with a notification, once health check, isolation-rule check and probes pass again |
| `security` | isolation rules absent or changed while no runtime restart was observed (same runtime instance identifier), even when a re-apply would succeed ([spec §8.4](../specs/2026-11-03-ddf-v1-design.md#84-containers)) | `ddf resume` / `/resume` |

Rationale: [spec §9](../specs/2026-11-03-ddf-v1-design.md#9-notifications-failures-and-recovery), [spec §8.4](../specs/2026-11-03-ddf-v1-design.md#84-containers).

## Store and intents

- **Store:** the canonical state (SQLite), with an append-only event journal. Tables, columns, payloads, SQLite settings and SQL rules: [spec §4.5](../specs/2026-11-03-ddf-v1-design.md#45-store-and-intents). Every store row that belongs to a task and every review signature is scoped by the task key, a digest of `{forge, repository, source kind, source id}`. Global rows, such as global events, pause reasons and cooling entries, have no task key.
- **Teardown record:** the column `tasks.teardown_at`, set only when the task's execution cell was destroyed and verified (nothing labelled with the task key remains). An unverifiable teardown is a reported failure (journal and notification), never silent.
- **Intent:** every forge write (create task, push, open/update change, post review, update branch, merge, revert, close/reopen task) writes an intent before the call and its outcome after. A live write has three outcomes: **applied** (no error), **not applied** (an error that the adapter marks as proven: nothing reached the forge or the remote) and **unknown** (every other error, a timeout, a cancelled call and an unclassified error included). A write that is not applied resolves its intent as failed; an unknown one leaves it pending. Every forge object DDF creates carries a hidden task-key marker (`ddf:task-key=<key>`). Model runs are not intents.
- **Recovery:** on start the daemon takes the instance lock and lists execution resources by label (task key, run ID). Resources whose task is terminal or unknown to the store are destroyed and verified, and the teardown is recorded. Resources of a non-terminal task are, in V1, killed and their run discarded (retried within the run budget); the decision is per task key and run ID from the labels, so re-adopting live runs later changes only this branch. The daemon then reconciles the pending intents.
- **Reconciliation:** at start and as the first work of every tick, also during a [global pause](#global-pause) and for flagged tasks, the daemon reconciles every pending intent. An intent stays pending after a crash, after a store error while its outcome was stored, or after a write with an unknown outcome. Reconciliation reads the forge and Git and writes only the store; it never repeats a forge write. While an intent is pending, its task takes no step. A read error ends the tick. Each intent has one of three ends:
  - **applied:** counts at once. The effect is stored first, then the intent is resolved as succeeded;
  - **not applied:** counts only from 5 minutes after the intent was created, because a forge may apply a call late. A restart does not start this time again. The intent is resolved as failed, and the task may do the write again under a new intent, after the gate or the step has judged again, except a revert. A dry-run intent counts as not applied at once;
  - **neither:** the intent stays pending; from 5 minutes on the task gets `needs-owner`. The intent is still read in every tick, so a later proof resolves it, but the flag stays.

| Write | Applied | Not applied | Neither |
|---|---|---|---|
| create task | the forge has a task that DDF created with the marker | no such task | - |
| push | the branch is at the new SHA | it is at the old SHA, or absent when none was expected | any other SHA |
| open change | the change is open at the intent's head; it is adopted | no change, or only one that is not open on another branch | the rest |
| update change | the change has the new head or body | it has the old one | the rest |
| post review | - | - | failed as `unproven` at once; the signed review in the store counts |
| rerun checks | a newer run of a check that was rerun is reported | - | no newer run after 5 minutes: failed as `unproven`; it counts as the one rerun of the head, and the old red result still means wait ([ci](#ci)) |
| update branch | the open change's new head is exactly the clean merge of the integration branch into the old head | the change is open at the old head, and so is its branch | the rest |
| merge | the forge reports the change merged at the intent's head, with a merge SHA on the integration branch | the change is at that head and not merged, and no commit with its patch-id is on the integration branch | the rest |
| revert | an open change, not stored yet, is the exact reverse of the merge commit; it is stored | no such change. The task gets `needs-owner`: one revert write per merge commit. A revert branch without a change record may still be on the remote; the owner reason says so | the rest |
| close task | closed | open | task missing: failed as `unproven`, no flag |
| reopen task | open | closed | task missing |

- **Adoption:** an update-branch merge found this way becomes the stored head without a base-merge record, because the forge does not prove who made it: a normal change gets checks and a full re-review, a revert change is left to the owner. When a crash or store error comes between a resolved intent and the store write of its effect, the daemon takes the effect of a merge or base merge, and after a crash also an opened change, from the succeeded intent and does not write again. A base merge then keeps its base-merge record, because the SHA is the forge's own answer. A child task, a revert change and a reopened task are not written twice either. An opened revert change whose commit cannot be read is read again on the next tick. When its intent has succeeded, this goes on until the 24 h window of the merge commit ends; then the task gets `needs-owner`. While its intent is still pending, the task gets `needs-owner` from 5 minutes after the intent was created, as for every intent without proof.
- **Limits:**
  - Every error while a revision is published sets `needs-owner` (`publish failed`), because the patch is not stored (#146). Reconciliation then resolves a pending intent and adopts an opened change, but the flag stays.
  - After `needs-owner` for a merge without proof, a later proof stores the merge SHA, but the CI of that commit is watched only once the owner brings the task to `done`. A store error between a resolved open-change intent and the record of the change leaves the task with `needs-owner` (`publish failed`) and no stored change.
  - A merge that landed while the forge still reports the change as open is not taken as merged: its merge commit is not watched and the task gets `needs-owner`. For the merge of a revert the task has that flag already, so only the log names the held intent.
  - A merge commit without any check result is neither rerun nor reverted, and nobody is told. `forge-local` starts the check before it reports the merge, so this can happen only on a forge whose own CI starts none; the adapter for such a forge has to close this gap. The same holds for a merge commit whose rerun gives no newer result within the 24 h window.

V1 has no run leases: the instance lock and recovery by label cover restarts ([spec §4.5](../specs/2026-11-03-ddf-v1-design.md#45-store-and-intents)). Rationale: [spec §4.5](../specs/2026-11-03-ddf-v1-design.md#45-store-and-intents), [spec §9](../specs/2026-11-03-ddf-v1-design.md#9-notifications-failures-and-recovery), [spec §4.1](../specs/2026-11-03-ddf-v1-design.md#41-core-no-network-no-forge-no-provider).

## Bounds

Rationale: [spec §5.3](../specs/2026-11-03-ddf-v1-design.md#53-bounds).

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

A task run again after a [revert](#revert) has more than one change. Correction batches, sync batches and CI-fix attempts count only the runs of the current change; `maxRunsPerTask` counts the runs of all its changes.

Exceeding any bound → `needs-owner`.

A model run interrupted by a daemon restart is discarded and retried within the task's run budget; forge writes are reconciled by intent, never blindly retried ([spec §4.5](../specs/2026-11-03-ddf-v1-design.md#45-store-and-intents), [spec §9](../specs/2026-11-03-ddf-v1-design.md#9-notifications-failures-and-recovery)).
