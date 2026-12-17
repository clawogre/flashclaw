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
    {"tag_name":"v27.1.10","draft":false,"prerelease":false,"body":"Version 10\n\n- **Markdown**"},
    {"tag_name":"v27.1.8","draft":true,"prerelease":false,"body":"Draft"},
    {"tag_name":"v27.1.7","draft":false,"prerelease":true,"body":"Prerelease"},
    {"tag_name":"nightly","draft":false,"prerelease":false,"body":"Invalid tag"},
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
cat > "$stage/expected-notes" <<'NOTES'
## What’s Changed

- 本版 Markdown：`a & b`
NOTES
cmp -- "$stage/expected-notes" "$stage/out/release-notes.md"
cat > "$stage/expected-changelog" <<'CHANGELOG'
# [v27.1.12](https://github.com/example/flashclaw/releases/tag/v27.1.12)

## What’s Changed

- 本版 Markdown：`a & b`


---

# [v27.1.10](https://github.com/example/flashclaw/releases/tag/v27.1.10)

Version 10

- **Markdown**

---

# [v27.1.9](https://github.com/example/flashclaw/releases/tag/v27.1.9)

Version 9

---

# [v26.12.200](https://github.com/example/flashclaw/releases/tag/v26.12.200)

Last year
CHANGELOG
cmp -- "$stage/expected-changelog" "$stage/out/CHANGELOG.md"

HISTORY_FIXTURE=empty ./scripts/generate-release-changelog.sh example/flashclaw v27.1.12 "$commit" "$stage/empty"
cmp -- "$stage/expected-notes" "$stage/empty/release-notes.md"
[[ $(grep -c '^# \[' "$stage/empty/CHANGELOG.md") == 1 ]]

if HISTORY_FIXTURE=failed ./scripts/generate-release-changelog.sh example/flashclaw v27.1.12 "$commit" "$stage/fail"; then
    printf 'Expected a failed history fetch to stop generation\n' >&2
    exit 1
fi
[[ ! -e $stage/fail/CHANGELOG.md && ! -e $stage/fail/release-notes.md ]]
