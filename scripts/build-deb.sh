#!/bin/bash
set -euo pipefail

if [[ $# -gt 1 ]]; then
    printf 'Usage: %s [existing-output-directory]\n' "$0" >&2
    exit 2
fi
output=$(cd -- "${1:-.}" && pwd -P)
# shellcheck source=scripts/package-release.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/package-release.sh"
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

if ! command -v dpkg-deb >/dev/null || [[ $(uname -m) != x86_64 ]]; then
    printf 'DEB builds require dpkg-deb on Linux x86_64.\n' >&2
    exit 1
fi
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
root=$stage/root
shared=$root/usr/share/flashclaw
install -d -m 0755 "$root/DEBIAN" "$root/usr/bin" "$shared/source"
build_release_binary "$root/usr/bin/flashclaw" amd64
archive_release_source "$release_commit" "$stage/source.tar"
tar -xf "$stage/source.tar" -C "$shared/source"
printf '%s\n' "$release_commit" > "$shared/source.commit"
if [[ -n ${RELEASE_CHANGELOG:-} ]]; then
    install_release_changelog "$RELEASE_CHANGELOG" "$shared/changelog"
fi
install -D -m 0644 -- packaging/rpm/flashclaw.service "$root/usr/lib/systemd/system/flashclaw.service"
install -D -m 0755 -- packaging/rpm/init-workspace.sh "$root/usr/libexec/flashclaw/init-workspace"
install -D -m 0644 -- examples/workspace/flashclaw.yaml "$shared/templates/flashclaw.yaml.example"
install -D -m 0644 -- examples/workspace/prompts/DEFAULT.md "$shared/templates/DEFAULT.md"
install -D -m 0644 -- THIRD_PARTY_NOTICES.txt "$root/usr/share/doc/flashclaw/THIRD_PARTY_NOTICES.txt"
write_upgrade_guard amd64 "$root/DEBIAN/preinst" "$stage/check"
for script in postinst prerm postrm; do
    install -m 0755 -- "packaging/deb/$script" "$root/DEBIAN/$script"
done
cat > "$root/DEBIAN/control" <<CONTROL
Package: flashclaw
Version: $release_version-1
Architecture: amd64
Section: utils
Priority: optional
Maintainer: FlashClaw contributors
Depends: bash, coreutils, systemd
Description: FlashClaw personal assistant
 A Telegram and Feishu assistant with model backends and SQLite history.
CONTROL

deb_file=flashclaw_${release_version}-1_amd64.deb
dpkg-deb --root-owner-group --build "$root" "$stage/$deb_file"
install -m 0644 -- "$stage/$deb_file" "$output/$deb_file"
printf '%s\n' "$output/$deb_file"
