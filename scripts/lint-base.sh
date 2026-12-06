#!/usr/bin/env bash
set -euo pipefail

# GitHub checks out a synthetic PR merge, whose first parent is current main.
# The event's PR base SHA can lag behind that parent and invent new findings.
case "${1:?event name is required}" in
  pull_request) git rev-parse HEAD^1 ;;
  push)
    before="${2:-}"
    if [[ -z $before && -n ${GITHUB_EVENT_PATH:-} && -f $GITHUB_EVENT_PATH ]]; then
      before=$(jq -r '.before // empty' "$GITHUB_EVENT_PATH")
    fi
    if [[ -z $before ]]; then
      echo 'previous push SHA is required' >&2
      exit 2
    fi
    if [[ $before =~ ^0+$ ]]; then
      git rev-parse HEAD^
    else
      git rev-parse "${before}^{commit}"
    fi
    ;;
  *) echo 'Expected pull_request or push.' >&2; exit 2 ;;
esac
