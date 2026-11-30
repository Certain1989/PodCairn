#!/usr/bin/env bash
# Called only by the manually dispatched, owner-gated release workflow.
# No rebuild; never replace a version tag. Reconcile partial publication manually.
set -euo pipefail
umask 077
fail(){ echo "$*" >&2; exit 1; }
[[ $# == 7 ]] || fail 'Invalid publication arguments'
mode=$1; shift
[[ $mode == verify || $mode == publish ]] || fail 'Invalid publication mode'
tag=$1; revision=$2; run=$3; attempt=$4; index=$5; archive=$6
work=$(mktemp -d "${RUNNER_TEMP:?}/podcairn-release.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
[[ $(skopeo --version) == "skopeo version 1.13.3" ]] || fail "Unqualified registry transport version"
python3 -B tools/prepare-release.py prepare "$@" "$work/candidate"
cd "$(git rev-parse --show-toplevel)"
image=$work/candidate/podcairn.oci.tar
src="oci-archive:$image"
skopeo inspect --raw "$src" > "$work/index.json"
[[ sha256:$(sha256sum "$work/index.json" | cut -d ' ' -f1) == "$index" ]] || fail 'Transfer index mismatch'
skopeo copy --all --preserve-digests "$src" "oci:$work/layout:verified"
skopeo inspect --raw "oci:$work/layout:verified" > "$work/local-index.json"
python3 -B tools/compare-layout.py "$image" "$work/layout" "$work/local-index.json" "$index"
if [[ $mode == verify ]]; then exit 0; fi
# Owner dispatch and exact main/tag/run checked again before using write access.
python3 -B tools/prepare-release.py recheck "$@" "$work/candidate"
: "${GH_TOKEN:?missing ephemeral GitHub token}"
auth=$work/auth.json
printf '%s' "$GH_TOKEN" | skopeo login --authfile "$auth" --username "$GITHUB_ACTOR" --password-stdin ghcr.io
chmod 600 "$auth"
version=${tag#v}
target="docker://ghcr.io/certain1989/podcairn:$version"
if skopeo inspect --raw --authfile "$auth" "$target" > "$work/existing" 2> "$work/error"; then
    fail 'Version tag exists; no overwrite'
fi
grep -Eiq 'manifest unknown|name unknown' "$work/error" || fail 'Cannot establish tag absence'
python3 -B tools/release-scan-evidence.py check "$work/candidate/scans" "$work/candidate/inspection.txt" "$revision" "$index" "$archive"
python3 -B tools/prepare-release.py recheck "$@" "$work/candidate"
skopeo copy --all --preserve-digests --dest-authfile "$auth" "oci:$work/layout:verified" "$target"
# Verify anonymous registry access, not just the publisher's authenticated view.
skopeo inspect --raw --no-creds "$target" > "$work/published.json"
cmp "$work/index.json" "$work/published.json"
skopeo copy --all --preserve-digests --src-no-creds "$target" "oci:$work/roundtrip:verified"
skopeo inspect --raw "oci:$work/roundtrip:verified" > "$work/roundtrip-index.json"
python3 -B tools/compare-layout.py "$image" "$work/roundtrip" "$work/roundtrip-index.json" "$index"
# Do not publish the GitHub release automatically; retain a draft for owner review.
cp "docs/releases/$tag.md" "$work/notes.md"
printf '\n## Verified container image\n\n`ghcr.io/certain1989/podcairn:%s@%s`\n\nSource revision: `%s`\n\nOCI archive SHA-256: `%s`\n\nQualification run: %s (attempt %s).\n' "$version" "$index" "$revision" "$archive" "$run" "$attempt" >> "$work/notes.md"
gh release create "$tag" --repo Certain1989/PodCairn --verify-tag --draft --latest=false --title "PodCairn $version" --notes-file "$work/notes.md" "$work/candidate/scans/amd64.json" "$work/candidate/scans/arm64.json" "$work/candidate/sboms/"*.json
printf 'Verified version %s at %s; draft release created.\n' "$tag" "$index"
