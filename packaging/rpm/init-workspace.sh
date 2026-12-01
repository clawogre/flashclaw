#!/bin/bash
set -euo pipefail
umask 077

root=${1:?installation base directory required}
templates=${2:?packaged template directory required}
[[ "$root" == /* && "$root" != / && "$templates" == /* ]]

private_dir() {
    local path=$1
    if [[ ! -e "$path" && ! -L "$path" ]]; then
        mkdir -m 0700 -- "$path"
    fi
    if [[ ! -d "$path" || -L "$path" || ! -O "$path" ]]; then
        printf 'FlashClaw initialization rejected unsafe directory: %s\n' "$path" >&2
        return 1
    fi
    local mode
    mode=$(stat -c '%a' -- "$path")
    if (( (8#$mode & 0077) != 0 )); then
        printf 'FlashClaw initialization requires a private directory: %s\n' "$path" >&2
        return 1
    fi
}

seed_template() {
    local source=$1 target=$2 scratch
    if [[ -f "$target" && ! -L "$target" ]]; then
        return 0
    fi
    if [[ -e "$target" || -L "$target" ]]; then
        printf 'FlashClaw initialization rejected unsafe template target: %s\n' "$target" >&2
        return 1
    fi
    scratch=$(mktemp -- "${target%/*}/.flashclaw-init.XXXXXXXX")
    local status=0
    if ! install -m 0600 -- "$source" "$scratch" || ! ln -T -- "$scratch" "$target"; then
        status=1
    fi
    rm -f -- "$scratch"
    return "$status"
}

for dir in "$root" "$root/workspace" "$root/workspace/prompts" "$root/workspace/skills" "$root/workspace/memory" \
    "$root/data" "$root/data/database" "$root/data/queue" "$root/data/skills" "$root/data/credentials" \
    "$root/data/memory" "$root/data/media" "$root/data/media/inbound" "$root/data/media/outbound"; do
    private_dir "$dir"
done
seed_template "$templates/flashclaw.yaml.example" "$root/workspace/flashclaw.yaml.example"
seed_template "$templates/DEFAULT.md" "$root/workspace/prompts/DEFAULT.md"
