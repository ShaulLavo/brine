# Release binaries

The version bump is the release. `cli.Version` in `internal/cli/root.go` is a plain
`MAJOR.MINOR.PATCH` value with no `-dev` suffix. When main CI passes on a commit
whose version has no GitHub release yet, the same `ci.yml` run publishes it as
`v<version>`.

The owner approved `v0.1.77` as Brine's first tagged release on 2026-12-05.
It is published by main CI on the merge commit of the PR that introduced this
flow. Every later "Prepare 0.1.x" version bump publishes the same way.

Releases stay rare: cut one about weekly, or when a consumer needs a fix. Before
1.0 every release is a patch bump (`0.1.77`, `0.1.78`, ...). Feature PRs never
change the version.

## Artifacts

| Artifact | Use |
| --- | --- |
| `brine-linux-amd64` | Linux amd64 client and enrolled host binary |
| `brine-linux-arm64` | Linux arm64 client and enrolled host binary |
| `brine-darwin-amd64` | macOS Intel client only |
| `brine-darwin-arm64` | macOS Apple Silicon client only |
| `THIRD_PARTY_NOTICES.txt` | Licence and notice texts of the Go standard library, every module the binaries link, and code ported into Brine (`third_party/`) |
| `receipt.json` | Source commit and tree, version, tag, Go version, and each binary's SHA-256 and size |
| `SHA256SUMS` | Checksums of the four binaries, the notices and the receipt |

macOS binaries do not provide the Linux host runtime. They have no Apple
signing or notarization. Cross-compilation is not runtime support evidence.

`scripts/build-release.sh` builds all four with the exact Go version in
`mise.toml`, `CGO_ENABLED=0`, `-trimpath`, stripped debug sections, read-only
modules and required VCS stamping, from a clean checkout including ignored
files. It checks each binary's format, architecture, toolchain, source commit,
clean VCS flag and commit time. The native Linux binary must report the
checked-out version and `source` `<version>+<commit>` from `brine version --json`.

`THIRD_PARTY_NOTICES.txt` is the checked-in file at the repository root, copied
byte for byte. `go test ./tools/ci` regenerates it from `go list -deps` for all
four targets and fails when it is stale, so every release commit has passed
that check. After a dependency change, regenerate it with
`BRINE_UPDATE_NOTICES=1 go test ./tools/ci -run TestThirdPartyNotices`.

## Source identity

`brine version` prints the version and the source it was built from: the
version plus the Git revision Go stamped into the binary. Client and host
binaries match when their `source` is equal. A binary built from a modified
tree, or without a revision stamp, claims no source. `--json` reports
`source: null` with the `revision` and `modified` facts. A `go install` of a
module version records no revision, so it never matches a release host. Install
release assets instead.

## How a release is published

1. A "Prepare 0.1.x" PR bumps `cli.Version` by one patch, for example to `0.1.78`.
2. The PR merges and main CI runs on the merge commit.
3. After every required job passes, the `release` job runs `release.ts decide`.
   It publishes only if this push changed `cli.Version`, compared with the push
   base (`github.event.before`). A later push that still carries the same
   version never takes the tag, and an unreadable push base refuses. If the
   version already has a published release, it stops. If a draft release with
   that tag name exists, a `v<version>` tag exists at another commit, or a
   lookup fails, it refuses.
4. Otherwise it builds once with `scripts/build-release.sh`, attests the seven
   files with GitHub build provenance, and runs `release.ts publish`. That
   verifies the files against the clean checkout, rechecks the bump, the
   releases and the tag, and runs `gh release create v<version> --target <commit>`
   once, always at the bump commit's exact SHA.

If the bump commit's CI fails, that version is not released by later pushes.
Fix the failure, then merge a new patch bump. Each commit's release job has its
own concurrency group, so a newer push never cancels a pending bump. GitHub may
refuse to create the tag at an older bump commit whose `.github/workflows` files
differ from `main`'s, because the workflow token cannot create refs that change
workflows. There is no fallback to another commit: bump again.

Only the `release` job gets `contents`, `id-token` and `attestations` write
permissions.

### Interrupted publish

`gh release create` with assets first creates a draft release, uploads the
files, then publishes it. If an upload fails, `gh` may delete its own draft;
if the run is killed or times out, the draft can stay behind. The tag lookup
does not see drafts, so `decide` and `publish` also list the releases and stop
with an inspect-by-hand message when any release, draft or published, has the
tag name. Recovery is manual: inspect the draft's assets against a fresh build
of the bump commit, then delete the draft or publish it by hand before any
rerun. Brine's scripts never upload over, edit or delete a release, and never
retry creation.

### Release gate

Each release is a single CI build with checksums and a GitHub attestation. The
earlier gate also rebuilt on a second fresh runner and compared bytes. That
check is dropped on purpose, because Brine has no users yet and the attestation
binds each file to this workflow and commit. Reproducibility is still checked,
locally, whenever a PR changes the build script (below).

### Stop publication

Publication is the `publishReleases` constant in `scripts/release.ts`, now
`true`. Setting it `false` in a reviewed PR stops publication from later
commits: the `release` job then only reports that publication is off, builds
nothing and makes no GitHub API read. The checked-in switch cannot stop someone
rerunning an older commit's CI run that had publishing on, because a rerun uses
that commit's own copy of the script. Its other checks still apply: a version
that is already released, a draft or a tag elsewhere refuses.

## Check reproducibility locally

Run this when a PR changes `scripts/build-release.ts`, `scripts/build-release.sh`,
the Go pin or build flags. Use a clean Linux amd64 checkout with no ignored
files, the pinned Go and Bun from `mise.toml`, and caches outside the checkout.
On the development PC those belong under `/work`.

```sh
export GOTOOLCHAIN=local
export GOCACHE=/work/cache/go-build
export GOMODCACHE=/work/cache/go/pkg/mod
export TMPDIR=/work/tmp
bash scripts/build-release.sh /work/tmp/brine-release-first
GOCACHE=$(mktemp -d /work/tmp/brine-gocache-XXXXXX) bash scripts/build-release.sh /work/tmp/brine-release-second
bun scripts/release.ts compare /work/tmp/brine-release-first /work/tmp/brine-release-second
```

Both output directories must not exist yet, and their parent must exist. A
build error, source change or interruption removes the partial output. The
helper never deletes an existing directory. Remove the build directories and
the second cache when you are done.

## Install and verify a release

Download a binary with its receipt and checksums, and verify the attestations
before trusting the checksums. For Linux amd64:

```sh
gh release download v0.1.77 --repo github.com/ShaulLavo/brine --pattern brine-linux-amd64 --pattern receipt.json --pattern SHA256SUMS
commit=$(gh api --hostname github.com repos/ShaulLavo/brine/commits/refs/tags/v0.1.77 --jq .sha)
for file in brine-linux-amd64 receipt.json SHA256SUMS; do
  gh attestation verify "$file" --repo ShaulLavo/brine --hostname github.com \
    --cert-identity https://github.com/ShaulLavo/brine/.github/workflows/ci.yml@refs/heads/main \
    --deny-self-hosted-runners --source-ref refs/heads/main --source-digest "$commit"
done
sha256sum --ignore-missing -c SHA256SUMS
chmod +x brine-linux-amd64 && ./brine-linux-amd64 version
```

Use `gh` 2.102.0 or later: older releases could match `--signer-workflow`
against another workflow of the same repository, and the exact
`--cert-identity` above avoids that flag altogether. The flags require the
provenance to name the `ci.yml` workflow, a build of `main` on a GitHub-hosted
runner, and the commit the tag points to. Check that `receipt.json` records that
same commit, the version and the binary hash, and that `brine version` prints
`source <version>+<commit>`. Attestations use GitHub OIDC, not a held signing
key. A matching checksum alone does not prove who built the file.

## Upgrade a host

`brine upgrade --target NAME --admin DEST` installs the client's own release on
the host and migrates the control store in place, with automatic rollback if
the upgrade fails before it commits. It downloads and verifies the host binary
the same way as above, so it needs a logged-in `gh`. `--host-binary PATH` uses a
local build from a clean checkout instead. See the
[in-place host upgrade contract](CONTRACTS.md#in-place-host-upgrade). Connected
commands refuse a host that runs another build and print that command.

There is no downgrade. Once an upgraded host has accepted writes, fix forward
with a newer release. Application rollback changes the app release only. It
leaves application data and the control store intact.
