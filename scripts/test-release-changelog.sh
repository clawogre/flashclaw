#!/bin/bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
mkdir -- "$stage/bin" "$stage/out" "$stage/fail" "$stage/empty"
export PATH="$stage/bin:$PATH"
commit=0123456789abcdef0123456789abcdef01234567

cat > "$stage/bin/gh" <<'MOCK'
#!/bin/bash
set -euo pipefail
if [[ $* == 'api --method POST repos/example/flashclaw/releases/generate-notes -f tag_name=v27.1.12 -f target_commitish=0123456789abcdef0123456789abcdef01234567' ]]; then
    printf '%s\n' '{"body":"## What’s Changed\n\n- 本版 Markdown：`a & b`\n"}'
elif [[ $* == 'api repos/example/flashclaw/releases?per_page=100 --paginate --slurp' ]]; then
    case ${HISTORY_FIXTURE:-all} in
        failed) printf '[[{"tag_name":"v27.1.11"}]'; exit 1 ;;
        empty) printf '[[]]\n'; exit 0 ;;
    esac
    cat <<'JSON'
[
  [
    {"tag_name":"v26.12.200","draft":false,"prerelease":false,"body":"Last year"},
    {"tag_name":"v27.1.9","draft":false,"prerelease":false,"body":"Version 9"},
    {"tag_name":"v27.1.11","draft":false,"prerelease":false,"body":"  \n\t"},
    {"tag_name":"v27.1.12","draft":false,"prerelease":false,"body":"Stale current notes"},
    {"tag_name":"v27.1.13","draft":false,"prerelease":false,"body":"Future version"}
  ],
  [
    {"tag_name":"v27.1.10","draft":false,"prerelease":false,"body":"Version 10\n\n- **Markdown**\n\n"},
    {"tag_name":"v27.1.8","draft":true,"prerelease":false,"body":"Draft"},
    {"tag_name":"v27.1.7","draft":false,"prerelease":true,"body":"Prerelease"},
    {"tag_name":"nightly","draft":false,"prerelease":false,"body":"Invalid tag"},
    {"tag_name":"v27.1.5\n/invalid","draft":false,"prerelease":false,"body":"Invalid multiline tag"},
    {"tag_name":"v27.1.6","draft":false,"prerelease":false,"body":null}
  ]
]
JSON
else
    printf 'Unexpected gh invocation: %s\n' "$*" >&2
    exit 2
fi
MOCK
chmod +x -- "$stage/bin/gh"

./scripts/generate-release-changelog.sh example/flashclaw v27.1.12 "$commit" "$stage/out"
mkdir -- "$stage/expected"
cat > "$stage/expected/v27.1.12.md" <<'NOTES'
## What’s Changed

- 本版 Markdown：`a & b`
NOTES
printf 'Version 10\n\n- **Markdown**\n\n' > "$stage/expected/v27.1.10.md"
printf 'Version 9' > "$stage/expected/v27.1.9.md"
printf 'Last year' > "$stage/expected/v26.12.200.md"
diff -r --no-dereference -- "$stage/expected" "$stage/out/changelog"

HISTORY_FIXTURE=empty ./scripts/generate-release-changelog.sh example/flashclaw v27.1.12 "$commit" "$stage/empty"
mkdir -- "$stage/current-only"
cp -- "$stage/expected/v27.1.12.md" "$stage/current-only/"
diff -r --no-dereference -- "$stage/current-only" "$stage/empty/changelog"

if HISTORY_FIXTURE=failed ./scripts/generate-release-changelog.sh example/flashclaw v27.1.12 "$commit" "$stage/fail"; then
    printf 'Expected a failed history fetch to stop generation\n' >&2
    exit 1
fi
[[ ! -e $stage/fail/changelog ]]
