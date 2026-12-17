#!/bin/bash
set -euo pipefail

# This test installs and removes packages at their real paths, only inside a
# disposable, unbooted container. Never run it against a deployment.
format=${1:-}
if [[ $format != rpm && $format != deb ]]; then
    printf 'Usage: %s rpm|deb (disposable container only)\n' "$0" >&2
    exit 2
fi
if [[ ! -f /.dockerenv && ! -f /run/.containerenv ]] ||
    [[ $(id -u) != 0 || -d /run/systemd/system || -e /root/flashclaw || -L /root/flashclaw ]] ||
    [[ -e /usr/share/flashclaw || -L /usr/share/flashclaw || -e /usr/bin/flashclaw ]]; then
    printf 'This test requires a fresh disposable container as root, without a running systemd.\n' >&2
    exit 1
fi
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
head_commit=$(git rev-parse --verify HEAD)
stage=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/flashclaw-packages.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
git clone --quiet --shared --no-tags . "$stage/repo"
cd -- "$stage/repo"
git checkout --quiet --detach "$head_commit"
git config user.name 'FlashClaw package test'
git config user.email 'package-test@example.invalid'

build_and_install() {
    local tag=$1 version=${1#v} commit expected actual
    commit=$(git rev-parse --verify HEAD)
    git tag "$tag"
    local changelog=$stage/changelog-$version
    mkdir -- "$changelog"
    printf '# %s\n\nFixture release notes.\n' "$tag" > "$changelog/$tag.md"
    if [[ $tag == v99.12.1 ]]; then
        printf 'Historical notes for the first package only.\n' > "$changelog/v99.11.1.md"
    fi
    RELEASE_CHANGELOG="$changelog" "./scripts/build-$format.sh" "$stage"
    if [[ $tag == v99.12.2 ]]; then
        local old old_commit
        old=$(/usr/bin/flashclaw --version)
        old_commit=$(cat /usr/share/flashclaw/source.commit)
        # Missing required configuration must not replace either installed artifact.
        case "$format" in
            rpm) rpm -U "$stage/flashclaw-$version-1.x86_64.rpm" && return 1 ;;
            deb) dpkg -i "$stage/flashclaw_${version}-1_amd64.deb" && return 1 ;;
        esac
        [[ $(/usr/bin/flashclaw --version) == "$old" && $(cat /usr/share/flashclaw/source.commit) == "$old_commit" ]]
        printf '%s\n' "$fixture_config" > /root/flashclaw/data/flashclaw.yaml
    fi
    case "$format" in
        rpm) dnf -y install "$stage/flashclaw-$version-1.x86_64.rpm" ;;
        deb) apt-get -y install "$stage/flashclaw_${version}-1_amd64.deb" ;;
    esac
    [[ $(/usr/bin/flashclaw --version) == "flashclaw $tag (commit $commit)" ]]
    [[ $(cat /usr/share/flashclaw/source.commit) == "$commit" ]]
    diff -r --no-dereference -- "$changelog" /usr/share/flashclaw/changelog
    expected=$stage/expected-$version
    actual=/usr/share/flashclaw/source
    mkdir -- "$expected"
    git -c tar.umask=0022 archive "$commit" | tar -x -C "$expected"
    diff -r --no-dereference "$expected" "$actual"
    diff -u <(cd -- "$expected" && find . -mindepth 1 -printf '%P\t%y\t%m\n' | LC_ALL=C sort) \
        <(cd -- "$actual" && find . -mindepth 1 -printf '%P\t%y\t%m\n' | LC_ALL=C sort)
    [[ -f $actual/.gitignore && ! -e $actual/.git && -L $actual/CLAUDE.md ]]
    [[ -x $actual/scripts/build.sh && -r $actual/cmd/flashclaw/main.go ]]
}

printf 'old-only\n' > .package-old-only
printf 'old version\n' > .package-versioned
git add -f -- .package-old-only .package-versioned
git commit --quiet -m 'Package smoke test: first version'
build_and_install v99.12.1
[[ -f /usr/share/flashclaw/source/.package-old-only ]]
printf 'workspace content\n' > /root/flashclaw/workspace/prompts/DEFAULT.md
fixture_config='openviking: {base_url: http://127.0.0.1:1, api_key: package-fixture}'
printf '{}\n' > /root/flashclaw/data/flashclaw.yaml
printf 'runtime data\n' > /root/flashclaw/data/database/fixture

check_runtime_files() {
    [[ $(cat /root/flashclaw/workspace/prompts/DEFAULT.md) == 'workspace content' ]]
    [[ $(cat /root/flashclaw/data/flashclaw.yaml) == "$fixture_config" ]]
    [[ $(cat /root/flashclaw/data/database/fixture) == 'runtime data' ]]
}

git rm --quiet -- .package-old-only
printf 'new version\n' > .package-versioned
git add -- .package-versioned
git commit --quiet -m 'Package smoke test: upgraded version'
build_and_install v99.12.2
[[ ! -e /usr/share/flashclaw/source/.package-old-only ]]
[[ $(cat /usr/share/flashclaw/source/.package-versioned) == 'new version' ]]
check_runtime_files

case "$format" in
    rpm) dnf -y remove flashclaw ;;
    deb) apt-get -y remove flashclaw ;;
esac
[[ ! -e /usr/share/flashclaw/source && ! -e /usr/share/flashclaw/source.commit ]]
[[ ! -e /usr/share/flashclaw/changelog ]]
check_runtime_files
