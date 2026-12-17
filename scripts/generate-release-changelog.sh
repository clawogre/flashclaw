#!/bin/bash
set -euo pipefail

# shellcheck source=scripts/release-tag.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/release-tag.sh"
pattern="^v$(release_version_pattern)$"
if [[ $# != 4 || ! $2 =~ $pattern || ! $3 =~ ^[a-f0-9]{40}$ || ! -d $4 ]]; then
    printf 'Usage: %s owner/repo release-tag commit existing-output-directory\n' "$0" >&2
    exit 2
fi
repo=$1 tag=$2 commit=$3 output=$4
stage=$(mktemp -d -- "$output/notes.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT

# Generate the current notes without creating a release. Publish this same body later.
gh api --method POST "repos/$repo/releases/generate-notes" -f tag_name="$tag" -f target_commitish="$commit" |
    jq -ej '.body | strings | select(test("\\S"))' > "$stage/release-notes.md"
gh api "repos/$repo/releases?per_page=100" --paginate --slurp > "$stage/history.json"

jq -er --arg tag "$tag" --arg pattern "$pattern" --arg repo "$repo" \
    --rawfile current "$stage/release-notes.md" '
    def version_key:
        ltrimstr("v") | split(".") | map(sub("^0+"; "") | [length, .]);
    def section:
        "# [\(.tag_name)](https://github.com/\($repo)/releases/tag/\(.tag_name))\n\n\(.body)";

    if type != "array" or (all(.[]; type == "array") | not) then
        error("expected paginated GitHub releases")
    else . end
    | ($tag | version_key) as $cutoff
    | [.[][]
        | select(.draft == false and .prerelease == false)
        | select(.tag_name | strings | test($pattern))
        | select((.tag_name | version_key) < $cutoff)
        | select(.body | strings | test("\\S"))]
    | sort_by(.tag_name | version_key) | reverse
    | [{tag_name: $tag, body: $current}] + .
    | map(section) | join("\n\n---\n\n")
' "$stage/history.json" > "$stage/CHANGELOG.md"

mv -- "$stage/release-notes.md" "$output/release-notes.md"
mv -- "$stage/CHANGELOG.md" "$output/CHANGELOG.md"
