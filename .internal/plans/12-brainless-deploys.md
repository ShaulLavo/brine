# 12. Brainless deploys and upgrades

Status: **Approved** (all slices) after three Sol review rounds (2026-12-05). Slice D approved after one narrow Sol check of section 1; its minor findings are folded in. Written on the owner's ask: "Why is brine so hard to deploy to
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

Registry credentials (slice E):

- Trusted: the registry origin, and whoever holds its TLS identity, with the credential that
  registry issued. A Basic registry receives the credential by design.
- Brine guarantees: its own resolver sends the credential only to the registry origin or a Bearer
  realm on that origin (Docker Hub: `auth.docker.io`), over HTTPS, and follows no redirect except a
  blob redirect, which drops the credential. Podman always gets an explicit `--authfile`. Before
  Podman uses a stored login (pull, manifest inspect, inventory's image check, the data mapping
  pull), the registry's `/v2/` challenge is checked again with the same realm rule and Podman does
  not run on a refusal. Quadlets carry `Pull=never`.
- Accepted residuals, not reviewer asks:
  - The plan-to-pull race. Podman pings and exchanges tokens itself. If the origin changes its realm
    between Brine's pre-pull check and Podman's own ping, Podman follows the origin.
  - Go's redirect rule inside Podman (net/http): a manually set Authorization header follows a
    redirect to the same host or a subdomain, on any port, including https to http.
  - A static, pre-exchanged token cannot be handed to Podman 5.4: auth.json has no field for it
    (containers/image v5.34), and `identitytoken` still makes Podman exchange the token at its own realm.
- Guidance, not enforcement: store read-only scoped tokens (a GHCR fine-grained token with
  `read:packages`, a Docker Hub read-only access token), never account passwords.
- If registry-origin compromise ever enters scope: Brine exchanges the token itself and pulls with
  `skopeo copy --src-registry-token`, so Podman never sees the long-lived secret. That adds a
  skopeo dependency and a second pull path, and pulls longer than the token lifetime need a retry.

## Design

### 1. In-place host upgrade

`brine upgrade --target NAME --admin DEST` on the client:

1. Uses the same pinned admin transport as `brine permissions`
   (`internal/enroll/permissions_client.go`). `--admin` is required, as it is there; nothing new is
   stored in the target file.
2. Gets the host binary: by default the release asset for the client's own version and the host's
   architecture. Before upload the client checks it against the release's `SHA256SUMS` and verifies
   the GitHub build attestation and receipt (`docs/releases.md` already describes both). The host
   checks the release provenance in section 2. `--host-binary PATH` takes a local build for test
   hosts; it is identified by its SHA-256, not by version.
3. Uploads it into a root-owned staging directory over admin SSH, passing the expected SHA-256. The
   host checks the staged bytes against it, then runs `STAGED host upgrade` as root. The **new**
   binary drives the upgrade, so no old version needs to know how.

**Compatibility identity.** Client and host match when their `source` is equal: the version string
plus the VCS revision from `debug.ReadBuildInfo`, the same on every platform. An empty revision is refused, so unstamped builds never match. Release builds and
`--host-binary` builds must come from a clean tree (no `vcs.modified`); a dirty build refuses to be
used as a host binary. The executable SHA-256 is separate and only verifies that the installed host
file is the artifact that was staged. The v1 `ping` request is frozen across future protocol
changes and its response gains optional `source` and `build` (executable hash) fields, decoded
tolerantly. `brine deploy` and every connected command compare `source`; an older host that
answers with a version only is a diagnostic fallback for the mismatch message, whose remedy is the
full `brine upgrade --target NAME --admin DEST` command. Enrollment's own `ping` caller moves to the same tolerant decoder.

`brine host upgrade` on the host is a small state machine with a durable record
(`/var/lib/brine/upgrade.json`, root-owned, fsynced, written before anything else changes). Running
the same command again, after an error, a kill or a reboot, reads the record and either finishes or
rolls back. Steps:

1. **Fence.** Take the enrollment lock and close the admission marker. Then take the existing
   exclusive admission flock (`internal/admission`) with a deadline (default 10 minutes); it waits
   out every shared lease held by running workers, readers and launches. Holding it, inspect
   unfinished operation rows once. If the flock deadline passes or rows remain unfinished, reopen
   and refuse with their IDs and the existing reconcile command for each. A launch accepted just
   before the marker closed is covered by this rule and has a test.
2. **Stage.** Under the exclusive flock: checkpoint the live WAL (`wal_checkpoint(TRUNCATE)`),
   `VACUUM INTO` a staged copy, migrate it as the runner, checkpoint and close it, and run the
   store's open-time checks on it. Make both rollback sources durable before anything moves:
   `brine.prev` (with its hash) and `control.db.prev`, fsynced with their directory. Record
   `publishing` durably. A failure or kill before this point only discards staging and reopens.
3. **Publish.** Rename the staged binary and the migrated store into place (same directory, runner
   ownership and modes, stale `-wal`/`-shm` removed, directory fsynced). Recovery from `publishing`
   restores both files, so individual renames are not journalled. Lock files keep their inodes;
   they are never copied or replaced.
4. **Verify, still fenced.** `host init-store --check` as the runner, and the installed binary run
   as the runner through the same dispatch entry point the forced command uses, answering a `ping`
   with the expected `source` and `build`. The forced command's path is fixed and unchanged, so this
   proves what a restricted login will run without the host needing the deploy key. Then record
   `committed` durably.
   Only after that is admission reopened. From `committed` on there is no rollback: a later
   failure (reopen, or the follow-up store-backed restricted read, since `ping` bypasses the runtime
   factory) is reported as a committed upgrade that needs diagnosis, because deploys may already
   have written to the new store. The client then does a real restricted login with the deploy key
   and reports it the same way; the host never waits on the client while fenced, so a client
   disconnect cannot hold the fence.
5. **Rollback** (any failure in `publishing`, or a retry that finds `publishing`) restores
   copies of `brine.prev` and `control.db.prev` (the backups survive until `rolled_back` is durable),
   checks the restored executable's SHA-256 against the record on the host, and then accepts a
   successful version-only `ping` from it (a pre-upgrade binary has no `build` field), records `rolled_back` durably, and only then reopens admission and exits non-zero
   naming the failed step. A retry that finds `rolled_back` or `committed` never touches the files
   again: it only reopens admission (and, for `committed`, runs the follow-up read). The record and
   backups are deleted after that. Tests kill the updater during restore and after a rollback has
   reopened admission.

Apps keep running: no Podman unit or Caddy generation is touched. The promise is **no planned app
restarts**. A restart that happens anyway during the pause (a crash, a reboot) of an app or replica
whose start goes through a gated Brine permit fails until admission reopens; the smoke test covers
exactly that case, and that an explicit start succeeds once the fence reopens.

**Store migrations** live in `internal/store/migrate.go`: an ordered list of Go steps, each in one
transaction that also sets `PRAGMA user_version` (no second version table, so no goose). Migrations
preserve every row; nothing is expired or dropped by a migration, so release history, recovery
evidence and client resume journals that point at a plan keep resolving. Every PR that raises
`SchemaVersion` adds its step. Tests: a committed populated v38 fixture (releases with a previous
release, a `recovery_required` record, a retained plan, data still in the WAL) is migrated and
rolled back, and the store's real retained-plan and release readers (`internal/store/releases.go`)
and the CLI then read current and previous releases and the recovery record. A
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
- Keep `scripts/build-release.sh` (pinned Go, `-trimpath`, receipt, checksums, attestation). The
  publish step refuses if the tag already exists at a different SHA.
- **Provenance check before root execution** (`brine upgrade`): the attestation must name this
  repository, the `ci.yml` workflow, a push to `main`, and the same SHA the tag points to; the
  receipt, `SHA256SUMS` and the binary must all agree. The host then rechecks the staged bytes.
- **Release gate change:** drop the second fresh-runner rebuild and compare, and the build-only
  manual dispatch. Reproducibility is checked locally when the build script changes. This is a
  deliberate loosening of the gate in `docs/releases.md`, justified by zero users and attestation.
- **First tag:** `docs/releases.md` holds publication behind an owner-approved first tag. Slice B
  lands with publication switched off; it is switched on only after the owner explicitly approves
  `v0.1.77` as the first tag (asked through the managing chat). `v0.1.77` is the smoke baseline. The
  first upgrade-capable release is the one that ships slice D (expected `v0.1.78`); the vps gate
  upgrades to that.
- Install: `gh release download` of the release asset. Not `go install …@version`: module-mode builds carry no VCS stamp, so they cannot match a release host.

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
3. Requires a clean build context (no uncommitted changes under `context`), then records the
   pushed digest in a small client build record keyed by target, app and git SHA, an identity known
   before building, so a retry with the same commit skips the build and push.
4. Produces the wire spec: the original TOML with `[build]` removed and
   `image = "repo@sha256:…"`, with files and schema references resolved against the original
   spec path. That goes through the existing deploy engine and its existing resume journal, since
   the host reparses the TOML it receives. The file on disk is not rewritten.
5. A rerun on the same commit reuses the recorded digest, so the engine sees identical input and
   returns its existing no-op. A rebuild of an unchanged tree on a new commit is a normal deploy.
6. Prints the committed outcome: operation ID, digest, and the routed HTTPS health the host already
   checks before commit.

**Version probe.** A fixed probe that reads the version from the v1 `ping` response without the
strict current-protocol decoder, so an older or newer host still yields a usable mismatch message.

**Private pulls.** One root-managed, runner-readable registry auth file is the single credential
source for both halves: the host's registry resolver (manifest and config fetch during planning
and deployment review, `internal/host/registry.go`) and the runner's Podman pull (`--authfile`,
`internal/podman/podman.go`, including the post-pull `manifest inspect`). Digest verification is
unchanged. `brine host registry-login
REGISTRY` over the admin transport writes it from bounded private stdin, using Podman's auth file
format. Agents rotate it, like other Brine-managed secrets. It is an admin command, not a
`permissions` action, because D8 keeps secret values out of the permissions path; D8 gets a
one-line amendment. Domains stay exact hostnames added with the existing `permissions` command.

**First persistent deploy.** The existing backup-credentials input on `deploy` is part of the Maple
gate, so a fresh persistent app goes from repo to live in the one command.

### 4. Smoke deploy in CI

`integration/smoke/` (build tag `smoke`) plus `scripts/smoke-vm.sh`, adapted from the rehearsal
harness but with no `/work` paths or local archives: a pinned Debian 13 genericcloud image (by
digest), a cloud-init seed, a synthetic fixture app built in the job, a throwaway-CA registry on the
runner, the baseline Brine from the latest release (pinned) and the PR build from the existing CI
binary artifact. The job enables `/dev/kvm` and fails loudly if it is absent.

Legs on one VM: enroll with the baseline release → deploy the fixture → `brine upgrade` to the PR
build (with a persistent app restarted mid-pause, then started explicitly) → `brine deploy` a
changed image → config change → rollback. A second, untouched enrollment with the PR binary on a
fresh VM runs `enroll --undo` (deploys change the store proof undo requires). Once slice E lands,
the baseline deploy pulls anonymously and every deploy after the upgrade requires credentials.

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

Kept: plan-before-apply inside the engine, the restricted deploy key, recorded operations,
`recovery_required`, and the admission fence. They are what make a one-command deploy safe to hand
to an agent.

### 6. Decisions and docs that change

- New D17 "Brine upgrades in place": binary and store move forward together through
  `brine upgrade`; re-enrollment is never an upgrade path.
- D8 amendment: `host registry-login` is an admin command carrying a secret value.
- `docs/releases.md` rewritten around publish-on-bump; `docs/CONTRACTS.md` gains the
  version-mismatch error row (checked by `TestDocumentedErrorCodes`).
- `docs/status.md` updated as each slice lands.

## PR slices

One PR each, reviewed independently, merged on green CI (and the smoke job from slice C on). Slices
D and F change host behaviour and merge only after Relay reports its vps window done.

- **A. Teach the existing deploy.** Guide, `docs/status.md` and the deploy skill reference lead with
  `brine deploy --yes`. Docs only.
- **B. Release binaries.** Version scheme, publish in main CI (off until the owner approves
  `v0.1.77`), delete `release.yml`, `source` identity in `brine version`, README install.
- **C. Smoke VM.** Harness in repo, CI job in the aggregate gate, fixture app and registry, against
  current behaviour (no upgrade leg yet).
- **D. Store migrations + `brine upgrade`.** Migration runner, v38 fixture, test-only step, durable
  upgrade record, kill-point tests, client command, frozen v1 ping with `source` and `build`, mismatch error row;
  delete the runbook. Smoke adds the upgrade leg.
- **E. Private pulls.** Shared auth file for resolver and pull, `host registry-login`, D8
  amendment; smoke registry denies anonymous reads.
- **F. `[build]` mode for `brine deploy`.** Then move Maple off the loopback registry (the Maple gate).

## Verification gates

- Slice D: populated-fixture migrate and rollback with CLI reads; kill the updater at each recorded
  step, during restore, after a rollback reopened admission and between `committed` and reopen, and
  prove a rerun ends with a coherent pair and never re-restores (a sentinel written after admission reopens survives the retry); rollback from the pre-slice-D binary accepts its version-only `ping`; a migration error rolls back; a launch accepted just
  before the fence is refused with its reconcile command; a persistent app restart during the pause
  fails closed and an explicit start succeeds after reopen.
- Slice E: a deploy against a registry that denies anonymous reads plans, pulls and runs.
- First real upgrade: vps from 0.1.76-dev to the first upgrade-capable release with `brine upgrade`
  (works from 0.1.76-dev because the new binary drives the upgrade and the old one only answers
  the version-only `ping`), a
  one-second HTTPS probe on Maple and the relay hostnames running throughout (expect zero failed
  probes), done in under five minutes.
- Slice F: from the Maple repo, one `brine deploy --target vps --yes` builds, pushes, deploys and
  reports the live URL; a second run on the same commit is a no-op without a rebuild.
