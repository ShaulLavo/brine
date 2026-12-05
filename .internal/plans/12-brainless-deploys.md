# 12. Brainless deploys and upgrades

Status: **Draft for review.** Written 2026-12-05 on the owner's ask: "Why is brine so hard to deploy to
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
we design for: an upgrade interrupted midway, a migration that errors, a host left with an
operation in flight, a client older or newer than its host, a bad release binary.

Non-goals (reviewers should not ask for machinery here):

- Supporting a client and host on different versions. One version, exact match, and the mismatch
  error names the command that fixes it. No negotiation.
- Upgrades started by the deploy key. Replacing `/usr/local/bin/brine` replaces the forced command,
  so it stays an admin action (D7). The admin key is the owner's normal SSH login.
- Migrating from schemas older than the oldest enrolled host. Migrations start at 38. Once every
  host is past a step, older steps are squashed into the baseline.
- Downgrades after new writes. Rollback is automatic only inside a failed upgrade, from the
  pre-upgrade store copy. Afterwards, go forward.
- Zero-downtime app deploys, multi-host, server-side builds, release signing keys or notarization.
- Making `enroll --undo` work on drifted hosts. With in-place upgrades nothing needs re-enrollment.

## Design

### 1. In-place host upgrade

`brine upgrade --target NAME` on the client:

1. Reads the target file's admin destination (new `admin` field written by `enroll`; `--admin DEST`
   for targets enrolled before this lands).
2. Gets the host binary: by default the release asset for the client's own version and the host's
   architecture, checked against that release's `SHA256SUMS`; `--host-binary PATH` for local builds.
   The client's own version is the version installed, so client and host end up equal.
3. Uploads it over admin SSH and runs `NEW_BINARY host upgrade` as root. The **new** binary drives
   the upgrade, so no old version needs to know how.

`brine host upgrade` on the host, all under the existing admission marker and lock:

1. Closes admission and waits, bounded (default 10 minutes), for in-flight operations to reach a
   terminal state. If any are still running it reopens admission and refuses with their IDs.
2. Copies the store with `VACUUM INTO` beside it and keeps the old binary as `brine.prev`.
3. Installs the new binary, applies store migrations as the runner, then re-applies the
   enrollment's idempotent host files (units, SSH drop-in, enrollment record hashes) for the new
   version. Enrollment changes therefore ship through upgrades too.
4. Runs `host init-store --check` and a restricted `ping`, then reopens admission.
5. On any failure from step 3 on, it restores `brine.prev` and the store copy, reopens admission
   and exits non-zero with the failing step. Apps keep running throughout: no Podman unit or Caddy
   generation is touched, only the Brine control plane pauses.

Migrations live in `internal/store/migrate.go` as an ordered list of Go steps (SQL plus optional
data fixups), each in one transaction that also sets `user_version`. Unapplied plans are dropped by
the migration that changes the plan format, since plans are short-lived. Every PR that raises
`SchemaVersion` must add its step; a test builds the previous schema's baseline from the previous
release tag's catalog and migrates it, and the smoke test upgrades from the latest release.

Deleted: `docs/runbooks/operator-update.md`, the "enroll a fresh target to change schema" text in
`docs/releases.md`, and re-enrollment as an upgrade path.

### 2. Tagged release binaries

- Drop the `-dev` suffix. The existing "Prepare 0.1.x" version bump PR becomes the release: when it
  merges green, `release.yml` tags `v0.1.x` and publishes the four binaries, `SHA256SUMS` and the
  attestation. The owner's ask covers the first tag and the four-platform matrix.
- Keep `scripts/build-release.sh` (pinned Go, `-trimpath`, receipt, checksums, attestation). Drop the
  second fresh-runner rebuild and compare, and the build-only manual dispatch: reproducibility is
  checked locally when we change the build script, not on every release.
- Install: `gh release download` or `go install github.com/ShaulLavo/brine/cmd/brine@v0.1.x`. The
  README states both.

### 3. One-command app deploy

`brine deploy [DIR] --target NAME --yes` from an app repo:

1. Reads `brine.toml`. A new optional `[build]` table names `context`, `dockerfile` and `repository`
   (for example `ghcr.io/shaullavo/maple`). Without `[build]`, `image` must stay digest-pinned as today.
2. Checks the host version with `ping`. If the host is older and the target has an admin destination,
   it runs the upgrade above first and says so; if the host is newer, it refuses with
   `install brine v0.1.x`.
3. Builds with the local `podman build` or `docker buildx build` for the host's platform, pushes
   with the local engine's login, and reads the pushed manifest digest. The pinned reference goes
   into the plan; the file on disk is not rewritten.
4. Runs the existing deploy chain (data preparation, initialization, release) with an idempotency key
   it generates and journals itself, waits for a terminal operation, then requests each domain over
   HTTPS and checks the health status. JSON output carries the operation ID, digest and URLs.

The registry must be readable by the host. Two changes remove the loopback-registry workaround:

- **Registry pull credentials.** The operator stores a read-only token per registry host
  (`brine permissions registry-auth HOST`, value on stdin) into a root-owned auth file the runner's
  Podman reads. Rotating it is agents' work, like other Brine secrets.
- **Allowlists set once.** `enroll` accepts initial `--allow-registry` and `--allow-domain *.suffix`
  so a new app under the owner's domains needs no `permissions` call.

The plan → apply → status commands stay as the lower-level API. The deploy skill teaches
`brine deploy` first.

### 4. Smoke deploy in CI

`integration/smoke/` (build tag `smoke`) plus `scripts/smoke-vm.sh`, built from the rehearsal
harness: boot Debian 13 genericcloud under QEMU/KVM with a cloud-init seed, run a throwaway-CA
registry on the runner, then drive the real CLI:

enroll from the latest release → deploy a fixture app → `brine upgrade` to the PR build → deploy a
changed image with `brine deploy` → config change → rollback → kill a run-op mid-flight and
reconcile → remove.

It runs on GitHub-hosted `ubuntu-24.04` (KVM is available on public-repo runners) for every PR that
touches Go code, and in about ten minutes. The Pi stays the arm64 check before a release that
touches host code, driven by the same script with an SSH target instead of a VM.

### 5. Ceremony we cut

| Today | After |
| --- | --- |
| Host upgrade = plan doc, Sol review, rehearsal, booked window | `brine upgrade --target vps`; tell Relay first |
| `-dev` versions, no tags, owner-gated first release | Version bump PR = tagged release |
| Dual-runner reproducible rebuild per release | Single build with checksums and attestation |
| Manual idempotency key, apply, poll, same-key recovery | `brine deploy` owns the key and the wait; `plan`/`apply` stay for tools |
| Physical drill as the only end-to-end evidence | Smoke VM on every Go PR; Pi before host-code releases |
| Hand-built loopback registry with private CA | Registry pull credentials |
| `permissions` call per new domain/registry | Allowlists given once at enroll |

Kept: plan-before-apply inside the engine, the restricted deploy key, recorded operations and
`recovery_required`. They are what make a one-command deploy safe to hand to an agent.

### 6. Decisions and docs that change

- New D17 "Brine upgrades in place": the host binary and store move forward together through
  `brine upgrade`; re-enrollment is never an upgrade path. D7 is unchanged (upgrade is an admin action).
- `docs/releases.md` is rewritten around tag-on-bump; `docs/CONTRACTS.md` gains the version-mismatch
  error row with its `install brine vX` / `brine upgrade` remedy (checked by `TestDocumentedErrorCodes`).
- `docs/status.md` lists `upgrade`, `deploy` build mode and the smoke job when each slice lands.

## PR slices

Each slice is one PR, reviewed independently, merged when CI and the smoke test (from slice B on)
are green. None changes 0.1.76 host behaviour that Relay relies on; slices C and D merge after
Relay's window closes.

- **A. Release binaries.** Version scheme, auto-tag on bump, slimmer `release.yml`, README install.
- **B. Smoke VM.** Harness in repo, CI job, fixture app and registry. First run targets current
  behaviour; it must catch #254 when reverted locally (positive control).
- **C. Store migrations + `brine upgrade`.** Migration runner at 38, `host upgrade` with automatic
  restore, client command, `admin` in target files, delete the runbook. Smoke adds the upgrade leg.
- **D. `brine deploy` build, push, pin, verify, auto-upgrade.** `[build]` spec table, HTTPS check.
- **E. Registry pull credentials and enroll allowlists.** Then move Maple off the loopback registry.
- **F. Docs and skill.** Rewrite `docs/guides/deploy-an-app.md`, `docs/releases.md`, `docs/status.md`
  and `~/.agents/skills/deploy/references/brine.md` around the two commands.

## Verification gates

- Slice C: migration test from the v38 baseline; smoke upgrade leg; forced failure after the binary
  swap restores the old binary and store and the host answers `ping` on the old version.
- First real upgrade: vps from 0.1.76-dev to the first tagged release with `brine upgrade`, a
  one-second HTTPS probe on Maple and the relay hostnames running throughout (expect zero failed
  probes; Brine's control plane pauses, apps do not), done in under five minutes.
- Slice D: from the Maple repo, one `brine deploy --target vps --yes` builds, pushes, deploys and
  reports the live URL; a second run with no source change is a no-op.
