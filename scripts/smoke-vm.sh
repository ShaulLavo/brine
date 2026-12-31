#!/usr/bin/env bash
# Enroll with the release baseline, upgrade in place to the Brine binary under
# test, then deploy, roll back, verify persistent SQLite restore and undo with
# it on disposable Debian 13 VMs.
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
# attested SHA256SUMS. Its guest installs packages from baseline_archive, because
# a release refuses package series that Debian publishes after it.
baseline_archive=20261206T000000Z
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
# The test lists each booted guest's SSH route and every secret it creates
# here, so this script can collect evidence and scan it before upload.
state=$work/state
mkdir -m 0700 "$state"
: > "$state/secrets"
evidence=${BRINE_SMOKE_ARTIFACTS:-}

# guest_evidence reads, while QEMU still runs, what the test itself keeps
# from a failed guest: the test lists the commands, each under its own cap.
guest_evidence() {
  local config name file command
  [[ -n $evidence && -s $state/guests && -s $state/evidence ]] || return 0
  while read -r config name; do
    mkdir -p "$evidence/wrapper"
    while IFS=$'\t' read -r file command; do
      timeout --kill-after=5 30 ssh -F "$config" -o ConnectTimeout=10 -o BatchMode=yes "root@$name" "$command" \
        > "$evidence/wrapper/$name-$file" 2>&1 < /dev/null || true
    done < "$state/evidence"
  done < "$state/guests"
}

# host_evidence keeps what outlives the guests: runner-side container logs
# and the QEMU consoles, each read under its own cap.
host_evidence() {
  local container log
  [[ -n $evidence ]] || return 0
  mkdir -p "$evidence/wrapper"
  for container in $(timeout --kill-after=10 60 docker ps -aq --filter "label=brine-smoke-run=$run"); do
    timeout --kill-after=10 60 docker logs --tail 500 "$container" > "$evidence/wrapper/container-$container.log" 2>&1
  done
  while IFS= read -r -d '' log; do
    tail -n 300 "$log" > "$evidence/wrapper/$(basename "$(dirname "$log")")-$(basename "$log")"
  done < <(find "$work" -name serial.log -print0 -o -name qemu.log -print0 2> /dev/null)
  printf 'smoke test exit status %s\n' "$1" > "$evidence/wrapper/summary.txt"
}

# scan_evidence drops every evidence file that holds a secret this run
# created, and fails the run, so a leak cannot reach an uploaded artifact.
scan_evidence() {
  local leaked
  [[ -n $evidence && -d $evidence && -s $state/secrets ]] || return 0
  leaked=$(grep -rlFf "$state/secrets" -- "$evidence" || true)
  [[ -z $leaked ]] && return 0
  printf '::error::smoke evidence held a run secret; dropped %s\n' "$(printf '%s' "$leaked" | tr '\n' ' ')" >&2
  printf '%s\n' "$leaked" | xargs -r rm -f --
  return 1
}

# Keep the test's exit status and attempt every removal even if one fails.
cleanup() {
  status=$?
  set +e
  [[ -n ${watchdog:-} ]] && kill "$watchdog" 2> /dev/null
  # A background go test ignores the interrupt that stopped this script.
  if [[ -n ${test_pid:-} ]] && kill -0 "$test_pid" 2> /dev/null; then
    kill "$test_pid"
    timeout 60 tail --pid="$test_pid" -f /dev/null
  fi
  if (( status != 0 )); then
    host_evidence "$status"
  fi
  # Removal has its own caps, so slow log reads cannot leave containers behind.
  timeout --kill-after=10 60 docker ps -aq --filter "label=brine-smoke-run=$run" | xargs -r timeout --kill-after=10 120 docker rm -fv > /dev/null
  scan_evidence || status=1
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

# The 20-minute budget leaves the 30-minute CI job time for setup, evidence
# and teardown. A passing hosted run takes about 2-3 minutes. Past the budget,
# guest evidence is read while the VMs still run, then the test is stopped;
# the test's own later timeout is only a backstop.
# The test binary runs directly, so the stop signal reaches it.
cd integration/smoke
go test -tags smoke -c -o "$work/smoke.test" .
BRINE_SMOKE_BINARY=$binary BRINE_SMOKE_BASELINE=$baseline BRINE_SMOKE_BASELINE_ARCHIVE=$baseline_archive BRINE_SMOKE_FAULT_BINARY=$fault BRINE_SMOKE_IMAGE=$image BRINE_SMOKE_RUN=$run BRINE_SMOKE_STATE=$state TMPDIR=$work \
  "$work/smoke.test" -test.count=1 -test.timeout=25m -test.v &
test_pid=$!
# BRINE_SMOKE_BUDGET_SECONDS shortens the budget to exercise this path.
sleep "${BRINE_SMOKE_BUDGET_SECONDS:-1200}" &
watchdog=$!
wait -n "$test_pid" "$watchdog" || true
if kill -0 "$test_pid" 2> /dev/null; then
  printf '::error::the smoke test passed its %s-second budget\n' "${BRINE_SMOKE_BUDGET_SECONDS:-1200}" >&2
  guest_evidence || true
  kill -QUIT "$test_pid" 2> /dev/null || true
  wait "$test_pid" || true
  exit 1
fi
wait "$test_pid"
