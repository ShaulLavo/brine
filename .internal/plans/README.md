# Phase plans

Start with [the roadmap](../PLAN.md) and [decisions](../../docs/DECISIONS.md), then read [contracts](../../docs/CONTRACTS.md) and [the test matrix](../TEST_MATRIX.md). **None of these tasks are complete merely because the plan was written.** Check items only when implemented, tested, and documented.

| Order | File | Focus |
| --- | --- | --- |
| 00 | [CLI foundation](00-cli-foundation.md) | Testable commands, structured output, Charm baseline |
| 01 | [Specification and planning](01-spec-and-planner.md) | Strict app definition, deterministic plans |
| 02 | [Runtime integration](02-host-and-runtime.md) | Enrolled host, Quadlet, Caddy |
| 03 | [Deploy and recovery](03-deploy-and-recovery.md) | Durable jobs, release/rollback |
| 04 | [SQLite and R2](04-sqlite-and-backups.md) | Persistence and verified recovery |
| 05 | [Charm and agents](05-charm-and-agents.md) | Full TUI and reliable JSON interface |
| 06 | [Release and operations](06-release-and-ops.md) | Permission boundaries, drills, distribution |
| 07 | [Drops and previews](07-drops-and-previews.md) | Temporary sites, short links, git previews |
| 08 | [UDP game servers](08-udp.md), [design](08-udp-design.md) | Direct UDP publishing, ownership, lifecycle and physical recovery; execute before previews |
| 08 extensions | [WebTransport](08-webtransport.md) | Optional TLS files/protocol probes, shared UDP 443 and transport previews. Approved, scheduled later: starts with a released Caddy WebTransport session proxy |
| 09 | [Managed SpacetimeDB](09-spacetimedb.md) | Retired experiment. See D13. |
| 10 | [Easy app data](10-easy-data.md) | Environment contract, schema files in the app repo, init without sudo, one-command first deploy |
| 11 | [Delivered app files](11-app-files.md) | Read-only, content-addressed `[[files]]` bound into plans and releases (D15) |
| 12 | [Brainless deploys](12-brainless-deploys.md) | In-place host upgrades with store migrations, release binaries, one-command `brine deploy`, smoke VM in CI |

## Prompt for an implementation agent

> Read AGENTS.md, docs/PLAN.md, docs/DECISIONS.md, docs/CONTRACTS.md, docs/TEST_MATRIX.md and the specific phase plan. Inspect the current code. Implement only TASK-ID plus truly necessary prerequisites. Do not deploy or change any VPS, DNS, firewall, credentials, database or unrelated service. Preserve existing work; add tests, run checks, and report limitations. Check off a task only after its acceptance criteria are actually verified.

Use one small pull request per task where practical. Phase 00 first. Never auto-grant deploy, root or teardown privileges to the agent.
