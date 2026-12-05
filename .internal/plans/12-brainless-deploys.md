# 12. Brainless deploys and upgrades

Status: **Draft for review (round 2).** Written 2026-12-05 on the owner's ask: "Why is brine so hard to deploy to
we need to make it brainless."

Goal: deploying an app and upgrading Brine on a host are each one command an agent runs without a
plan doc, a review round or a downtime window.

## Why it is hard today

Checked against `main` at `da2e3281` and the 0.1.74 → 0.1.76 vps cutover records.

1. **A Brine upgrade costs a re-enrollment.** `internal/store` opens exactly `SchemaVersion` (38,
   read from `PRAGMA user_version`) and refuses anything else. #241 moved 34 → 38 and deleted the
   migration path that #236 had added. `docs/runbooks/operator-update.md` is seven manual root steps
   (close an admission marker by hand, flock, query the store with `sqlite3`, swap the binary), and
   only works when the schema did not change. When it did, the vps needed a 140-minute window, five
   rehearsal rounds on a disposable VM, four Sol review rounds of a cutover plan and a hand-run
   reverse of the enrollment, because `enroll --undo` refuses any host that has drifted (Caddy
   generation, Debian security updates, non-empty store).
2. **Client and host must be the same build.** The wire uses `strictjson` both ways, so any field
   change breaks a mismatched pair. There are no tags or release binaries (`docs/releases.md` keeps
   publication behind an owner-approved first tag that never happened), so every client builds from
   source at the host's commit.
3. **An app deploy is many manual steps.** The app's image is built, pushed and pinned by digest
   outside Brine. The registry must allow anonymous pulls, which is why Maple now runs from a
   hand-built loopback registry with a private CA on the vps. A new domain or registry needs an
   admin-SSH `brine permissions` call. `brine deploy --yes` exists and chains plan, apply and wait,
   but the deploy skill still teaches the plan → idempotency key → apply → poll dance.
4. **Apply-path bugs surface only on real hosts.** #254 (run-op exited 3 before journalling), #255
   (spec error did not name the field) and #256 (undo proof shape) were found during the vps work.
   CI builds and unit-tests; it never enrolls or deploys to a machine. Physical drills on the Pi are
   rare and hand-driven.
5. **Process on top of code.** Every host change was treated as a production cutover: plan doc,
   review, acceptance evidence, budgets and checkpoints. With one owner, one production host and
   zero users this costs more than the failures it prevents.

## Prior art

Cloned to `/work/projects/references/`: `kamal`, `dokku`, `flyctl`, `goose`.

- **Kamal** (`lib/kamal/cli/main.rb#deploy`): `kamal deploy` builds, pushes, boots the proxy,
  boots the app behind a health check and prunes, in one command. It tags images by git SHA and
  refuses a too-old `kamal-proxy` with a one-line remedy (`kamal proxy reboot`). We borrow the
  single build-push-boot command and the "too old, run X" error. We differ: Brine keeps a recorded
  operation on the host, and pins by digest, not tag.
- **Dokku**: upgrades are an `apt` package whose plugins run `install` triggers that migrate their
  own state in place. No re-provision ever. We borrow "upgrade migrates in place, idempotently".
  Dokku builds on the server (`git push`); Brine keeps building on the client.
- **flyctl / Railway CLI**: goreleaser binaries per OS/arch on every tag, `fly version upgrade`
  self-updates. We borrow tag-per-version releases and a client that knows where to fetch a
  matching host binary.
- **goose**: embedded, numbered migrations. We copy the shape (ordered steps, one transaction each)
  but not the dependency: the store already versions itself through `PRAGMA user_version`, and goose
  would add a second version table that the store's exact-catalog check would have to learn.
- **Our own rehearsal harness** (`/work/reports/brine/vps-reenroll/rehearsal/harness/`): QEMU +
  Debian 13 genericcloud + cloud-init + a throwaway-CA fixture registry already enrolls, deploys,
  upgrades and rolls back in minutes. The smoke test productizes it instead of starting over.

## Threat Model & Non-Goals

In scope: one owner, one production host (vps, amd64) and one disposable test host (Pi, arm64);
agents hold the restricted deploy key and, on the owner's machines, the owner's admin SSH. Failures
we design for: an upgrade that errors or whose process is killed midway (including a reboot), a
host left with an operation in flight, a client older or newer than its host, a bad or tampered
release binary.

Non-goals (reviewers should not ask for machinery here):

- Supporting a client and host on different versions. One version, exact match, and the mismatch
  error names the command that fixes it. No negotiation.
- Upgrades started by the deploy key, or implied by an app deploy. Replacing the host binary is a
  root action over the pinned admin transport (D1, D7, D8), always its own command.
- Migrating from schemas older than the oldest enrolled host. Migrations start at 38. Once every
  host is past a step, older steps are squashed into the baseline.
- Downgrades after new writes. Rollback is automatic only inside an unfinished upgrade. Afterwards,
  go forward.
- Zero-downtime control plane, multi-host, server-side builds, release signing keys or notarization.
- Changing enrollment-owned host files (units, SSH policy) through an upgrade. A release that needs
  that is out of scope for this plan and gets its own design.
- Making `enroll --undo` work on drifted hosts. With in-place upgrades nothing needs re-enrollment.

## Design

### 1. In-place host upgrade

`brine upgrade --target NAME [--admin DEST]` on the client:

1. Uses the same pinned admin transport and admin selection as `brine permissions`
   (`internal/enroll/permissions_client.go`). Nothing new is stored in the target file.
2. Gets the host binary: by default the release asset for the client's own version and the host's
   architecture. Before upload the client checks it against the release's `SHA256SUMS` and verifies
   the GitHub build attestation and receipt (`docs/releases.md` already describes both). The host
   rechecks the SHA-256 the client sends. `--host-binary PATH` takes a local build; its identity is
   the VCS revision and dirty flag from `debug.ReadBuildInfo`, which `brine version` reports beside
   the version string, so two builds of the same `-dev` version are told apart.
3. Uploads it to a staging path over admin SSH and runs `STAGED host upgrade` as root. The **new**
   binary drives the upgrade, so no old version needs to know how.

`brine host upgrade` on the host is a small state machine with a durable record
(`/var/lib/brine/upgrade.json`, root-owned, fsynced, written before anything else changes). Running
the same command again, after an error, a kill or a reboot, reads the record and either finishes or
rolls back. Steps:

1. **Fence.** Take the enrollment lock, then close the admission marker. Wait, bounded (default
   10 minutes), for an exclusive store lock, then list unfinished operation rows under that lock.
   A row whose worker died at the closed gate (journalled just before it closed) is not waited on.
   If any rows remain unfinished at the deadline, reopen admission and refuse with their IDs and the
   exact `brine status --operation` / reconcile command for each.
2. **Stage.** Checkpoint the WAL (`wal_checkpoint(TRUNCATE)`) under the exclusive lock, `VACUUM INTO`
   a staged copy, migrate the copy as the runner user, and run the store's own open-time checks on
   it. Copy the current binary to `brine.prev` and keep the original store file as `control.db.prev`.
3. **Publish.** Rename the staged binary and the migrated store into place (same directory, runner
   ownership and modes preserved, stale `-wal`/`-shm` removed, directory fsynced). Lock files keep
   their inodes; they are never copied or replaced. The record names each step as it completes.
4. **Verify, still fenced.** `host init-store --check` as the runner, then a fresh restricted login
   with the pinned deploy key must report the new build identity. Only then reopen admission, and
   then run one store-backed restricted read (`brine status`), since `ping` bypasses the runtime
   factory. A failure there closes admission again and rolls back.
5. **Rollback** (any failure in 2–4, or a retry that finds the record mid-publish) restores
   `brine.prev` and `control.db.prev` the same way, checks them as in step 4, reopens admission and
   exits non-zero naming the failed step. The record is deleted only after a verified coherent pair.

Apps keep running: no Podman unit or Caddy generation is touched. The promise is **no planned app
restarts**. A restart that happens anyway during the pause (a crash, a reboot) of an app or replica
whose start goes through a gated Brine permit fails until admission reopens; the smoke test covers
exactly that case.

**Store migrations** live in `internal/store/migrate.go`: an ordered list of Go steps, each in one
transaction that also sets `PRAGMA user_version` (no second version table, so no goose). Migrations
preserve every row; nothing is expired or dropped by a migration, so release history, recovery
evidence and client resume journals that point at a plan keep resolving. Every PR that raises
`SchemaVersion` adds its step. Tests: a committed populated v38 fixture (releases with a previous
release, a `recovery_required` record, a retained plan, data still in the WAL) is migrated and
rolled back, and the real CLI then reads current and previous releases and the recovery record. A
test-only step 38 → 39 runs through the same path in CI so the machinery is exercised before the
first real schema change ships.

Deleted: `docs/runbooks/operator-update.md`, the "enroll a fresh target to change schema" text in
`docs/releases.md`, and re-enrollment as an upgrade path.

### 2. Tagged release binaries

- Drop the `-dev` suffix. The existing "Prepare 0.1.x" version bump PR becomes the release. The main
  CI run for that merge commit, after its required jobs pass, builds and publishes in the same
  workflow: `gh release create v0.1.x --target <green SHA>` with the four binaries, `SHA256SUMS`,
  receipt and attestation. No separate tag-push workflow (a tag pushed with `GITHUB_TOKEN` would not
  trigger one anyway). `release.yml` is folded into `ci.yml` and deleted.
- Keep `scripts/build-release.sh` (pinned Go, `-trimpath`, receipt, checksums, attestation).
- **Release gate change:** drop the second fresh-runner rebuild and compare, and the build-only
  manual dispatch. Reproducibility is checked locally when the build script changes. This is a
  deliberate loosening of the gate in `docs/releases.md`, justified by zero users and attestation.
- **First tag:** `docs/releases.md` holds publication behind an owner-approved first tag. The
  owner's ask, relayed by the managing chat on 2026-12-05, asks for tagged release binaries; the
  approval report for this design names the first tag explicitly so the owner sees it.
- Install: `gh release download` or `go install github.com/ShaulLavo/brine/cmd/brine@v0.1.x`.

### 3. One-command app deploy

`brine deploy --yes` already owns the idempotency key, resume, wait and no-op handling, and the
executor checks routed HTTPS health before commit. Step one is teaching it: the guide and the deploy
skill lead with `brine deploy` instead of plan → key → apply → poll.

**Build mode.** `brine.toml` gains an optional `[build]` table (`context`, `dockerfile`,
`repository`, for example `ghcr.io/shaullavo/maple`). With it, `brine deploy`:

1. Probes the host version first (below). On a mismatch it stops and prints the exact
   `brine upgrade --target NAME` or `install brine vX` command. Deploy never upgrades.
2. Builds with one builder, `podman build --platform <host platform>`, tags by git SHA, pushes with
   the local Podman login and reads the pushed manifest digest.
3. Writes a resolved spec (the same TOML with `image = "repo@sha256:…"`) and feeds that file to the
   existing deploy engine, since the host reparses the TOML it receives. The digest is persisted in
   the client resume journal, so a retry reuses it instead of rebuilding. The file on disk is not
   rewritten.
4. A rerun with an unchanged resolved spec and digest is the engine's existing no-op.
5. Prints the committed outcome (operation ID, digest, routed health from the host). An optional
   client-side HTTPS request to each domain is reported separately and never changes the outcome.

**Version probe.** A fixed probe that reads the version from the v1 `ping` response without the
strict current-protocol decoder, so an older or newer host still yields a usable mismatch message.

**Private pulls.** The runner's Podman pull gets `--authfile` pointing at a root-managed,
runner-readable auth file (`internal/podman/podman.go` pull adapter). `brine host registry-login
REGISTRY` over the admin transport writes it with Podman's `--password-stdin` login flow. Agents
rotate it, like other Brine-managed secrets. This is a new admin command, not a `permissions`
action, because D8 keeps secret values out of the permissions path; D8 gets a one-line amendment.

**Allowlists once.** `brine permissions` accepts a domain suffix entry (`*.shaulavo.dev`), added
once per host, so a new app under the owner's domains needs no further admin call. Wildcards are
refused today; this adds exactly one suffix form, one path for enrolled and new hosts alike.

**First persistent deploy.** The existing backup-credentials input on `deploy` is part of the Maple
gate, so a fresh persistent app goes from repo to live in the one command.

### 4. Smoke deploy in CI

`integration/smoke/` (build tag `smoke`) plus `scripts/smoke-vm.sh`, adapted from the rehearsal
harness but with no `/work` paths or local archives: a pinned Debian 13 genericcloud image (by
digest), a cloud-init seed, a synthetic fixture app built in the job, a throwaway-CA registry on the
runner, the baseline Brine from the latest release (pinned) and the PR build from the existing CI
binary artifact. The job enables `/dev/kvm` and fails loudly if it is absent.

Legs: enroll with the release → deploy the fixture → `brine upgrade` to the PR build (with a
persistent app restarted mid-pause) → `brine deploy` a changed image → config change → rollback →
`enroll --undo`.

It runs on hosted `ubuntu-24.04` for PRs that touch Go code, the harness or workflow inputs, and is
part of the aggregate required gate. Positive control: reverting #256 locally must fail the
`enroll --undo` leg. #254 keeps its deterministic checkpoint-lock test; the smoke test does not try
to reproduce that race. The Pi stays the arm64 check before a release that touches host code,
driven by the same script with an SSH target.

### 5. Ceremony we cut

| Today | After |
| --- | --- |
| Host upgrade = plan doc, Sol review, rehearsal, booked window | `brine upgrade --target vps`; tell Relay first |
| `-dev` versions, no tags, owner-gated first release | Version bump PR = tagged release |
| Dual-runner reproducible rebuild per release | Single build with checksums and attestation |
| Manual idempotency key, apply, poll, same-key recovery | `brine deploy` (exists today) owns them; `plan`/`apply` stay for tools |
| Image built, pushed and pinned by hand | `[build]` in `brine.toml` |
| Physical drill as the only end-to-end evidence | Smoke VM on every Go PR; Pi before host-code releases |
| Hand-built loopback registry with private CA | Registry auth file |
| `permissions` call per new domain | One suffix entry per host |

Kept: plan-before-apply inside the engine, the restricted deploy key, recorded operations,
`recovery_required`, and the admission fence. They are what make a one-command deploy safe to hand
to an agent.

### 6. Decisions and docs that change

- New D17 "Brine upgrades in place": binary and store move forward together through
  `brine upgrade`; re-enrollment is never an upgrade path.
- D8 amendment: `host registry-login` is an admin command carrying a secret value; `permissions`
  accepts one domain suffix form.
- `docs/releases.md` rewritten around publish-on-bump; `docs/CONTRACTS.md` gains the
  version-mismatch error row (checked by `TestDocumentedErrorCodes`).
- `docs/status.md` updated as each slice lands.

## PR slices

One PR each, reviewed independently, merged on green CI (and the smoke job from slice C on). Slices
D and F change host behaviour and merge only after Relay reports its vps window done.

- **A. Teach the existing deploy.** Guide, `docs/status.md` and the deploy skill reference lead with
  `brine deploy --yes`. Docs only.
- **B. Release binaries.** Version scheme, publish in main CI, delete `release.yml`, build identity
  in `brine version`, README install.
- **C. Smoke VM.** Harness in repo, CI job in the aggregate gate, fixture app and registry, against
  current behaviour (no upgrade leg yet).
- **D. Store migrations + `brine upgrade`.** Migration runner, v38 fixture, test-only step, durable
  upgrade record, kill-point tests, client command, version probe, mismatch error row; delete the
  runbook. Smoke adds the upgrade leg.
- **E. Private pulls and suffix allowlist.** Auth file, `host registry-login`, D8 amendment.
- **F. `[build]` mode for `brine deploy`.** Then move Maple off the loopback registry (the Maple gate).

## Verification gates

- Slice D: populated-fixture migrate and rollback with CLI reads; kill the updater at each recorded
  step and prove a rerun finishes or rolls back to a coherent pair; a migration error rolls back; a
  persistent app restart during the pause fails closed and succeeds after reopen.
- First real upgrade: vps from 0.1.76-dev to the first tagged release with `brine upgrade`, a
  one-second HTTPS probe on Maple and the relay hostnames running throughout (expect zero failed
  probes), done in under five minutes.
- Slice F: from the Maple repo, one `brine deploy --target vps --yes` builds, pushes, deploys and
  reports the live URL; a second run with no source change is a no-op.
