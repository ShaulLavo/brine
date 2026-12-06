# Status and limits

Brine is pre-1.0 and experimental. It has one maintainer. This page says what works, what does not exist yet, and what has been tested on real hardware.

## Stability

- The CLI version is `0.1.77`, the first tagged release. `brine version` also prints the source it was built from, the version plus its Git revision.
- The JSON envelope has `schema_version` 1 and is covered by tests. It is not yet a stable public API, so pin a commit if you build tooling on it.
- Only `main` and its latest release are maintained. Each version bump on `main` publishes [release binaries](releases.md), starting with `v0.1.77`. You can also build from source; see the [README quick start](../README.md#quick-start).

## What exists

| Area | State |
| --- | --- |
| Validation and planning, offline and connected | Implemented. |
| Enrollment, restricted dispatcher, operator permissions, registry logins | Implemented. The CI smoke deploy pulls from a registry that refuses anonymous reads. |
| One-command deploy (`brine deploy --yes`): optional client `[build]`, review, apply, wait and resume | Implemented. Client `[build]` checks host version first, enforces a clean Git context, caches pushed digests per commit and platform under `<configDir>/builds/`, builds/pushes with local Podman, and rewrites wire TOML without editing `brine.toml` on disk. Owns the idempotency key and a resumable client journal; the release commits only after routed HTTPS health passes. |
| Detached plan, apply, status, logs, diagnose, reconcile, resolve | Implemented. |
| Config and secret changes, start, stop, restart, rollback | Implemented. |
| Delivered read-only config files (`[[files]]`) | Implemented with local tests. No physical drill yet. |
| App removal | Stateless removal and prepared SQLite archive removal are implemented. SQLite removal retains data for thirty days, starts no service, and refuses unsupported engines or missing preparation. Physical archive-removal acceptance remains open. |
| SQLite databases, Litestream backups, isolated restore tests, reviewed first initialization | Implemented. Backup status and fenced preparation support committed replicas and qualified allocated or initialized sources before their first release. Prospective declaration-plan refresh and physical acceptance remain open. |
| Migrations for an existing database schema | Not implemented. |
| Host upgrade (`brine upgrade`) | Implemented with local kill-point tests: binary and control store move forward together, with rollback until commit. Installs the client's own verified release, or a local `--host-binary` build. Connected commands refuse a host that runs another build. |
| Local init | Implemented. Explicit flags preview or create only `brine.toml`; no image, policy or host verification. |
| Full Charm terminal UI | Partial. `brine tui` browses targets, app status, bounded logs and operation timelines, reviews lifecycle plans and stateless HTTP releases with `--spec`, resumes operations with `--operation` even without a committed app, and supports confirmed apply with explicit same-key acceptance recovery. Read-only diagnosis supports captured host/app/operation scope, stale reports and explicit local exit guidance. Local success, failure, disconnect and resume tests use the same Store, jobs, dispatcher and release executor as machine commands, with synthetic external adapters. Physical deployment parity and full Phase 05 acceptance remain open. |
| Static drops, git previews | Not built. |
| UDP and WebTransport publishing | UDP planning, reservations, apply, lifecycle, exact rollback, removal and recovery are implemented. Physical UDP delivery and interruption drills on both architectures remain open. WebTransport is not implemented. |

## Platform support

| Part | Supported | Notes |
| --- | --- | --- |
| Server | Debian 13 on amd64 or arm64 | Systemd 257, cgroup v2, Podman 5.4, `passt`, `uidmap` and Caddy 2.6 from the distribution. Other distributions return `unsupported` from inventory. |
| Client | macOS arm64, Linux | CI runs the tests on Linux and vets the macOS arm64 build. Windows is untested. |
| Container images | Linux amd64 and arm64 | Pinned by digest. Private registries work after `brine registry-login` stores a login on the host. |
| Build | Go 1.26 or newer | `mise.toml` pins Go 1.27.4 for CI. |

## Limits by design

- One enrolled host, one trusted operator, and one web container per app.
- Digest-pinned images on the server. Brine never builds images on the server; optional `[build]` mode builds locally on the client with Podman and pushes a pinned digest.
- One local mutation at a time per host. Read-only status and logs can run at the same time.
- A deployment accepts brief downtime. Zero downtime is not claimed, and Quadlet and Caddy do not provide it by themselves.
- Not a multi-tenant host. Brine deploys code written by its owner and the owner's agents. See [SECURITY.md](../SECURITY.md).
- No web dashboard, no multi-server orchestration, no Kubernetes, and no creating or deleting cloud machines.
- Application rollback never rewinds a database. Database restore is a separate, explicit operation.
- Backups are asynchronous. A restore check proves recoverability. It does not prove zero data loss.

## What has been tested on real hardware

Deploy, rollback, killed-client, interrupted-operation recovery, reboot and removal drills have run on one Raspberry Pi (arm64, Debian 13). The same host ran SQLite initialization, a persistent-app release and an isolated restore from S3-compatible storage.

Those drills do not amount to a production-readiness claim. Local unit and integration tests use fakes, apart from some transport tests that start a real loopback `sshd`. When a change touches host-facing code, CI also runs a smoke deploy on disposable Debian 13 amd64 VMs against a throwaway registry: enroll, deploy, an image change, a config change and its rollback, and enrollment undo.

The UDP fixture publication workflow has a separate, one-time GHCR bootstrap
path. Its `post_drill_keep_delete_decision` remains `pending` until it is
decided whether the immutable fixture is still needed after the drill; no
registry deletion is automated by this source-preparation work. The bootstrap
has been used: workflow run 41809740785 created the public package before its
pull check failed, so bootstrap now refuses, and later publications use the
existing-package mode with run-scoped tags.

## License

[MIT](../LICENSE).
