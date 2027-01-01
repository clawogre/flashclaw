#!/usr/bin/env bash
set -euo pipefail

declare -Ar dedicated=(
  [feishu]=./internal/feishu
  [telegram]=./internal/telegram
  [codex]=./internal/model/codex
)
shard=${1-}
case "$shard" in
  feishu|telegram|codex)
    packages=("${dedicated[$shard]}")
    ;;
  remaining)
    # Capture the exit status before consuming the list. Process substitution
    # could silently accept a partial package list if go list failed.
    module=$(go list -m)
    listed=$(go list -race ./...)
    declare -A excluded=()
    for pkg in "${dedicated[@]}"; do
      excluded["$module/${pkg#./}"]=missing
    done
    packages=()
    while IFS= read -r pkg; do
      [[ -n $pkg ]] || continue
      if [[ ${excluded[$pkg]+set} ]]; then
        excluded[$pkg]=found
      else
        packages+=("$pkg")
      fi
    done <<< "$listed"
    for pkg in "${!excluded[@]}"; do
      if [[ ${excluded[$pkg]} != found ]]; then
        printf 'Dedicated package missing from go list -race ./...: %s\n' "$pkg" >&2
        exit 1
      fi
    done
    if ((${#packages[@]} == 0)); then
      printf 'No packages left for the remaining race shard.\n' >&2
      exit 1
    fi
    ;;
  *)
    printf 'Usage: bash scripts/ci-race.sh {feishu|telegram|codex|remaining}\n' >&2
    exit 2
    ;;
esac

printf 'Race shard %s: %s package(s)\n' "$shard" "${#packages[@]}"
printf '  %s\n' "${packages[@]}"
events=$(mktemp)
trap 'rm -f -- "$events"' EXIT
status=0
log_status=0
go test -race -count=1 -json "${packages[@]}" > "$events" || status=$?

# Keep normal logs at package level. On failure, include every Go output line.
jq -Rj --argjson status "$status" '
  . as $line
  | (try fromjson catch {Output: ($line + "\n")})
  | select($status != 0 or .Test == null)
  | .Output // empty
' "$events" || log_status=$?

{
  printf '\n### Race (%s): slowest results\n\n' "$shard"
  jq -Rnr '
    def slowest:
      sort_by(-.Elapsed) | .[:10][]
      | "    \(.Elapsed) s\t\(.Package)\(if .Test then " / " + (.Test | @json) else "" end)";
    [inputs | fromjson? | select((.Action == "pass" or .Action == "fail") and (.Elapsed // 0) > 0)] as $timings
    | "Packages:\n", ($timings | map(select(.Test == null)) | slowest),
      "\nTests:\n", ($timings | map(select(.Test != null)) | slowest)
  ' "$events"
} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}" || log_status=$?

# Diagnostics must never turn a failing go test into a passing job.
exit "$((status != 0 ? status : log_status))"
