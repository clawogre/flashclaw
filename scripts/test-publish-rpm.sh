#!/bin/bash
set -euo pipefail

publish_script=$(cd -- "$(dirname -- "$0")" && pwd -P)/publish-rpm.sh
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
mkdir -p -- "$scratch/bin" "$scratch/source/scripts" "$scratch/out"

export TEST_ROOT=$scratch
export TEST_GIT
TEST_GIT=$(command -v git)
export TEST_TAG=v26.12.8 TEST_FILE=flashclaw-26.12.8-1.x86_64.rpm
export TEST_TOKEN=fixture-package-token
export TEST_MODE=normal
source_dir=$scratch/source
output=$scratch/out

cat >"$source_dir/scripts/build-rpm.sh" <<'MOCK'
#!/bin/bash
set -eu
[[ ! ${GITEA_PACKAGE_TOKEN+x} && ! ${package_token+x} ]]
printf 'build\n' >>"$TEST_ROOT/builds"
printf '%s\n' "$TEST_COMMIT" >"$1/$TEST_FILE"
MOCK
chmod +x "$source_dir/scripts/build-rpm.sh"
git -C "$source_dir" init -q
git -C "$source_dir" config user.name 'RPM fixture'
git -C "$source_dir" config user.email 'rpm-fixture@example.invalid'
git -C "$source_dir" add scripts/build-rpm.sh
git -C "$source_dir" -c commit.gpgsign=false commit -qm 'Build fixture'
git -C "$source_dir" -c tag.gpgSign=false tag -a "$TEST_TAG" -m 'Release fixture'
git -C "$source_dir" remote add origin ssh://git@git.wolfogre.com:3022/clawogre/flashclaw.git
git clone -q --bare -- "$source_dir" "$scratch/remote"
export TEST_COMMIT
TEST_COMMIT=$(git -C "$source_dir" rev-parse HEAD)

cat >"$scratch/bin/mock" <<'MOCK'
#!/bin/bash
set -euo pipefail
[[ ! ${GITEA_PACKAGE_TOKEN+x} && ! ${package_token+x} ]]
case ${0##*/} in
    git)
        if [[ ${1:-} == ls-remote ]]; then
            [[ $# == 6 && $2 == --exit-code && $3 == --tags && $4 == origin ]]
            if [[ $TEST_MODE == mismatched-tag ]]; then
                printf '0000000000000000000000000000000000000000\t%s\n' "$5"
            else
                "$TEST_GIT" ls-remote --exit-code --tags "$TEST_ROOT/remote" "$5" "$6"
            fi
        else
            exec "$TEST_GIT" "$@"
        fi
        ;;
    rpm)
        case $1 in
            --eval) printf 'x86_64\n' ;;
            -qp) [[ -f $4 ]]; printf 'flashclaw 26.12.8 1 x86_64' ;;
            -K) [[ $2 == --nosignature && -s $3 ]] ;;
            *) exit 90 ;;
        esac
        ;;
    rpm2cpio) cat -- "$1" ;;
    cpio) cat ;;
    go)
        [[ $1 == version && $2 == -m ]]
        printf '\tbuild\tvcs.revision=%s\n\tbuild\tvcs.modified=false\n' "$(cat -- "$3")"
        ;;
    curl)
        [[ $1 == -q && $2 == --config && $3 == '-' ]]
        IFS= read -r header
        [[ $header == "header = \"Authorization: token $TEST_TOKEN\"" ]]
        shift 3
        method=GET response= artifact=
        while [[ $# -gt 1 ]]; do
            case $1 in
                --silent) shift ;;
                --proto|--connect-timeout|--max-time|--write-out) shift 2 ;;
                --output) response=$2; shift 2 ;;
                --upload-file) method=PUT; artifact=$2; shift 2 ;;
                *) exit 91 ;;
            esac
        done
        [[ $# == 1 && $1 == "https://git.wolfogre.com/api/packages/clawogre/generic/flashclaw/${TEST_TAG#v}/$TEST_FILE" ]]
        [[ -n $response ]]
        printf '%s\n' "$method" >>"$TEST_ROOT/calls"
        stored=$TEST_ROOT/registry
        if [[ $method == GET ]]; then
            case $TEST_MODE in
                preflight-error) printf 403; exit 0 ;;
                redirect) printf 302; exit 0 ;;
            esac
            if [[ -f $stored ]]; then
                cp -- "$stored" "$response"
                printf 200
            else
                printf '%s\n' "$TEST_TOKEN" >"$response"
                printf 404
            fi
        else
            case $TEST_MODE in
                unauthorized) printf '%s\n' "$TEST_TOKEN" >"$response"; printf 401 ;;
                conflict-other|corrupt-download) printf 'different RPM\n' >"$stored"; [[ $TEST_MODE == conflict-other ]] && printf 409 || printf 201 ;;
                *)
                    [[ ! -e $stored ]]
                    cp -- "$artifact" "$stored"
                    case $TEST_MODE in
                        conflict) printf 409 ;;
                        transport) exit 28 ;;
                        *) printf 201 ;;
                    esac
                    ;;
            esac
        fi
        ;;
    *) exit 92 ;;
esac
MOCK
chmod +x "$scratch/bin/mock"
for tool in git rpm rpm2cpio cpio go curl; do ln -s mock "$scratch/bin/$tool"; done
export PATH="$scratch/bin:$PATH"

run() {
    local outcome=$1 expected=$2 rc=0
    shift 2
    GITEA_PACKAGE_TOKEN=$TEST_TOKEN bash -x "$publish_script" "$@" "$TEST_TAG" "$source_dir" "$output" >"$scratch/log" 2>&1 || rc=$?
    if ! { [[ $outcome == pass && $rc == 0 ]] || [[ $outcome == fail && $rc != 0 ]]; }; then
        printf 'Unexpected exit %s (wanted %s).\n' "$rc" "$outcome" >&2
        exit 1
    fi
    if grep -Fq -- "$TEST_TOKEN" "$scratch/log"; then
        printf 'Fixture credential leaked into output.\n' >&2
        exit 1
    fi
    if ! grep -Fq -- "$expected" "$scratch/log"; then
        cat -- "$scratch/log" >&2
        printf 'Missing expected output: %s\n' "$expected" >&2
        exit 1
    fi
}

calls() {
    local actual
    actual=$(paste -sd ' ' "$scratch/calls")
    [[ $actual == "$1" ]] || { printf 'Expected registry calls %s, got %s\n' "$1" "$actual" >&2; exit 1; }
    : >"$scratch/calls"
}

: >"$scratch/calls"
run pass 'Build/check only'
calls ''
test -s "$output/$TEST_FILE"

run pass 'Verified download' --publish
calls 'GET PUT GET'
run pass 'already published' --publish
calls 'GET'
printf 'build\n' | cmp - "$scratch/builds"

printf 'different RPM\n' >"$scratch/registry"
run fail 'refusing to overwrite' --publish
calls 'GET'

for mode in conflict transport; do
    rm -f -- "$scratch/registry"
    TEST_MODE=$mode run pass 'Verified download' --publish
    calls 'GET PUT GET'
done
for mode in conflict-other corrupt-download; do
    rm -f -- "$scratch/registry"
    TEST_MODE=$mode run fail 'refusing to overwrite' --publish
    calls 'GET PUT GET'
done
rm -f -- "$scratch/registry"
TEST_MODE=unauthorized run fail 'HTTP 401' --publish
calls 'GET PUT'
TEST_MODE=preflight-error run fail 'HTTP 403' --publish
calls 'GET'
TEST_MODE=redirect run fail 'HTTP 302' --publish
calls 'GET'
TEST_MODE=mismatched-tag run fail 'Local and remote tags do not match' --publish
calls ''
touch -- "$source_dir/untracked"
run fail 'checkout must be clean' --publish
calls ''
rm -- "$source_dir/untracked"
printf 'wrong commit\n' >"$output/$TEST_FILE"
run fail 'not built from the clean' --publish
calls ''
printf 'RPM publisher tests passed (mock registry, local Git).\n'
