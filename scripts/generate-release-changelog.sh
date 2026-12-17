#!/bin/bash
set -euo pipefail

# shellcheck source=scripts/release-tag.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/release-tag.sh"
version_pattern="v$(release_version_pattern)"
if [[ $# != 4 || ! $2 =~ ^$version_pattern$ || ! $3 =~ ^[a-f0-9]{40}$ || ! -d $4 ]]; then
    printf 'Usage: %s owner/repo release-tag commit existing-output-directory\n' "$0" >&2
    exit 2
fi
repo=$1 tag=$2 commit=$3 output=$4
stage=$(mktemp -d -- "$output/notes.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
mkdir -- "$stage/changelog"

# This file is both packaged and passed to gh release create; do not rewrite it.
gh api --method POST "repos/$repo/releases/generate-notes" -f tag_name="$tag" -f target_commitish="$commit" |
    jq -ej '.body | strings | select(test("\\S"))' > "$stage/changelog/$tag.md"
gh api "repos/$repo/releases?per_page=100" --paginate --slurp > "$stage/history.json"

jq -c --arg tag "$tag" --arg pattern "\A$version_pattern\z" '
    def version_key:
        ltrimstr("v") | split(".") | map(sub("^0+"; "") | [length, .]);

    if type != "array" or (all(.[]; type == "array") | not) then
        error("expected paginated GitHub releases")
    else . end
    | ($tag | version_key) as $cutoff
    | .[][]
    | select(.draft == false and .prerelease == false)
    | select(.tag_name | strings | test($pattern))
    | select((.tag_name | version_key) < $cutoff)
    | select(.body | strings | test("\\S"))
    | {tag_name, body}
' "$stage/history.json" > "$stage/history.jsonl"
while IFS= read -r entry; do
    historical_tag=$(jq -er '.tag_name' <<< "$entry")
    jq -ej '.body' <<< "$entry" > "$stage/changelog/$historical_tag.md"
done < "$stage/history.jsonl"

mv -T -- "$stage/changelog" "$output/changelog"
