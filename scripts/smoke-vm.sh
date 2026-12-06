#!/usr/bin/env bash
# Enroll with the release baseline, upgrade in place to the Brine binary under
# test, then deploy, roll back and undo with it on disposable Debian 13 VMs.
# Usage: scripts/smoke-vm.sh [LINUX_AMD64_BRINE_BINARY]
# Without a binary it builds this checkout, which must be clean so the binary
# claims a source. Needs KVM, QEMU, Docker, OpenSSH and Go. The base image and
# the baseline release are cached in BRINE_SMOKE_CACHE.
set -euo pipefail

image_build=20261130-2678
image_name=debian-13-genericcloud-amd64-$image_build.qcow2
image_url=https://cloud.debian.org/images/cloud/trixie/$image_build/$image_name
image_sha512=f5bb8e84eb2b99de53f38b2cfaad68364bdcebace3007235c367678f03b628d18b09fc20ee214c25c85a6f3e6eb4cdb68fce9978337e8939ca1f35d76ecf8407
# The upgrade leg starts from this release. Its SHA-256 is from the release's
# attested SHA256SUMS.
baseline_version=0.1.77
baseline_url=https://github.com/ShaulLavo/brine/releases/download/v$baseline_version/brine-linux-amd64
baseline_sha256=12793a41d74e00d89ef4f6b0dfa611ed3dbac110bf19b3e518da610f7ab2a717

fail() {
  printf '::error::%s\n' "$*" >&2
  exit 1
}

(( $# <= 1 )) || fail 'usage: scripts/smoke-vm.sh [LINUX_AMD64_BRINE_BINARY]'
cd "$(dirname "${BASH_SOURCE[0]}")/.."
[[ -c /dev/kvm && -r /dev/kvm && -w /dev/kvm ]] || fail '/dev/kvm is missing or not writable; the smoke VMs need hardware virtualization'
for tool in qemu-system-x86_64 qemu-img docker ssh ssh-keygen unshare curl sha512sum sha256sum go; do
  command -v "$tool" > /dev/null || fail "$tool is not installed"
done
# Each Brine client command runs with a private home in its own user and mount namespace.
unshare --user --map-root-user --mount true || fail 'unprivileged user namespaces are disabled'

cache=${BRINE_SMOKE_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/brine-smoke}
mkdir -p "$cache"
image=$cache/$image_name
verify() { printf '%s  %s\n' "$image_sha512" "$image" | sha512sum --status -c - 2> /dev/null; }
if ! verify; then
  curl -fsSL --retry 3 -o "$image.part" "$image_url"
  mv "$image.part" "$image"
  verify || { rm -f "$image"; fail "$image_name does not match its pinned SHA-512"; }
fi
baseline_cached=$cache/brine-$baseline_version-linux-amd64
verify_baseline() { printf '%s  %s\n' "$baseline_sha256" "$baseline_cached" | sha256sum --status -c - 2> /dev/null; }
if ! verify_baseline; then
  curl -fsSL --retry 3 -o "$baseline_cached.part" "$baseline_url"
  mv "$baseline_cached.part" "$baseline_cached"
  verify_baseline || { rm -f "$baseline_cached"; fail "brine $baseline_version does not match its pinned SHA-256"; }
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/brine-smoke-XXXXXX")
run=$(basename "$work" | tr -cd 'a-zA-Z0-9' | tr 'A-Z' 'a-z')
# Keep the test's exit status and attempt every removal even if one fails.
cleanup() {
  status=$?
  set +e
  # Hang caps, so a stuck Docker CLI cannot block scratch removal.
  timeout --kill-after=10 60 docker ps -aq --filter "label=brine-smoke-run=$run" | xargs -r timeout --kill-after=10 120 docker rm -fv > /dev/null
  rm -rf -- "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Brine runs with a private home mounted over the real one, so it runs from
# the work directory: a binary under the home (like a runner's temp) is hidden.
binary=$work/brine
baseline=$work/brine-baseline
# The fault build fails every upgrade's verify step, so the smoke test can roll
# a real host back to the baseline. Only the upgradefault tag compiles it in.
fault=$work/brine-fault
install -m 0755 -- "$baseline_cached" "$baseline"
if [[ -z ${1:-} ]]; then
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$binary" ./cmd/brine
else
  [[ -f $1 ]] || fail "$1 is not a file"
  install -m 0755 -- "$1" "$binary"
fi
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags upgradefault -trimpath -o "$fault" ./cmd/brine

# The 20-minute cap leaves the 30-minute CI job time for setup, logs and
# teardown. A passing hosted run takes about 2 minutes.
cd integration/smoke
BRINE_SMOKE_BINARY=$binary BRINE_SMOKE_BASELINE=$baseline BRINE_SMOKE_FAULT_BINARY=$fault BRINE_SMOKE_IMAGE=$image BRINE_SMOKE_RUN=$run TMPDIR=$work \
  go test -tags smoke -count=1 -timeout 20m -v .
