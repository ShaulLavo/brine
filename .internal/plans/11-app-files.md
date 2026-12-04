# Phase 11: Delivered app files

**Status:** Approved (owner request, 2026-12-04). Decision: [D15](../../docs/DECISIONS.md#d15-apps-receive-small-public-files-read-only-through-the-plan). Contract: [Delivered app files](../../docs/CONTRACTS.md#delivered-app-files). Unblocks the public relay switch
(app `waffle-relay`), whose distroless native image reads its config only from
`serve --config /etc/waffle-relay/relay.json`.

**Goal:** an app's `brine.toml` names small, non-secret files. Brine delivers each one into
the container, read-only, at an absolute path. The file content is part of the reviewed plan
and the release, so rollback restores it exactly.

## Existing code this builds on

- `spec` already reads client-side files for `[[databases]] schema`, through a
  directory-confined, symlink-refusing open (`readRelativeFile`). Host dispatch never opens
  client paths. Files reuse that reader and that boundary.
- Plan requests carry the raw spec plus derived metadata (`schema_artifacts`). Files add one
  more required field, `files`, carrying the bytes.
- `policy.Desired` is the canonical hash material. The store keeps the exact desired bytes of
  every plan, and every release references its plan. Putting file content into `Desired`
  binds it to `DesiredHash`, `ConfigHash`, the plan hash and the release record with no new
  tables. Rollback already plans from the target release's stored desired input.
- The planner already strips literal environment values from the plan's Quadlet payload and
  keeps only keys. Files get the same treatment: the plan keeps path and digest, not bytes.
- Quadlet units already mount database directories with `Volume=`.

## Threat model and non-goals

Brine's trust model holds: the owner and the owner's agents write the apps, and the deploy
key stays inside policy.

In scope:

- A client cannot place a file outside its own app or at a path the runtime or Brine owns.
  Bad paths are refused at the spec boundary and again when the unit is rendered.
- A file reaches only its own app. The host store is split per app, and a unit mounts only
  digests from its own desired input.
- The app cannot modify a delivered file. The mount is read-only and the inode is 0444,
  owned by the runner.
- File bytes the host stores cannot silently differ from the reviewed plan. Content is
  addressed by SHA-256, verified on every publish, and reported as drift in `status`.
- A client cannot read host paths through this feature. Only the client opens `source`.

Non-goals:

- **Secrets.** Files are public configuration. They appear in the control database, offline
  plan inputs and every retained plan. Never put a token, password or private key in one.
  Brine refuses any file containing a PEM private key block (`PRIVATE KEY-----`), so the
  TLS key case in P08-11 cannot slip into this path. Other secrets cannot be detected
  reliably, so the docs forbid them and point to `[secrets]`.
- Large or binary data. That belongs in the image or a database.
- Live reload. A file change is a new release and restarts the app. Nothing edits a file
  while the app runs.
- Host path mounts, writable files, templating and per-file mode/uid options.
- SELinux relabeling. Reference hosts run Debian without SELinux.

## Spec shape

```toml
[[files]]
path = "/etc/waffle-relay/relay.json"   # absolute path in the container
source = "relay.json"                    # relative to the directory holding brine.toml
```

- Exactly `path` and `source`. At most 16 entries.
- `source`: the same clean, relative, symlink-free rule as schema files. It is a client-side
  name only and is not hash material, so renaming the local file changes nothing.
- `path`: absolute and canonical (`path.Clean(p) == p`, so no `.` or `..`), at most 1024
  bytes, characters `[A-Za-z0-9._@+-]` and `/`, and not `/`. It may not equal or nest under
  or over another file or any `[[databases]] mount_path`. Reserved runtime paths refuse:
  `/proc`, `/sys`, `/dev`, `/run/secrets` (Podman secret mounts, which P08-11 will use),
  `/run/.containerenv`, `/etc/hosts`, `/etc/hostname`, `/etc/resolv.conf`.
- Limits: 64 KiB per file, 128 KiB per app. Every plan request carries the bytes inline under
  the dispatcher's 2 MiB request bound. Every plan stores them in its desired row, and each
  plan's 16 MiB decision-input document holds the committed desired input of every app on the
  host, so about a hundred apps at the cap still fit. Config files are small; a TLS chain fits
  easily. Anything larger belongs in the image.

## Wire and hash material

- Client: `spec.ParseFile` reads each `source` and attaches content.
- Plan request: required `files` array of `{"path", "content"}` (content is base64). The host
  matches it exactly against the declared paths, recomputes SHA-256, applies the size limits
  and the private-key refusal. Client and host upgrade together. There is no fallback for an
  older client.
- `policy.Desired.files`: sorted by path, each `{path, sha256, content}`. The field is
  `omitempty`, so existing desired bytes and hashes of apps without files do not change.
- Plan output: the Quadlet payload keeps `path` and `sha256` and drops `content`. The typed
  diff gains `files` entries `{path, from, to}` with digests, like secrets. JSON and human plans
  show path and short digest.
- Deploy resume identity includes file digests, so a changed file never resumes an old plan.

## Storage and integrity on the host

- Store: `/home/brine/.local/share/brine/files/<app>/<64 hex>`. Directories are 0700 and
  owned by the runner. Files are 0444. Each entry is written to a temporary file, fsynced,
  then published without replacing anything, and the directory is fsynced after.
- An existing entry is reread and hashed on every publish. A wrong entry is replaced
  atomically from the desired bytes. The control database is the source of truth and the
  store is a cache of it.
- Unit: `Volume=<store>/<app>/<hex>:<path>:ro`. Rootless Podman maps the runner to container
  root (or to the app uid under `keep-id`), so a 0444 inode is readable by any container
  user, including distroless `65532`. Bind mounts check permissions on the mounted inode,
  not on the 0700 host parents. Podman creates the missing mount point in the image.
- The path in the unit contains the digest. The unit hash therefore binds file identity, and
  existing unit drift checks cover a changed reference.
- Stateless removal refuses units with `Volume=` lines. Store mounts, read-only and under the
  fixed store prefix, are exempt.

## Lifecycle

- **Deploy:** `stage_unit` publishes the files, then stages the unit. No new step names, so
  recovery and resolution step tables stay unchanged.
- **Commit:** after the release commits, the app directory is pruned to the digests of the
  new release and the previous release. Automatic compensation reinstalls the previous unit,
  so its files must stay. Pruning is best effort; a failure leaves a small orphan that the
  next commit removes.
- **Rollback:** `brine rollback --release R` plans from R's stored desired input, which holds
  the bytes, and republishes them. Any retained release can be restored exactly, even after
  its files were pruned.
- **Start and restart:** `start_unit` republishes the committed release's files before
  starting. Restart is the repair path for file drift.
- **Remove:** stateless removal deletes `<app>/` after the unit is removed.
- **Drift:** inventory reports each app's store entries with their measured hashes. `status`
  adds `files` to `drift.fields` when a digest referenced by the current release is missing
  or its content differs. Plan hashes don't include this observation, and a drifted store
  doesn't block planning, because the next publish repairs it.

## Generic mechanism and P08-11

P08-11 delivers TLS certificate and key files. The `[[files]]` shape, path rules, overlap
checks, plan diff and rollback binding are the shared part. P08-11 adds one more source
kind per entry, `secret = "<reference>"` (exactly one of `source` or `secret`). It renders as
Podman `Secret=<version>,type=mount,target=<path>` and binds the immutable secret version
like `[secrets]` does today. Public material (the certificate chain) can use `source`. The
private key must use `secret`; the PEM private-key refusal above enforces that split.

## Prior art

Reference clones are in `/work/projects/references/` (`compose-spec`, `podman`, `fly-docs`).

- **Compose `configs`** (`compose-spec/08-configs.md`): a file mounted read-only, default
  mode 0444, separate from `secrets`. We borrow the split between configs and secrets and
  the 0444 default. We drop per-service `uid`/`gid`/`mode` overrides; 0444 already serves
  any uid.
- **Kubernetes ConfigMap:** `immutable: true` and `subPath` single-file mounts. A subPath
  mount never sees updates, so a change needs a new object and a pod restart. That is
  Brine's model too: a content-addressed entry is never edited, a change is a new release,
  and a restart is expected. ConfigMaps also cap size (1 MiB, an etcd limit). We cap lower
  because bytes ride inside every plan.
- **Nomad `template`/`artifact`:** `artifact` verifies a fetched file with a `checksum`.
  `template` re-renders and uses `change_mode` to signal or restart. We take the checksum
  binding, but the client supplies the bytes and Brine fetches nothing. We drop live
  re-rendering on purpose (non-goal).
- **Fly.io `[[files]]`** (`fly-docs/reference/configuration.mdx`): `guest_path` plus exactly
  one of `local_path`, `raw_value` or `secret_name`. The shape is close to ours. We use
  `path`/`source` and reserve a later `secret` kind for P08-11. We don't support inline
  `raw_value`, which keeps one source of truth on disk next to `brine.toml`.
- **Podman Quadlet** (`podman/pkg/systemd/quadlet/quadlet.go`, `handleStorageSource`):
  only a source starting with `/` (or `.`) is a bind path. `%h` would read as a named volume,
  so the unit must carry the absolute store path.

## Tasks

- [x] **P11-01** Spec, wire, desired, plan, store, unit, lifecycle and drift as described above.
  **Acceptance:** spec refusals (path, overlap, reserved, size, private key, symlink); plan
  hash changes with content; old desired hashes unchanged; render mounts read-only; publish,
  repair, prune and remove on a real filesystem; executor stages files before the unit and
  republishes on start; status reports `files` drift.
- [ ] **P11-02** Physical drill on the Pi (D3): deploy a distroless fixture running as uid
  65532 that reads a delivered file, change it, roll back, and confirm exact bytes each time.
