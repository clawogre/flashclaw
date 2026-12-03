#!/bin/bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
mkdir -- "$scratch/templates"
cp -- examples/workspace/flashclaw.yaml "$scratch/templates/flashclaw.yaml.example"
cp -- examples/workspace/prompts/DEFAULT.md "$scratch/templates/DEFAULT.md"
root=$scratch/flashclaw
init() {
    bash packaging/rpm/init-workspace.sh "$1" "$scratch/templates"
}
init "$root"
test -f "$root/workspace/flashclaw.yaml.example"
test -f "$root/workspace/prompts/DEFAULT.md"
test ! -e "$root/data/flashclaw.yaml"
test ! -e "$root/data/media/outbound"
for dir in database queue skills credentials media/inbound; do
    test "$(stat -c '%a' "$root/data/$dir")" = 700
done
printf 'operator prompt\n' > "$root/workspace/prompts/DEFAULT.md"
printf 'operator example\n' > "$root/workspace/flashclaw.yaml.example"
printf 'operator configuration\n' > "$root/data/flashclaw.yaml"
init "$root"
grep -Fxq 'operator prompt' "$root/workspace/prompts/DEFAULT.md"
grep -Fxq 'operator example' "$root/workspace/flashclaw.yaml.example"
grep -Fxq 'operator configuration' "$root/data/flashclaw.yaml"
mkdir -m 0700 -- "$scratch/rejected" "$scratch/other"
ln -s -- "$scratch/other" "$scratch/rejected/data"
if init "$scratch/rejected" 2>"$scratch/rejected.err"; then
    printf 'Unexpected success installing through a symlink.\n' >&2
    exit 1
fi
test ! -e "$scratch/other/database"
ln -s -- "$scratch/other/nonexistent" "$root/workspace/prompts/replacement"
mv -Tf -- "$root/workspace/prompts/replacement" "$root/workspace/prompts/DEFAULT.md"
if init "$root" 2>"$scratch/rejected.err"; then
    printf 'Unexpected success installing through a symlink template.\n' >&2
    exit 1
fi
test ! -e "$scratch/other/nonexistent"
printf 'RPM initializer preserves local files and rejects symlink destinations.\n'
