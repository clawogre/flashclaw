#!/bin/bash
set -euo pipefail

if [[ $# -gt 1 ]]; then
    printf 'Usage: %s [existing-output-directory]\n' "$0" >&2
    exit 2
fi
output=$(cd -- "${1:-.}" && pwd -P)
# shellcheck source=scripts/release-tag.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/release-tag.sh"
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

if ! command -v rpm >/dev/null || ! command -v rpmbuild >/dev/null; then
    printf 'Both rpm and rpmbuild are required (rpm-build on Fedora).\n' >&2
    exit 1
fi
rpm_arch=$(rpm --eval '%{_arch}')
case "$rpm_arch" in
    x86_64) go_arch=amd64 ;;
    aarch64) go_arch=arm64 ;;
    *) printf 'Unsupported RPM build architecture: %s\n' "$rpm_arch" >&2; exit 1 ;;
esac

stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
mkdir -p -- "$stage/SOURCES"
binary=$stage/SOURCES/flashclaw
install -m 0644 -- packaging/rpm/flashclaw.service "$stage/SOURCES/flashclaw.service"
install -m 0644 -- packaging/rpm/init-workspace.sh "$stage/SOURCES/init-workspace.sh"
install -m 0644 -- examples/workspace/flashclaw.yaml "$stage/SOURCES/flashclaw.yaml.example"
install -m 0644 -- examples/workspace/prompts/DEFAULT.md "$stage/SOURCES/DEFAULT.md"
install -m 0644 -- THIRD_PARTY_NOTICES.txt "$stage/SOURCES/THIRD_PARTY_NOTICES.txt"
CGO_ENABLED=0 GOOS=linux GOARCH=$go_arch ./scripts/build.sh "$binary"
version_line=$("$binary" --version)
pattern="^flashclaw v($(release_version_pattern)) \(commit [0-9a-f]{40}\)$"
if [[ ! $version_line =~ $pattern ]]; then
    printf 'RPM builds require a clean checkout at exactly one release tag.\n' >&2
    exit 1
fi
version=${BASH_REMATCH[1]}

rpmbuild -bb --define "_topdir $stage" --define "flashclaw_version $version" \
    "$(pwd -P)/packaging/rpm/flashclaw.spec"
rpm_file=flashclaw-$version-1.$rpm_arch.rpm
package=$stage/RPMS/$rpm_arch/$rpm_file
label=$(rpm -qp --queryformat '%{NAME} %{VERSION} %{RELEASE} %{ARCH}' "$package")
if [[ $label != "flashclaw $version 1 $rpm_arch" ]]; then
    printf 'Unexpected RPM metadata: %s\n' "$label" >&2
    exit 1
fi
install -m 0644 -- "$package" "$output/$rpm_file"
printf '%s\n' "$output/$rpm_file"
