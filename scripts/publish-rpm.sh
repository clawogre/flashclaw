#!/bin/bash
# Keep the registry token out of xtrace, subprocess environments, and argv.
set +x
set -euo pipefail
umask 077

usage() {
    printf 'Usage: %s [--publish] <tag> <tag-checkout> <existing-output-directory>\n' "$0"
}

die() {
    printf '%s\n' "$*" >&2
    exit 1
}

publish=false
case ${1:-} in
    --help|-h) usage; exit 0 ;;
    --publish) publish=true; shift ;;
esac
if [[ $# -ne 3 ]]; then
    usage >&2
    exit 2
fi

tag=$1
[[ $tag =~ ^v[0-9]{2}\.(0?[1-9]|1[0-2])\.[1-9][0-9]*$ ]] || die "Not a release tag: $tag"
unset package_token
package_token=${GITEA_PACKAGE_TOKEN:-}
unset GITEA_PACKAGE_TOKEN
if $publish; then
    [[ $package_token =~ ^[a-zA-Z0-9_.-]+$ ]] || die 'Set GITEA_PACKAGE_TOKEN to a valid Gitea token with write:package permission.'
fi

output=$(cd -- "$3" && pwd -P)
cd -- "$2"
source_dir=$(pwd -P)
[[ -z $(git rev-parse --show-prefix) && $(git rev-parse --is-inside-work-tree) == true ]] || die 'Specify the root of the release checkout.'
[[ $output/ != "$source_dir/"* ]] || die 'Keep RPM output outside the release checkout.'
status=$(git status --porcelain --untracked-files=all)
[[ -z $status ]] || die 'Release checkout must be clean.'
origin=$(git remote get-url --all origin)
case ${origin%.git} in
    ssh://git@git.wolfogre.com:3022/clawogre/flashclaw|ssh://git.wolfogre.com:3022/clawogre/flashclaw|https://git.wolfogre.com/clawogre/flashclaw) ;;
    *) die 'origin must be the official FlashClaw repository.' ;;
esac

ref="refs/tags/$tag"
object=$(git rev-parse --verify "$ref^{tag}") || die "No local annotated tag $tag. Fetch the release tag first."
commit=$(git rev-parse --verify "$ref^{commit}")
[[ $(git rev-parse HEAD) == "$commit" ]] || die "Check out $tag before building."
remote_tags=$(GIT_TERMINAL_PROMPT=0 git ls-remote --exit-code --tags origin "$ref" "$ref^{}") || die "Cannot verify $tag on origin."
if ! grep -Fxq -- "$object"$'\t'"$ref" <<<"$remote_tags" ||
    ! grep -Fxq -- "$commit"$'\t'"$ref^{}" <<<"$remote_tags"; then
    die "Local and remote tags do not match: $tag"
fi

arch=$(rpm --eval '%{_arch}')
case $arch in x86_64|aarch64) ;; *) die "Unsupported RPM architecture: $arch" ;; esac
version=${tag#v}
file="flashclaw-$version-1.$arch.rpm"
artifact="$output/$file"
stage=$(mktemp -d -- "$output/.publish-rpm.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
staged="$stage/$file"
reused=false
if [[ -e $artifact || -L $artifact ]]; then
    [[ -f $artifact && ! -L $artifact ]] || die "Not a regular RPM file: $artifact"
    cp -- "$artifact" "$staged"
    reused=true
else
    ./scripts/build-rpm.sh "$stage"
fi

label=$(rpm -qp --queryformat '%{NAME} %{VERSION} %{RELEASE} %{ARCH}' "$staged")
[[ $label == "flashclaw $version 1 $arch" ]] || die 'Unexpected RPM name, version, release or architecture.'
rpm -K --nosignature "$staged" >/dev/null || die 'RPM digest verification failed.'
# Inspect Go provenance without executing an RPM payload or installation script.
rpm2cpio "$staged" | cpio --quiet -i --to-stdout './usr/bin/flashclaw' >"$stage/flashclaw"
buildinfo=$(go version -m "$stage/flashclaw")
if ! grep -Fxq -- $'\tbuild\tvcs.revision='"$commit" <<<"$buildinfo" ||
    ! grep -Fxq -- $'\tbuild\tvcs.modified=false' <<<"$buildinfo"; then
    die "RPM was not built from the clean $tag commit."
fi
if ! $reused; then
    ln -T -- "$staged" "$artifact" || die 'Could not save RPM without overwriting the output file.'
fi
hash=$(sha256sum <"$staged")
hash=${hash%% *}
printf 'RPM: %s\nSHA-256: %s\n' "$artifact" "$hash"
if ! $publish; then
    printf 'Build/check only; no Package Registry request was made. Use --publish to upload.\n'
    exit 0
fi

url="https://git.wolfogre.com/api/packages/clawogre/generic/flashclaw/$version/$file"
response="$stage/response"
request() {
    # Disable curlrc and redirects so the credential is only sent to this URL.
    printf 'header = "Authorization: token %s"\n' "$package_token" |
        curl -q --config - --silent --proto '=https' --connect-timeout 10 --max-time 180 \
            --output "$response" --write-out '%{http_code}' "$@" "$url"
}

verify_download() {
    local downloaded
    downloaded=$(sha256sum <"$response")
    [[ ${downloaded%% *} == "$hash" ]] || die 'Registry file differs from the local RPM; refusing to overwrite it.'
    printf 'Verified download: %s\n' "$url"
}

status=$(request) || die 'Could not read the Package Registry; no upload attempted.'
case $status in
    200)
        verify_download
        printf 'The identical RPM is already published.\n'
        exit 0
        ;;
    404) ;;
    *) die "Registry preflight returned HTTP $status; no upload attempted." ;;
esac

if status=$(request --upload-file "$staged"); then
    case $status in
        201) ;;
        409|5[0-9][0-9]) printf 'Upload returned HTTP %s; checking registry before any retry.\n' "$status" ;;
        *) die "RPM upload failed (HTTP $status)." ;;
    esac
else
    printf 'Upload transport failed; checking registry before any retry.\n' >&2
fi
status=$(request) || die 'Unable to verify the upload; check the registry before retrying.'
[[ $status == 200 ]] || die "Unable to verify the upload (HTTP $status); check the registry before retrying."
verify_download
