#!/bin/bash
set -euo pipefail

if [[ $# -gt 1 ]]; then
    printf 'Usage: %s [output]\n' "$0" >&2
    exit 2
fi
output=flashclaw
if [[ $# -eq 1 ]]; then
    output=$1
fi

version=dev
status=$(git status --porcelain)
if [[ -z $status ]]; then
    tags=$(git tag --points-at HEAD)
    while IFS= read -r tag; do
        [[ $tag =~ ^v[0-9]{2}\.(0?[1-9]|1[0-2])\.[1-9][0-9]*$ ]] || continue
        if [[ $version != dev ]]; then
            printf 'Multiple release tags point to HEAD; refusing to pick a version.\n' >&2
            exit 1
        fi
        version=$tag
    done <<< "$tags"
fi

exec go build -buildvcs=true -trimpath -ldflags "-X main.version=$version" -o "$output" ./cmd/flashclaw
