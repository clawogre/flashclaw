#!/usr/bin/env bash
set -euo pipefail

if (($#)); then
  bash --noprofile --norc -eo pipefail -- "$@"
fi

changes=$(git status --porcelain=v1 --untracked-files=all)
if [[ -n $changes ]]; then
  printf 'Working tree changed:\n%s\n' "$changes" >&2
  exit 1
fi
