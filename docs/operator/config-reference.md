# Operator config reference

Purpose: every key of the operator's `routing.yaml` and `projects.yaml`, with type, default and allowed values, matching `schemas/routing.json` and `schemas/projects.json`.

Status: normative

The operator layer lives in a private repository or folder chosen by the operator ([config-layers.md](../concepts/config-layers.md)). It can only tighten project policy, never loosen it. Secrets never appear in these files ([setup.md](setup.md#secrets-layout)). Rationale: [spec §3](../specs/2026-11-03-ddf-v1-design.md#3-configuration-layers), [spec §7.2](../specs/2026-11-03-ddf-v1-design.md#72-operator-routing).

Schemas (canonical): [`schemas/routing.json`](../../schemas/routing.json) (`ddf.routing/v1`), [`schemas/projects.json`](../../schemas/projects.json) (`ddf.projects/v1`). Examples: [`schemas/examples/routing.yaml`](../../schemas/examples/routing.yaml), [`schemas/examples/projects.yaml`](../../schemas/examples/projects.yaml). Unknown keys are rejected at every level.

## routing.yaml

Maps tiers and roles to agent adapters and models. Selection and fallback rules: [routing.md](../concepts/routing.md#selection-and-fallback).

### Top level

| Key | Type | Required | Default | Notes |
|---|---|---|---|---|
| `tiers` | object | yes | none | keys `deep`, `standard`, `routine`, `fast`; `deep` and `standard` required |
| `roles` | object | no | none | per-role preferences, tried before the role's tier entries |
| `limits` | object | no | none | optional caps and advisory limits |

### `tiers`

| Key | Type | Required | Default | Notes |
|---|---|---|---|---|
| `tiers.deep` | list of entries (min 1) | yes | none | Planner and R2 on `sensitive` tasks |
| `tiers.standard` | list of entries (min 1) | yes | none | the default tier of every role |
| `tiers.routine` | list of entries (min 1) | no | none | reports and digests |
| `tiers.fast` | list of entries (min 1) | no | none | read-only helpers |

There is no `frontier` key: DDF never selects `frontier`, so it is not routable and the schema rejects it.

### Entry

Entries are tried in order; a rate-limited entry (HTTP 429 only) cools until its reset time. The adapter always passes `model` explicitly to the CLI (never a CLI default or a free fallback model; [routing.md](../concepts/routing.md#agent-adapter-contract)).

| Key | Type | Required | Default | Allowed values |
|---|---|---|---|---|
| `adapter` | string | yes | none | pattern `^[a-z][a-z0-9-]*$`; V1 adapters: `claude-code`, `opencode` |
| `provider` | string | yes | none | pattern `^[a-z][a-z0-9-]*$`; the model provider the entry calls |
| `model` | string | yes | none | non-empty; provider model identifier (`opencode`: `<provider>/<model>`) |
| `effort` | string | no | none | `low` \| `medium` \| `high` |

`provider` names the model provider the entry calls. DDF compares only this field and never derives it from `model`. With `reviewers.r2DifferentProvider: true` ([project-yaml-reference.md](../project/project-yaml-reference.md#reviewersr2differentprovider)), R2 uses only entries whose `provider` differs from the `provider` of the entry that ran the Executor for the reviewed head; adapter and model are not compared. With no such entry, the no-entry-left rule applies ([routing.md](../concepts/routing.md#selection-and-fallback)).

### `roles`

| Key | Type | Required | Default | Notes |
|---|---|---|---|---|
| `roles.planner` | object `{prefer}` | no | none | |
| `roles.executor` | object `{prefer}` | no | none | |
| `roles.r1` | object `{prefer}` | no | none | Reviewer-correctness |
| `roles.r2` | object `{prefer}` | no | none | Reviewer-security |
| `roles.<role>.prefer` | list of entries (min 1) | yes (inside a role) | none | tried before the tier entries, also for a `deep` run; an R2 run asked for at `deep` counts as `deep` with a preferred entry, so list only entries strong enough for sensitive changes |

### `limits`

| Key | Type | Required | Default | Notes |
|---|---|---|---|---|
| `limits.maxConcurrentContainers` | integer ≥ 1 | no | none | optional operator cap on concurrent containers (every container counts: Executor, each reviewer, local gate, forge-local CI); not the scheduling input: the scheduler admits runs against the host capacity reported by the Sandbox port ([routing.md](../concepts/routing.md#limits)) |
| `limits.maxSubagentsPerRun` | integer ≥ 0 | no | 3 | advisory, passed to the agent; not enforceable by the CLIs |

The operator override for host capacity (a setting in routing `limits` that replaces the values reported by the Sandbox port) gets its key and schema with the sizing rule in [#34](https://github.com/syllik/deep-dark-factory/issues/34) ([spec §7.2](../specs/2026-11-03-ddf-v1-design.md#72-operator-routing)).

### Example

```yaml
# Model names are EXAMPLES only.
tiers:
  deep:
    - {adapter: claude-code, provider: example-provider-a, model: example-model-a, effort: high}
  standard:
    - {adapter: claude-code, provider: example-provider-a, model: example-model-a, effort: medium}
    - {adapter: opencode, provider: example-provider-b, model: "<provider/model>"}   # fallback on rate limit
roles:
  r2: {prefer: [{adapter: opencode, provider: example-provider-c, model: "<other-provider/model>"}]}
limits:
  maxConcurrentContainers: 2   # optional cap; omit to use the host capacity only
  maxSubagentsPerRun: 3
```

## projects.yaml

Connected projects with the operator's maximum autonomy and allow-listed humans, plus notification settings and limits.

### Top level

| Key | Type | Required | Default | Notes |
|---|---|---|---|---|
| `projects` | list of project | yes | none | may be empty |
| `notifications` | object | no | none | |
| `limits` | object | no | none | |

### Project

| Key | Type | Required | Default | Allowed values / notes |
|---|---|---|---|---|
| `id` | string | yes | none | pattern `^[a-z0-9][a-z0-9-]*$` |
| `forge` | string | yes | none | `github` \| `local` |
| `repository` | string | when `forge: github` | none | `<owner>/<repo>`, pattern `^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`; forbidden when `forge: local` |
| `remote` | string | when `forge: local` | none | plain Git URL, pattern `^(file\|ssh)://`; forbidden when `forge: github`. A `file://` remote with a raw `?` or `#` is refused at start: write `%3F` or `%23`. An `ssh://` remote has the form `ssh://user@host[:port]/path`: the user is required, and passwords, percent-encoding, `~`, IPv6 literals, `?` and `#` are refused at start ([SSH credential](../adapters/forge-local.md#ssh-credential)) |
| `maxAutonomy` | string | yes | none | `propose` \| `merge-integration` |
| `allowedActors` | list of strings | when `forge: github` (min 1) | none | forge logins whose intake marks and answers are accepted |

Rules:

- **Effective autonomy = min(`maxAutonomy`, the project's `autonomy`).** A repository cannot grant itself autonomy ([policy.md](../concepts/policy.md#autonomy-levels)).
- Under decision D1 only DDF itself and one private pilot product get `maxAutonomy: merge-integration` in V1; every other project starts at `propose`.
- `merge-integration` additionally requires the project's CI prerequisites ([onboarding.md](../project/onboarding.md#ci-prerequisites-for-autonomy)).
- **Allow-list:** intake (label `ddf` or comment `/ddf`) and owner answers are accepted only from logins in `allowedActors`, or from the `worker` App creating a child or follow-up task ([lifecycle.md](../concepts/lifecycle.md#intake)). For `forge: local` the allow-list is the local operator.
- **No duplicates:** each repository may be listed once; a second entry is refused when the file is loaded. GitHub names are compared without letter case. For `file:///` remotes, trailing and repeated slashes, `.` segments and percent-encoding make no difference. For `ssh://` remotes the letter case of the host, port 22 and a trailing slash make no difference. DDF does not detect one repository listed through a symlink, a `..` segment, another letter case of a local path, or another user, host name or address of an `ssh://` remote, so do not list it twice that way.
- The operator config repository itself can never be listed as a project.

### `notifications`

| Key | Type | Required | Default | Notes |
|---|---|---|---|---|
| `notifications.telegram` | object | no | none | |
| `notifications.telegram.userId` | string | yes (inside `telegram`) | none | pattern `^-?[0-9]+$`; the only user whose answers and commands are accepted |
| `notifications.telegram.chatId` | string | yes (inside `telegram`) | none | pattern `^-?[0-9]+$`; the only chat accepted |

The Telegram bot token is a secret and lives in the secrets directory, not here.

### `limits`

| Key | Type | Required | Default | Notes |
|---|---|---|---|---|
| `limits.minFreeDiskGb` | integer ≥ 1 | no | 15 | operator-tunable floor (product default 15; may be raised or lowered): below this free disk space no new runs start; 0 is rejected because it would disable the guard |
| `limits.maxRunsPerTask` | integer 1–20 | no | 20 | agent runs per task, all roles ([lifecycle.md](../concepts/lifecycle.md#bounds)); the operator may only lower the product bound |

### Example

```yaml
projects:
  - id: example-app
    forge: github
    repository: example-org/example-app
    maxAutonomy: propose
    allowedActors: ["example-maintainer"]
  - id: offline-fixture
    forge: local
    remote: file:///srv/git/offline-fixture.git
    maxAutonomy: propose          # D1: only DDF itself and one pilot get merge-integration
notifications:
  telegram: {userId: "100000001", chatId: "100000001"}   # placeholders
limits:
  minFreeDiskGb: 15
  maxRunsPerTask: 20
```

## Not in these files

- GitHub App IDs belong to the operator layer ([spec §3](../specs/2026-11-03-ddf-v1-design.md#3-configuration-layers)) but are not part of the `ddf.projects/v1` or `ddf.routing/v1` schemas; their location is fixed with `ddf apps create` in M4.
- Run timeouts, CI wait, CI-fix, correction-batch and sync-batch bounds are product defaults ([lifecycle.md](../concepts/lifecycle.md#bounds)), not operator keys in V1. The only §5.3 lifecycle bound an operator sets is `limits.maxRunsPerTask` (lower only). The other limits (`limits.maxConcurrentContainers` and `limits.maxSubagentsPerRun` in `ddf.routing/v1`, `limits.minFreeDiskGb` in `ddf.projects/v1`) are operator-tunable resource settings, not lifecycle bounds.
