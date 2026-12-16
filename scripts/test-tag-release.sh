#!/bin/bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
repo=$scratch/repo
origin=$scratch/origin.git
mkdir -p -- "$repo/scripts" "$scratch/bin"
cp -- scripts/{release-tag,tag-release}.sh "$repo/scripts/"
cat >"$scratch/bin/date" <<'DATE'
#!/bin/bash
set -euo pipefail
[[ ${TZ:-} == Asia/Shanghai && $# == 1 && $1 == '+%y %m' ]]
printf '%s\n' "$TEST_RELEASE_DATE"
DATE
chmod +x -- "$scratch/bin/date"

export GIT_AUTHOR_NAME='Test Release' GIT_COMMITTER_NAME='Test Release'
export GIT_AUTHOR_EMAIL='release@example.com' GIT_COMMITTER_EMAIL='release@example.com'
git -C "$repo" init --quiet --initial-branch=main
git -C "$repo" add -- scripts
git -C "$repo" -c commit.gpgsign=false commit --quiet -m 'Previous release'
previous=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" -c commit.gpgsign=false commit --quiet --allow-empty -m 'Release candidate'
head=$(git -C "$repo" rev-parse HEAD)
git clone --quiet --bare -- "$repo" "$origin"
git -C "$repo" remote add origin "$origin"

preview() {
    local output
    output=$(cd -- "$repo" && PATH="$scratch/bin:$PATH" TEST_RELEASE_DATE="$1" bash scripts/tag-release.sh)
    if [[ ${output%%$'\n'*} != "$2 -> $head" ]]; then
        printf 'Expected %s for %s; got %s\n' "$2" "$1" "$output" >&2
        return 1
    fi
}

preview '26 09' v26.9.1
# Numeric month and sequence order; an older monthly sequence may be larger.
git -C "$origin" tag v26.08.90 "$previous"
git -C "$origin" tag v26.9.9 "$previous"
git -C "$origin" -c tag.gpgsign=false tag -am 'September release' v26.09.47 "$previous"
preview '26 09' v26.9.48
preview '26 10' v26.10.48

# The newest year and month win even when their sequence is lower.
git -C "$origin" tag v25.12.99 "$previous"
git -C "$origin" tag v26.12.5 "$previous"
git -C "$origin" tag v27.1.999-rc.1 "$previous"
preview '27 01' v27.1.6
[[ -z $(git -C "$repo" tag --list) ]]

printf 'Release tag preview uses the latest numeric year, month, and sequence.\n'
