#!/bin/bash
set -euo pipefail

die() {
    printf '%s\n' "$*" >&2
    exit 1
}

publish=false
case $# in
    0) ;;
    1)
        case $1 in
            --push) publish=true ;;
            --help) printf 'Usage: %s [--push]\n' "$0"; exit 0 ;;
            *) die "Usage: $0 [--push]" ;;
        esac ;;
    *) die "Usage: $0 [--push]" ;;
esac

# shellcheck source=scripts/release-tag.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/release-tag.sh"

cd -- "$(dirname -- "$0")/.."
status=$(git status --porcelain)
[[ -z $status ]] || die 'Release requires a clean working tree.'
fetch_url=$(git remote get-url --all origin)
push_url=$(git remote get-url --push --all origin)
[[ $fetch_url == "$push_url" && $fetch_url != *$'\n'* ]] || die 'origin must use one matching fetch and push URL.'

remote_main() {
    local line
    line=$(git ls-remote --exit-code origin refs/heads/main) || return
    printf '%s\n' "${line%%$'\t'*}"
}

head=$(git rev-parse HEAD)
main=$(remote_main)
[[ $head == "$main" ]] || die 'HEAD must be the current origin/main commit; fetch and check out origin/main first.'

release_date=$(TZ=Asia/Shanghai date '+%y %m')
read -r year month <<< "$release_date"
month=$((10#$month))
pattern="^v$(release_version_pattern)$"

local_tags=$(git tag --points-at "$head")
while IFS= read -r tag; do
    [[ $tag =~ $pattern ]] || continue
    die "HEAD already has release tag $tag locally."
done <<< "$local_tags"

versions=()
remote_tags=$(git ls-remote --tags origin 'refs/tags/v*')
while read -r oid ref; do
    tag=${ref#refs/tags/}
    tag=${tag%'^{}'}
    [[ $tag =~ $pattern ]] || continue
    [[ $oid != "$head" ]] || die "HEAD already has release tag $tag on origin."
    # Count an annotated tag once, but still check its peeled commit above.
    [[ $ref == *'^{}' ]] || versions+=("${tag#v}")
done <<< "$remote_tags"

n=0
if ((${#versions[@]})); then
    latest=$(printf '%s\n' "${versions[@]}" | LC_ALL=C sort -t . -k1,1n -k2,2n -k3,3n | tail -n 1)
    n=${latest##*.}
    [[ ${#n} -le 9 ]] || die 'Existing release sequence is unreasonably large; refusing to guess.'
fi
tag="v$year.$month.$((n + 1))"
ref="refs/tags/$tag"
if git show-ref --verify --quiet "$ref"; then
    die "Local tag $tag already exists; refusing to move it."
fi
printf '%s -> %s\n' "$tag" "$head"
if [[ $publish != true ]]; then
    printf 'Preview only. Use --push to publish the tag.\n'
    exit 0
fi

main=$(remote_main)
[[ $head == "$main" && $head == "$(git rev-parse HEAD)" ]] || die 'main or HEAD changed; rerun the preview.'
status=$(git status --porcelain)
[[ -z $status ]] || die 'The working tree changed; rerun the preview.'
git tag -a "$tag" "$head" -m "FlashClaw $tag"
if ! git push origin "$ref:$ref"; then
    die "Push did not confirm publication of $tag. The local tag was kept; check origin before retrying."
fi

published=$(git ls-remote --tags origin "$ref" "$ref^{}")
object=$(git rev-parse "$ref")
[[ $published == *"$object"$'\t'"$ref"$'\n'* && $published == *"$head"$'\t'"$ref^{}" ]] || die "Could not verify the published tag $tag. Check origin before retrying."
printf 'Published %s at %s.\n' "$tag" "$head"
