# Deep Dark Factory — Project Context

## Status

V1 design approved 2026-11-03. M0, M1 and M2 are merged; next is M3 ([plan](../docs/plans/2026-12-22-m3-real-execution.md)). The M2 core runs only in tests, with fake agents and a fake sandbox: there is no `ddfd` or `ddf` binary, no real agent or container adapter and no `forge-github` yet. Documented lifecycle behaviour that the code lacks is listed with its milestone in spec §14.2, except behaviour that a task of the M3 plan or the M4 row of spec §14 already names.

Design record: [docs/specs/2026-11-03-ddf-v1-design.md](../docs/specs/2026-11-03-ddf-v1-design.md). Decisions D1–D15 are logged in [decisions.md](decisions.md). The research-only gate is lifted.

## Product intent

A self-hosted factory that drives a software task from intake to a merge into the project's integration branch, for any Git repository, through a forge adapter (GitHub first) or a plain Git remote. Human merge is the default; autonomous merge into the integration branch is a per-project opt-in with operator consent.

## Confirmed decisions

- Repository: `syllik/deep-dark-factory`. Public, MIT, greenfield.
- Fabro is a research reference only, not a fork, base or dependency.
- GitHub is the first forge adapter, not a core dependency; GitHub Projects are never state.
- Agent CLIs, providers and models are replaceable; roles name tiers, never models.
- Deterministic checks before LLM calls; bounded context and bounded loops.
- `master` is the only long-lived branch: the default, integration and release-source branch. There is no production branch; a release is a tag on an exact `master` commit that passed CI. Task branches are `<type>/issue-<number>-<slug>` from `master` and reach `master` through pull requests.
- `master` is protected by the ruleset `master protect`: squash only, linear history, resolved review threads, required `docs-check` and `verify`, no bypass actors.
- DDF is developed by its own docs: manual mode (`docs/orchestrator/manual-mode.md`) until M5, a human merges. Until M6 its general process rules come from `syllik/ai-workflow`, for development only.

## Internal naming note

The project name carries an internal reference. Do not mention or explain it in the README or other user-facing documentation.

## Historical sources

`RESEARCH.md` and `docs/controller-v0-decision.md` are historical. DDF does not load configuration, role policy or credentials from any other repository at runtime or as a build/test prerequisite.
