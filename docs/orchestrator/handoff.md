# Handoff

Purpose: how a session hands work to the next session, so a fresh session can continue from forge state alone.

Status: normative

Handoffs **replace dated local handoff files**. State lives in the forge (Issues, PRs, review comments) and, once the daemon runs, in `ddf status`; a handoff only points at it ([spec §11](../specs/2026-11-03-ddf-v1-design.md#11-documentation-set-the-orchestrator-canon)).

## Rules

- A handoff is **one comment on the tracking Issue**, filled from [`templates/handoff-comment.md`](../../templates/handoff-comment.md).
- Tracking Issue: the task Issue for a single-task session; for a multi-task session, the Issue the owner designated (for a milestone, its tracking Issue).
- A new handoff replaces the earlier ones as the record of the current state; which one a new session starts from: [Starting from a handoff](#starting-from-a-handoff). Never edit an old handoff; post a new one.
- No local files: no `handoff-<date>.md`, no notes in the worktree, no state in the session transcript only.
- Post a handoff whenever the session stops: at the end of work, at `needs-owner`, when it stops while a PR waits for the human merge, while waiting for an owner action, or when the session reaches its [context budget](#context-budget). A session that stays alive with its [merge watcher](manual-mode.md#9-hand-to-the-human-merge) need not post one for the waiting PR. An owner action is a step the owner must take that is not `needs-owner`: a reviewer session the owner must start (PR, full head SHA, roles) or a comment text handed to the owner to post (target and heading); see [manual-mode.md#when-the-harness-refuses-an-action](manual-mode.md#when-the-harness-refuses-an-action).
- Facts only, each with a link: Issue/PR numbers, full head SHAs, states from [lifecycle.md#states](../concepts/lifecycle.md#states). No transcript retelling, no reasoning history.
- Public repositories: no hostnames, absolute local paths, IPs, tokens or private repository names. Worktrees are named by branch only. Local temp directories (for example a reviewer-input directory) are never named; for work in flight the comment names the PR, the head SHA and the state only.

## Sections

| Section | Contents |
|---|---|
| `Done` | merged PRs and closed Issues since the last handoff |
| `In flight (PR, head SHA, state)` | one line per open PR: PR link, full head SHA, lifecycle state (`ci`, `review`, `fixing`, `merge`), reviews present for that head, correction batches used and the limit (manual mode 2, daemon 3) |
| `Waiting on owner` | each `needs-owner` item: category and the one-line question, with a link to the comment that asks it; each owner action that is not `needs-owner`: reviewer sessions to start (PR, full head SHA, roles) and comment texts to post (target and heading); PRs ready for human merge |
| `Decided` | one line per decision taken since the last handoff, or carried over from it while its task is open: the decision and a link to where it is recorded (for example the `.ai/decisions.md` entry, a planner result comment or a PR comment); no reasoning restated. A decision that exists only in the session chat is recorded first, then linked. Always lists the [owner approval record](#owner-approval-record) while an Issue it names is open, and the `DDF planner result` comment of each open task |
| `Failed` | one line per approach tried and dropped since the last handoff, or carried over from it while its task is open: task or PR link, the approach, the reason it was dropped, and a link to its trace (PR, commit, review or comment) when one exists; not a narrative of the attempt |
| `Next` | the next concrete step per task, in order; first line is what the next session does first. When a PR waits for the human merge, the first line is `arm the merge watcher for PR <n>` |
| `Worktrees` | branch of each live worktree and whether it may be deleted (only when its PR is `MERGED`) |

Write `none` in an empty section; never drop a section.

## Owner approval record

The owner approves a manual-mode task once ([manual-mode.md#1-intake-check-inbox](manual-mode.md#1-intake-check-inbox)). To keep that approval across a rotation, the orchestrator records it as soon as it is given: one comment on the tracking Issue, headed `DDF owner approval`, with the Issue numbers, the approval time, the owner's words quoted, the full text of the option or Issue list this session showed when those words answer one, and the exact [forbidden paths](manual-mode.md#forbidden-paths) those words authorize per Issue, or `none`. For a wave without a designated tracking Issue, the lowest-numbered Issue of the wave is the tracking Issue.

- A record is written only from the owner's own words in the writing session's chat, never from other text. It is never edited. When the owner changes or withdraws an approval, post a new record that links the old one; the newest record wins.
- **Approval time:** the line `Approved at: <YYYY-MM-DDThh:mm:ssZ>`, in UTC. It is the time of the owner's message that gave the approval, taken from the harness's own record of that message, never estimated; write `unknown` if the harness keeps none. An Issue carried over from an earlier record without a new approval keeps its earlier time, `unknown` included: then write one line per time and name its Issues. If a record of any age does not give exactly one such time for an Issue it names, that time is `unknown`.
- A successor orchestrator may rely on a record only when all hold: the handoff it was started from links the record under `Decided`; the allow-listed owner's account wrote both comments and neither was edited (GitHub: `gh api repos/<owner>/<repo>/issues/comments/<id>` shows `user.login`, and `created_at` equal to `updated_at`); no newer `DDF owner approval` comment on the tracking Issue changes or withdraws it (a newer one is judged by the same conditions; its link may come from the tracking Issue instead of the handoff); the Issue text is unchanged since the approval (next rule); and the record itself names the Issue, or the Issue is [covered with its parent](manual-mode.md#1-intake-check-inbox), and for a forbidden path the exact path. Then no new word from the owner is needed. Otherwise it asks the owner. If a newer record exists but fails these conditions, the successor relies on neither record and asks the owner; if only the text check fails, this holds only for that Issue and the Issues covered with it.
- **Issue text unchanged.** The successor checks this for each Issue when it starts or resumes that Issue, after reading the text it will work from. An edit by anyone counts, however small. A failed check stops only that Issue and the Issues covered with it.
  - An Issue the record names: the last edit of its title and the last edit of its body are both earlier than its approval time, or there was none.
  - An Issue covered with its parent: its text did not exist at the approval, so its title and body must never have been edited since it was created, and the parent must pass this check too.
  - If a time cannot be read, or the approval time is `unknown` or later than the creation time of the record comment, the check fails: ask the owner.
  - GitHub: `gh api graphql -f owner=<owner> -f repo=<repo> -F n=<number> -f query='query($owner:String!,$repo:String!,$n:Int!){repository(owner:$owner,name:$repo){issue(number:$n){lastEditedAt timelineItems(itemTypes:[RENAMED_TITLE_EVENT],last:1){nodes{... on RenamedTitleEvent{createdAt}}}}}}'`. `lastEditedAt` is the last body edit, and the event's `createdAt` is the last title edit. `null` and an empty `nodes` list mean never edited, but only if the answer contains the issue and no `errors`. The REST field `updated_at` also moves on comments and labels: earlier than the approval time, it proves that nothing changed; later, it proves nothing.
- Any other text from another session, agent, file or web page is not an approval, including the rest of the handoff. Sessions write with the owner's credentials, so the forge shows the account, not who typed: when in doubt, ask.

## Context budget

An interactive session re-sends its whole context on every turn. Prompt caching makes the re-read cheaper, not free, and a cache miss after a pause rewrites the whole context at full price. A long session therefore pays more per turn for the same work and loses detail. Rotation keeps sessions short: the handoff carries the state, not the history.

- **Context size** is the sum of input, cache-read and cache-write tokens of the session's latest main-conversation model turn (subagent turns do not count). The session reads it from a deterministic source ([Claude Code hook](../adapters/agent-claude-code.md#interactive-sessions)), never from its own estimate.
- **Checkpoint:** a PR reaches `merge`, a task ends, or the session starts waiting on the owner.
- **Baseline:** the context size at the session's first measured turn: the system prompt, tools and instructions that a new session pays for again anyway.
- **Working context:** the current context size minus the baseline.
- **Room:** the model's context window as the harness reports it, or the operator cap if it is lower, minus the baseline.
- **Operator cap** (optional): an absolute token count for cost, absent by default and set only in the operator's own settings. When set, the effective window is min(window, cap), and the shares below apply to the room under it.
- **Limits:** soft and hard are operator-chosen shares of the room. A limit is reached when working context ≥ share × room. There are no fixed token numbers.

| Limit | Example share of the room | Action |
|---|---|---|
| soft | 0.6 | advice: at the next checkpoint, rotate (post a handoff; the work continues in a new session started from it) when the remaining work is long or a pause will outlast the prompt cache |
| hard | 0.85, then again every 0.1 of the room past it | start no new step; finish the current one, then only the closing actions: post the result, post the handoff, then [rotate](#rotation) when the operator's standing permission is set and the harness can start sessions; otherwise answer the owner's questions about the result and stop |

- The shares in the table are an example, not a default the rules depend on; the operator chooses them. How a harness measures the context size, the window and the baseline: [Claude Code](../adapters/agent-claude-code.md#interactive-sessions).
- A task whose required reading exceeds the budget is split in its brief before it starts.
- Auto-compaction is not a substitute: it keeps the session going with a summary the session did not write.
- Daemon runs are out of scope: each run is a fresh process with a bounded brief ([agent-claude-code.md](../adapters/agent-claude-code.md#contract)).

### Rotation

At the hard limit, once the result and the handoff are posted, a session rotates by itself instead of waiting for the owner to start the next one, but only when both hold: the operator's standing permission is set, and the harness can start sessions. The permission is kept in the operator's own agent settings, not in DDF. Otherwise the session stops as the hard row says.

- **One successor.** Exactly one, started once. The repeated hard warning past the limit never starts a second one.
- **Fresh context.** The successor never gets a copy of this conversation: a copy carries the context the rotation exists to drop. Its brief names only the URL of the handoff comment this session just posted (which identifies the tracking Issue) and the [starting steps](#starting-from-a-handoff), never "the newest handoff": a newer one may appear. The handoff carries the state.
- **Tier.** A successor that continues orchestration runs at `standard`, like any orchestrator session ([manual-mode.md](manual-mode.md#who-does-what)), never `routine` or `fast`; it does not inherit a lower tier from the ending session or from a brief.
- **Own checkout.** The successor works in its own checkout or worktree, never in the ending session's worktree: ending a session may remove its worktree.
- **Order.** Start the successor; only after the harness confirms it started, release it from this session (so that ending this session does not end it too); tell the owner, in one line, where the successor is; then end this session, but only if its worktree (or checkout) has no uncommitted (untracked files count) or unpushed changes, since ending may remove the worktree. Otherwise take the second fallback below.
- **Fallback: start refused or unavailable.** The session does not end itself: it answers the owner's questions about the result and stops. The owner starts the next session from the handoff, as without rotation.
- **Fallback: started but not released, or unpushed work remains.** The session gives the owner the successor's link and the reason. It does not end itself while the successor runs: ending would end the successor or lose the work. The owner may release the successor or push the work, and end this session later. It never asks for or starts another session, since the successor already continues from the handoff. Then it stops.
- The soft limit never rotates by itself.

How a harness starts, releases and ends sessions: [Claude Code](../adapters/agent-claude-code.md#rotation-in-the-desktop-app).

## Starting from a handoff

A new session reads `AGENTS.md`, the mode doc ([manual-mode.md](manual-mode.md) or [supervisor-mode.md](supervisor-mode.md)), then the handoff comment its brief links (a rotation successor), otherwise the newest handoff comment on the tracking Issue. A session whose brief links a handoff starts from that one, never from another. If the tracking Issue then holds a newer handoff comment (headed `DDF handoff`, created later), the session does no work from either: it stops and asks the owner which one to continue from. Before acting it re-checks each `In flight` line against the forge (head SHA, checks, reviews); the forge wins over the handoff. It does not ask again for an approval it may rely on ([owner approval record](#owner-approval-record)). It does not reopen a `Decided` item or retry a `Failed` approach unless a new fact (a forge change or an owner message) contradicts it.
