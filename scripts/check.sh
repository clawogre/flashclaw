#!/bin/bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
if ! command -v shellcheck >/dev/null; then
    printf 'ShellCheck is required (https://www.shellcheck.net/).\n' >&2
    exit 1
fi

unformatted=$(gofmt -l cmd internal)
if [[ -n $unformatted ]]; then
    printf 'Run gofmt on:\n%s\n' "$unformatted" >&2
    exit 1
fi

go vet ./...
mapfile -d '' -t scripts < <(git ls-files -z -- '*.sh' packaging/deb/{postinst,prerm,postrm})
for script in "${scripts[@]}"; do
    case "$script" in
        packaging/deb/*) sh -n -- "$script" ;;
        *) bash -n -- "$script" ;;
    esac
done
shellcheck -- "${scripts[@]}"
go test -race ./...
