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
mapfile -d '' -t scripts < <(git ls-files -z -- '*.sh')
for script in "${scripts[@]}"; do
    bash -n -- "$script"
done
shellcheck -- "${scripts[@]}"
./scripts/test-publish-rpm.sh
go test -race ./...
