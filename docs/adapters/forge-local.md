# forge-local adapter

Purpose: how DDF runs a project on a plain Git remote with no forge: tasks, changes, review projections, CI and merge, with forge-local's own storage outside the DDF store.

Status: implemented in M2, tested only with `sandbox-fake`. Not implemented yet: the `ddf` commands, notifications and Telegram answers, projection labels set by the daemon, and run logs for verify output.

`forge-local` is used for fully offline operation and as the forge of DDF's own end-to-end tests. Rationale: [spec §10.1](../specs/2026-11-03-ddf-v1-design.md#101-forge-local), port contract in [spec §4.2](../specs/2026-11-03-ddf-v1-design.md#42-ports-and-v1-adapters).

## Contract

`forge-local` implements the same forge port as [forge-github](forge-github.md#forge-port-contract): list candidate tasks, read the intake actor for a given title and body, read a task's state, create task, find a task DDF created by its task-key marker, find change by task key, publish change, update change body, update branch from base, read checks, rerun checks, post review, read answers, merge pinned to a head SHA, revert, close/reopen task, set projection labels. Every write supports dry-run.

The typed refusals belong to the port package `internal/core/ports`, not to this adapter: `ErrHeadMoved` and `ErrBehindBase` (merge), `ErrWorkflowChanged` and `SyncConflictError` (update branch from base), `ErrRevertConflict` (revert). All of them match `ErrNotApplied`: nothing of the write reached the storage or the remote. `ErrTextNotAccepted` (read intake actor) belongs to the same package but is the result of a read and does not match `ErrNotApplied`: no intake mark covers the given text ([lifecycle.md](../concepts/lifecycle.md#intake)).

A live write has three outcomes ([lifecycle.md](../concepts/lifecycle.md#store-and-intents)): no error is applied, `ErrNotApplied` is proven not applied, and every other error is unknown. forge-local marks an error with `ErrNotApplied` when the write ends before its first push or record write. From then on an error stays unmarked, for example a failed record write after a push that landed; the one exception is a push that is [proven refused](#failed-push).

## Mapping

| DDF concept | forge-local |
|---|---|
| remote | a `file://` bare repository or an `ssh://user@host[:port]/path` repository (`remote` in [projects.yaml](../operator/config-reference.md#project)) |
| task and request | `ddf ask` or [task files](#task-files) in `inbox/`; kept as numbered [task records](#records) in forge-local's own [storage](#storage), never in the DDF store; [task source](#task-source) |
| intake actor / allow-list | the local operator |
| change | a branch on the remote plus a [change record](#records) carrying the [task-key marker](#task-key-marker) |
| review and findings | signed reviews live in the DDF store, as on any forge; post review writes a projection into forge-local's own storage |
| checks / CI | one check `verify` per head: the project profile's `verify`, run by the daemon in a fresh container ([checks](#checks)) |
| merge | the merge gate with a compare-and-swap ref update pinned to the evaluated head ([merge](#merge)) |
| projection labels | DDF-owned labels in the task record; shown by `ddf status` / `ddf show` ([other writes](#other-writes)) |

## Rules

- forge-local keeps its own storage: plain files in a directory of its own, never the DDF store and never through the `store` package, which no adapter imports ([spec §10.1](../specs/2026-11-03-ddf-v1-design.md#101-forge-local)). Location, format and layout: [Storage](#storage).
- The host never runs repository content: CI is the profile's `verify` in a fresh container, as are the local gate and the Executor's verify ([identity.md](../concepts/identity.md#workspaces-and-publication)).
- The compare-and-swap ref update expects the integration branch's old SHA and checks that the change head still equals the evaluated head. A moved integration branch → refusal `behind base` → sync; a moved change head → `ci` for the new head.
- The same lifecycle, bounds and policy apply as on any forge ([lifecycle.md](../concepts/lifecycle.md), [policy.md](../concepts/policy.md)); hard stops and path policy still go to the owner.
- Owner answers come through `ddf answer` or the configured Telegram user.

## Storage

- Location: `<data>/forge-local/<project id>/` in the `data` mount (macOS colima profile: `~ddf/work/forge-local/<project id>/`), one directory per project. It is never inside the remote, a daemon clone, a run copy or a container.
- Permissions: owned by `ddf`; directories mode 0700, files mode 0600.
- Format marker: a file `format` holding `ddf.forge-local/v1`. A missing `format` file in a non-empty directory, or any other value, makes the adapter refuse to start (fail-closed). An empty directory is initialised with the marker.
- The daemon alone writes task, change, review and check records and the counter; it runs as a single instance under its instance lock, so task numbers come from one counter. `ddf ask` and `ddf answer` only add new, uniquely named files to `inbox/` and `answers/<n>/` (atomic writes, below) and never change an existing file.
- The one exception: the operator marks a forge-local change as draft by editing its change record to set `"draft": true` (the forge-local equivalent of converting a pull request to draft), and clears it the same way. No daemon write sets or clears `draft`, and every daemon write of the record keeps it.

```text
<data>/forge-local/<project id>/
  format                                    # ddf.forge-local/v1
  counter                                   # last allocated task number
  inbox/                                    # operator task files, ddf ask requests
    rejected/                               # invalid files, each with a reason file
  tasks/<n>.json                            # task and request records
  answers/<n>/<unique>.json                 # ddf answer files
  changes/<id>.json                         # change records
  reviews/<change id>/<head sha>/<reviewer id>.json   # review projections
  checks/<head sha>/<attempt>.json          # check attempts
```

### Records

- Each record file holds one JSON object with `"schema": "ddf.forge-local.<kind>/v1"`. A record with an unknown field or another schema is refused.
- Atomic writes: a temp file in the same directory, fsync, rename. Stray temp files are removed on start.

| Record | Fields |
|---|---|
| task (`tasks/<n>.json`) | number; kind `task` \| `request`; title; body; state `open` \| `closed`; labels; parent key; task-key marker when DDF created it; created by; source file name and content digest (inbox ones); comments |
| answer (`answers/<n>/<unique>.json`) | body; author; time |
| change (`changes/<id>.json`) | id; kind `change` \| `revert`; branch; base branch; head SHA; title; body; task-key marker; state `open` \| `merged` \| `closed`; `draft` (optional boolean, absent is not draft); merge SHA; `revertOf`; creation time |
| check attempt (`checks/<head sha>/<attempt>.json`) | name `verify`; head SHA; attempt number; status `running` \| `passed` \| `failed` \| `lost`; run ID; task-key marker; start and finish times |
| review projection (`reviews/…/<reviewer id>.json`) | change id; head SHA; reviewer; verdict; body |

## Task source

A forge-local task source ([spec §4.5](../specs/2026-11-03-ddf-v1-design.md#45-store-and-intents)) is: forge `local`, repository = the project `id`, source kind `task` or `request`, source id = the decimal task number.

## Task files

- **Task file:** the operator drops a UTF-8 Markdown file named `<name>.task.md` into `inbox/`. The first line is `# <title>`; the rest is the body. Size bound: 64 KiB.
- **`ddf ask`:** writes `<unique>.request.md` into `inbox/` with the same format; the title is the first line of the text, truncated.
- **Ingestion:** only the daemon ingests inbox files. It writes the numbered task record with the source file name and content digest, then deletes the file.
- **Crash safety:** on start, an inbox file whose name and digest already have a record is deleted, never ingested twice.
- **Rejection:** an invalid file (bad encoding, no title line, too large, unknown suffix, not a regular file, a file name with a backslash or not valid UTF-8) moves to `inbox/rejected/` with a reason file, and the operator is notified. A name longer than 240 bytes is shortened in `inbox/rejected/`.
- **Intake actor:** the local operator for inbox files: only `ddf` or root can write the 0700 directory, so a file's presence is the operator's intake mark. For tasks DDF creates (children, follow-ups) the intake actor is the daemon. The mark covers the text of the record: when the given title or body differs from it, the read returns `ErrTextNotAccepted`. There is no edit history, and none is needed, because only the operator can write the directory.
- **No edits after ingestion:** a task record is not edited. When its title or body is changed by hand after intake, DDF asks the owner and goes on with the accepted text; the edit is never taken ([lifecycle.md](../concepts/lifecycle.md#intake)). For another text, close the task and drop a new file.
- **`ddf answer`:** writes a uniquely named answer file under `answers/<n>/` with author = local operator. Read answers returns these files.
- List candidate tasks returns the open task records.
- **Read a task's state** returns the state of the task record, `open` or `closed`, and `missing` when the record file does not exist. Everything else is an error, never `missing`: a task source of another forge or project, or a record that cannot be read or decoded.

## Task-key marker

- Task records DDF creates and every change record carry `ddf:task-key=<key>` ([spec §4.5](../specs/2026-11-03-ddf-v1-design.md#45-store-and-intents)).
- Find change by task key reads change records only: the open one, else the most recent. It never reads branch names, commit messages or refs. Nothing marker-related is written into Git.
- One key can have several change records over time: the task's change, its revert, and the next change when the task runs again ([lifecycle.md](../concepts/lifecycle.md#revert)). At most one of them is open.
- Create task and publish change are idempotent per key: intent reconciliation adopts an existing record instead of creating a second ([lifecycle.md](../concepts/lifecycle.md#store-and-intents)).

## Checks

- One check named `verify` per head: the project's required check on forge-local ([spec §5.2](../specs/2026-11-03-ddf-v1-design.md#52-states-and-transitions), CI).
- Publish change, update branch from base and merge (for the merge commit on the integration branch, which the revert rule reads) start a check attempt.
- An attempt runs the profile's `verify` in a fresh container through the Sandbox port, on that head's tree passed in as content ([spec §8.3](../specs/2026-11-03-ddf-v1-design.md#83-workspaces-and-publication)), never on the host.
- **Read checks** returns the latest attempt for the head: no attempt → an empty list (checks missing); `running` → not completed. The attempt number is the run number of the result.
- **Rerun checks** starts a new attempt and keeps the old ones. The one-automatic-rerun-per-head bound and flake recording stay in the lifecycle ([lifecycle.md](../concepts/lifecycle.md#ci)).
- On daemon start, a `running` attempt with no live run cell is marked `lost` and replaced by a new attempt. A lost attempt is not a rerun. Its replacement has a greater number.
- Verify output goes to run logs, redacted; never to the storage.

## Merge

- The compare-and-swap rule under [Rules](#rules) applies.
- The squash commit has the change head's tree and the integration tip as its only parent; its message is the change title and body as stored.
- The push carries a compare-and-swap lease on the integration branch's old SHA, after checking that the change head equals the evaluated head. A moved head → `ErrHeadMoved`.
- After the push, merge first starts the check attempt of the merge commit, then records the change as `merged` and returns the merge commit SHA. So a change recorded as `merged` always has a check attempt.
- When the daemon stops before the second write, or one of the two fails and leaves the record `open`, the merge has landed but is not recorded. It is never adopted or merged again, and [reconciliation](../concepts/lifecycle.md#store-and-intents) sends the task to `needs-owner`. A check attempt of such a merge still runs, also after a restart, but nothing reads its result.

## Failed push

After a push that reports an error, forge-local fetches and looks for its own commit first:

| Write | Landed: go on as after a successful push | Proven refused | Unknown: the plain push error |
|---|---|---|---|
| merge | the integration tip is the squash commit or contains it | the tip moved and does not contain it: `ErrBehindBase` | the tip is still the old base, also when the change head moved meanwhile |
| update branch from base | the branch tip is the new merge commit | any other moved tip: `ErrHeadMoved` | the tip is still the old head, or another commit that contains the merge commit |
| revert | the new branch is at the revert commit | - | everything else |

When the fetch itself fails, the outcome is unknown too. A push over ssh that ran into its [time limit](#ssh-credential) is unknown at once, without a fetch.

## Revert

- Revert ([spec §5.2](../specs/2026-11-03-ddf-v1-design.md#52-states-and-transitions), Revert; [lifecycle.md](../concepts/lifecycle.md#revert)) computes the revert of the DDF merge commit on the integration tip with `git merge-tree` (the three-way merge that `git revert` makes), in the daemon's clean clone with hooks and config neutralised ([spec §8.3](../specs/2026-11-03-ddf-v1-design.md#83-workspaces-and-publication)).
- The result is pushed to a new branch named by the profile's `change.branch` pattern with `{type}` = `revert` and slug `revert-<first 12 hex of the merge SHA>` ([project-yaml-reference.md](../project/project-yaml-reference.md#change)).
- It is recorded as a change of kind `revert` with the same task-key marker and `revertOf`, then checked, reviewed (class `revert`, R1) and gated like any change.
- A revert that does not apply cleanly pushes nothing and returns an error; the daemon routes it to `needs-owner`.
- The port reports a change as open, merged (with its merge SHA) or closed, from the state and merge SHA of its record. The daemon takes a revert as merged when its record is `merged` at the stored head and the merge SHA is on the integration branch. Otherwise Git is the proof: the change is not open, and a first-parent commit of the integration branch after the first parent of the stored revert head has the revert's patch-id ([lifecycle.md](../concepts/lifecycle.md#revert)).
- forge-local records a merge only when its own merge call made it, because a plain Git remote reports no merges. So a revert merged with plain Git leaves its change record `open`. DDF leaves such a revert to the owner and never merges it again, and the reverted task keeps waiting.
- Reopening the task is the lifecycle's separate reopen task call.

## Other writes

- **Create task:** allocates the next number and writes a task record with the marker; idempotent per key ([Task-key marker](#task-key-marker)).
- **Publish change:** updates the open change record of the key with the pushed head, or creates a new record when none is open, and starts a check attempt.
- **Update change body:** rewrites the body in the change record.
- **Update branch from base:** a daemon merge commit of the base in the clean clone, pushed with a lease on the old head; returns the new head and starts a check attempt. The sync rules stay in the lifecycle ([lifecycle.md](../concepts/lifecycle.md#sync-with-base)).
- **Post review:** writes the review projection file; the signed review stays in the DDF store.
- **Close task / reopen task:** set the record state and append the daemon's comment.
- **Set projection labels:** replaces the DDF-owned labels in the task record, shown by `ddf status` / `ddf show`.
- **Dry-run:** every write is logged and changes neither the storage nor the remote; reads work normally.

## SSH credential

- A `file://` remote needs no credential. On the Linux container profile the bare repository's path must be reachable inside the control-plane container, through a mount the operator adds.
- An `ssh://` remote uses one dedicated SSH deploy key per project, which must open this one repository only, with write access, and one pinned known_hosts. Their names in the secrets directory are fixed and there is no configuration field: `ssh-key.<project id>` and `ssh-known-hosts.<project id>` ([setup.md](../operator/setup.md#secrets-layout), [security-model.md](../operator/security-model.md#secrets)). The project id of an `ssh://` project has at most 48 characters.
- `secrets-file` checks mode, owner and type of both files at start and again before every call to the remote. ssh then reads them itself, so there is no copy and the daemon does not hold the key. A replaced file works at the next call without a restart. Because ssh opens the paths after the check, every parent directory of the secrets directory must be writable only by the daemon user or root ([setup.md](../operator/setup.md#secrets-layout)).
- Only the daemon's git on the host uses them, through the OpenSSH client with fixed options:

| Options | Effect |
|---|---|
| `-F /dev/null` | no user and no system ssh configuration |
| `BatchMode=yes`, `PreferredAuthentications=publickey` | no prompt, no password; a key with a passphrase is refused |
| `StrictHostKeyChecking=yes`, `UserKnownHostsFile=<file>`, `GlobalKnownHostsFile=/dev/null`, `UpdateHostKeys=no`, `VerifyHostKeyDNS=no`, `CheckHostIP=no` | only the pinned host key counts, and nothing is learned |
| `IdentityFile=<file>`, `IdentitiesOnly=yes`, `IdentityAgent=none` | only this key: no agent and no default key |
| `ProxyCommand=none`, `PermitLocalCommand=no`, `ControlMaster=no`, `ControlPath=none` | no other program, no jump host, no shared connection |
| `ClearAllForwardings=yes`, `ForwardAgent=no`, `ForwardX11=no` | the server gets no way back |
| `ConnectTimeout=20`, `ConnectionAttempts=1`, `ServerAliveInterval=15`, `ServerAliveCountMax=3`, `LogLevel=ERROR` | limits for a dead connection, less server text |

- The key never enters a container or a run copy. Process lists and the environment of the git process show the path of the key, never the key. Text of the server is never logged; for a refused host key or client key the error has a fixed hint.
- **URL:** exactly `ssh://user@host[:port]/path`. The user is required, the host is a DNS name or an IPv4 address, and the path is absolute with letters, digits and `.` `_` `-` `+`. Passwords, percent-encoding, `~`, `?`, `#`, `.` and `..` segments, IPv6 literals and the form `user@host:path` are refused at start.
- **Limits:** 20 s to connect, about 45 s for a dead connection, 2 min for one fetch or push, 30 min for the first clone. When a fetch needs more than 2 min after a long pause, delete the clone directory: the new clone has 30 min. A `file://` remote has no time limit. After every call the daemon kills what is left of git's process group, so no ssh stays behind when git fails early; if such a process still holds the output of git, this happens after a wait of 5 s.
- There is no size limit for the data of the server: Git has none for a fetch, and a memory limit would refuse large valid repositories. The pinned key proves the server, and it is trusted like the directory of a `file://` remote; a compromised one can fill disk or memory within the time limit.
- **Not checked:** that the repository is bare (by default git refuses a push to the checked-out branch of another one), and that storage, clone and run directory are not reached again through ssh on the same host.
- **Needed on the daemon host:** OpenSSH 7.3 or later and an entry for the daemon user in the user database, also in the control-plane image of M5. The start check runs `ssh -G` with these options and opens no connection.
- To change the remote of a project, delete its clone directory: an existing clone must have exactly the configured URL as origin.
