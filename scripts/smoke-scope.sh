#!/usr/bin/env bash
# Print `run` when BASE..HEAD touches Go code, the smoke harness or the inputs
# of the smoke CI job, and `skip` otherwise. Any deletion or rename runs.
set -euo pipefail

if (( $# != 2 )); then
  echo 'Usage: scripts/smoke-scope.sh BASE HEAD' >&2
  exit 2
fi
base=$(git rev-parse --verify --end-of-options "$1^{commit}")
head=$(git rev-parse --verify --end-of-options "$2^{commit}")
paths=$(mktemp "${TMPDIR:-/tmp}/brine-smoke-scope-XXXXXX")
trap 'rm -f "$paths"' EXIT
git diff --no-renames --name-status -z "$base" "$head" -- > "$paths"

while IFS= read -r -d '' change; do
  if ! IFS= read -r -d '' path; then
    echo 'Incomplete change record.' >&2
    exit 2
  fi
  case "$change" in
    A|M) ;;
    *) printf 'run\n'; exit ;;
  esac
  case "$path" in
    *.go|go.mod|go.sum|integration/smoke/*|scripts/smoke-vm.sh|scripts/smoke-scope.sh|scripts/lint-base.sh|scripts/build-cli-pair.sh|.github/workflows/ci.yml|.github/actions/*)
      printf 'run\n'; exit ;;
  esac
done < "$paths"
printf 'skip\n'
