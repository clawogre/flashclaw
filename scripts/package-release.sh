#!/bin/bash
# Shared Bash helpers for the Linux release packages. Run from the repository.

# shellcheck source=scripts/release-tag.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/release-tag.sh"

build_release_binary() {
    local binary=$1 arch=$2 banner pattern
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch ./scripts/build.sh "$binary"
    banner=$("$binary" --version)
    pattern="^flashclaw v($(release_version_pattern)) \(commit [0-9a-f]{40}\)$"
    # Use Git HEAD separately so nested captures in the version grammar don't matter.
    if [[ ! $banner =~ $pattern ]]; then
        printf 'Package builds require a clean checkout at exactly one release tag.\n' >&2
        return 1
    fi
    release_version=${BASH_REMATCH[1]}
    release_commit=$(git rev-parse --verify HEAD)
    if [[ $banner != "flashclaw v$release_version (commit $release_commit)" ]]; then
        printf 'Binary commit does not match the checkout.\n' >&2
        return 1
    fi
}

archive_release_source() {
    local commit=$1 archive=$2 paths entries
    entries=$(git ls-tree -r --format='%(objectmode)' "$commit")
    if grep -qx 160000 <<< "$entries"; then
        printf 'Cannot ship a complete source snapshot with a Git submodule.\n' >&2
        return 1
    fi
    # git archive honors export attributes. Refuse an incomplete or altered snapshot.
    paths=$(git ls-tree -rt --name-only -z "$commit" |
        git check-attr --source="$commit" --stdin -z export-ignore export-subst |
        awk -v RS='\0' 'NR % 3 == 0 && $0 == "set" { print $0 }')
    if [[ -n $paths ]]; then
        printf 'Source snapshot does not support export-ignore or export-subst.\n' >&2
        return 1
    fi
    git -c tar.umask=0022 archive --format=tar "$commit" > "$archive"
}

# Package pre-install scripts cannot call the new /usr/bin/flashclaw yet. Use
# precisely the same Go YAML parser as startup, without a system YAML runtime.
write_upgrade_guard() {
    local arch=$1 output=$2 checker=$3
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags='-s -w' -o "$checker" ./cmd/flashclaw-preflight
    {
        cat packaging/preflight.sh
        cat <<'BEGIN_CHECKER'
base64 -d > "$tmp/check.gz" <<'FLASHCLAW_PREFLIGHT'
BEGIN_CHECKER
        gzip -nc -- "$checker" | base64
        cat <<'END_CHECKER'
FLASHCLAW_PREFLIGHT
gzip -dc "$tmp/check.gz" > "$tmp/check"
chmod 0700 "$tmp/check"
"$tmp/check" "$pid"
END_CHECKER
    } > "$output"
    chmod 0755 "$output"
}

# Copy version notes without modifying the Git source snapshot.
install_release_changelog() {
    local source=$1 destination=$2 file pattern
    pattern="^v$(release_version_pattern)\.md$"
    install -d -m 0755 -- "$destination"
    for file in "$source"/*.md; do
        if [[ ! -f $file || -L $file || ! -s $file || ! ${file##*/} =~ $pattern ]]; then
            printf 'Expected a nonempty release note with a vYY.M.N.md filename: %s\n' "$file" >&2
            return 1
        fi
        install -m 0644 -- "$file" "$destination/"
    done
}
