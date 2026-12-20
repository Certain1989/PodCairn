#!/usr/bin/env bash
# Read-only local verification and recovery. No registry-writing mode.
set -euo pipefail
fail() { printf '%s\n' "$*" >&2; exit 1; }
source "$(dirname "${BASH_SOURCE[0]}")/oci-transport.sh"
[[ $# == 5 || $# == 6 ]] || fail "usage: $0 verify|verify-published ARCHIVE SHA256 INDEX REVISION [VERSION_TAG]"
mode=$1
[[ $mode == verify || $mode == verify-published ]] || fail "invalid mode"
archive=$(realpath -- "$2")
checksum=$3
index=$4
revision=$5
[[ -f $archive && $archive != *:* ]] || fail "invalid archive path"
[[ $checksum =~ ^[0-9a-f]{64}$ && $index =~ ^sha256:[0-9a-f]{64}$ && $revision =~ ^[0-9a-f]{40}$ ]] || fail "invalid digest or revision"
[[ $(git rev-parse HEAD) == "$revision" && -z $(git status --porcelain) ]] || fail "checkout is not the exact clean source revision"
origin=$(git remote get-url origin)
origin=${origin%.git}
[[ $origin =~ ^https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || fail "expected a public HTTPS GitHub origin"
umask 077
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
# Snapshot before checking. Do not reopen the caller's mutable pathname.
cp -- "$archive" "$work/input.tar"
[[ $(sha256sum "$work/input.tar" | cut -d ' ' -f1) == "$checksum" ]] || fail "archive checksum mismatch"
python3 -B tools/inspect-oci.py "$work/input.tar" "$index" "$revision" --origin "$origin" | tee "$work/inspection.txt"
require_skopeo
verify_local_transfer "$work/input.tar" "$index" "$work" "$revision" "$origin"
if [[ $mode == verify ]]; then
    [[ $# == 5 ]] || fail "verify does not take a tag"
    echo "Local transfer verified; no registry write"
    exit 0
fi
[[ $# == 6 ]] || fail "an explicit version tag is required"
tag=$6
[[ $origin == https://github.com/Certain1989/PodCairn ]] || fail "published verification requires canonical source origin"
[[ $tag =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(alpha|beta|rc)\.[1-9][0-9]{0,3})?$ ]] || fail "only an explicit release or pre-release version tag is allowed"
version=${tag#v}
[[ $(cat pkg/podcairn/VERSION) == "$version" ]] || fail "version tag does not match application version"
target="docker://ghcr.io/certain1989/podcairn:$version"
# Recovery is read-only and works with the previously approved local bytes
# even if qualification evidence has since expired. No admission to publish.
verify_anonymous_transfer "$work/input.tar" "$index" "$target" "$work"
printf 'Existing public version %s matches approved index %s; no writes performed.\n' "$version" "$index"
