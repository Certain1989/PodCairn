#!/usr/bin/env bash
# Local, owner-operated release tool. Never invoked to publish in CI.
set -euo pipefail
fail() { printf '%s\n' "$*" >&2; exit 1; }
[[ $# == 5 || $# == 6 ]] || fail "usage: $0 verify|publish ARCHIVE SHA256 INDEX REVISION [VERSION_TAG]"
mode=$1
[[ $mode == verify || $mode == publish ]] || fail "invalid mode"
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
[[ $(skopeo --version) == "skopeo version 1.13.3" ]] || fail "unqualified registry transport version"
src="oci-archive:$work/input.tar"
skopeo inspect --raw "$src" > "$work/index.json"
[[ sha256:$(sha256sum "$work/index.json" | cut -d ' ' -f1) == "$index" ]] || fail "transfer tool resolves a different index"
# Exercise the transfer path locally without contacting a registry.
skopeo copy --all --preserve-digests "$src" "oci:$work/layout:verified"
skopeo inspect --raw "oci:$work/layout:verified" > "$work/copied-index.json"
python3 -B tools/compare-layout.py "$work/input.tar" "$work/layout" "$work/copied-index.json" "$index"
if [[ $mode == verify ]]; then
    [[ $# == 5 ]] || fail "verify does not take a tag"
    echo "Local transfer verified; no registry write"
    exit 0
fi
[[ $# == 6 && -t 0 && -t 1 ]] || fail "publication requires an interactive owner session and version tag"
tag=$6
[[ $origin == https://github.com/Certain1989/PodCairn ]] || fail "publication requires canonical source origin"
[[ $tag =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || fail "only an explicit stable version tag is allowed"
version=${tag#v}
[[ $(cat pkg/podcairn/VERSION) == "$version" ]] || fail "version tag does not match application version"
run=${PODCAIRN_RELEASE_RUN_ID:?set the explicitly approved canonical Validate run ID}
attempt=${PODCAIRN_RELEASE_RUN_ATTEMPT:?set the explicitly approved complete run attempt}
check_refs() {
    [[ $(git rev-parse "refs/tags/$tag^{commit}") == "$revision" ]] || fail "local tag does not identify candidate"
    python3 -B tools/prepare-release.py manual-recheck "$tag" "$revision" "$run" "$attempt" "$index" "$checksum" "$work/approved"
}
check_scans() {
    python3 -B tools/release-scan-evidence.py check "$work/approved/scans" "$work/inspection.txt" "$revision" "$index" "$checksum"
}
# Reuse the canonical release admission and authenticate the downloaded archive,
# receipts and SBOMs. A caller-supplied receipt directory is not sufficient.
python3 -B tools/prepare-release.py manual-prepare "$tag" "$revision" "$run" "$attempt" "$index" "$checksum" "$work/approved"
cmp "$work/input.tar" "$work/approved/podcairn.oci.tar" || fail "local archive differs from approved canonical artifact"
check_scans
check_refs
auth=${PODCAIRN_RELEASE_AUTHFILE:?set a restricted owner-provisioned registry auth file}
[[ -f $auth && ! -L $auth && $(stat -c %u "$auth") == "$(id -u)" && $(stat -c %a "$auth") =~ ^(400|600)$ ]] || fail "auth file must be owner-only"
auth=$(realpath -- "$auth")
checkout=$(realpath -- "$(git rev-parse --show-toplevel)")
case "$auth" in "$checkout"|"$checkout"/*) fail "auth file must be outside checkout";; esac
# Serialize publishers sharing this checkout. Other hosts must be excluded
# operationally; the registry does not offer atomic tag reservation.
lock=$(git rev-parse --git-common-dir)/podcairn-publish.lock
exec 9>"$lock"
flock -n 9 || fail "another local publisher holds the lock"
target=${origin#https://github.com/}
target="docker://ghcr.io/${target,,}:$version"
check_absence() {
if skopeo inspect --raw --authfile "$auth" "$target" > "$work/existing" 2> "$work/error"; then
    fail "version tag already exists; refusing overwrite"
fi
grep -Eiq 'manifest unknown|name unknown' "$work/error" || fail "cannot establish tag absence; refusing publication"
}
check_absence
printf 'Only proceed with explicit release approval for %s, %s, %s.\n' "$revision" "$tag" "$index"
read -r -p "Type publish $tag $index: " confirm
[[ $confirm == "publish $tag $index" ]] || fail "publication not confirmed"
check_scans
check_refs
check_absence
# The final source is the private, already verified local layout.
src="oci:$work/layout:verified"
skopeo inspect --raw "$src" > "$work/final-index.json"
cmp "$work/index.json" "$work/final-index.json" || fail "staged index changed"
skopeo copy --all --preserve-digests --dest-authfile "$auth" "$src" "$target"
skopeo inspect --raw --no-creds "$target" > "$work/published.json" || fail "anonymous registry inspection failed"
cmp "$work/index.json" "$work/published.json" || fail "published index differs; stop and investigate"
skopeo copy --all --preserve-digests --src-no-creds "$target" "oci:$work/roundtrip:verified"
skopeo inspect --raw "oci:$work/roundtrip:verified" > "$work/roundtrip-index.json"
python3 -B tools/compare-layout.py "$work/input.tar" "$work/roundtrip" "$work/roundtrip-index.json" "$index"
printf 'Published exact index %s at %s\n' "$index" "$target"
