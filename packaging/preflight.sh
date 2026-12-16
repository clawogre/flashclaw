#!/bin/sh
# Build-time template. The packager appends the compressed, candidate-version
# verifier to this script so it can run before *any* payload file is replaced.
set -eu
case "$1" in
    upgrade) ;;
    install) [ -n "${2:-}" ] || exit 0 ;;
    ''|*[!0-9]*) exit 0 ;;
    *) [ "$1" -gt 1 ] || exit 0 ;;
esac
pid=0
if [ -d /run/systemd/system ]; then
    pid=$(systemctl show -p MainPID --value flashclaw.service) || exit 1
    [ -n "$pid" ] || exit 1
fi
# A binary-only installation does not yet have a configured service to lose.
if [ "$pid" = 0 ] && [ ! -e /root/flashclaw ] && [ ! -L /root/flashclaw ]; then exit 0; fi
umask 077
tmp=$(mktemp -d) || exit 1
trap 'rm -rf -- "$tmp"' EXIT
# The appended body only decodes and runs the static config checker.
