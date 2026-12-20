#!/usr/bin/env bash
# Called only by the manually dispatched, owner-gated release workflow.
# No rebuild; never replace a version tag. Reconcile partial publication manually.
set -euo pipefail
umask 077
fail(){ echo "$*" >&2; exit 1; }
source "$(dirname "${BASH_SOURCE[0]}")/oci-transport.sh"
[[ $# == 7 ]] || fail 'Invalid publication arguments'
mode=$1; shift
[[ $mode == verify || $mode == stage-source || $mode == publish ]] || fail 'Invalid publication mode'
tag=$1; revision=$2; run=$3; attempt=$4; index=$5; archive=$6
work=$(mktemp -d "${RUNNER_TEMP:?}/podcairn-release.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
require_skopeo
python3 -B tools/prepare-release.py prepare "$@" "$work/candidate"
cd "$(git rev-parse --show-toplevel)"
image=$work/candidate/podcairn.oci.tar
verify_local_transfer "$image" "$index" "$work" "$revision" "https://github.com/Certain1989/PodCairn"
if [[ $mode == verify ]]; then exit 0; fi
# Owner dispatch and exact main/tag/run checked again before using write access.
python3 -B tools/prepare-release.py recheck "$@" "$work/candidate"
version=${tag#v}
if [[ $mode == stage-source ]]; then
    # No registry writes. Owner reviews and explicitly publishes the draft
    # before a separate dispatch is authorized to publish the container.
    cp "docs/releases/$tag.md" "$work/notes.md"
    printf '\n## Corresponding source and qualified container\n\nThe source assets accompany the separately invoked LGPL-2.1-or-later FFmpeg CLI and native runtime inputs. See `native-source-binding.json` for exact hashes. Container publication requires a separate owner-approved operation.\n\n`ghcr.io/certain1989/podcairn:%s@%s`\n\nSource revision: `%s`\n\nOCI archive SHA-256: `%s`\n\nQualification run: %s (attempt %s).\n' "$version" "$index" "$revision" "$archive" "$run" "$attempt" >> "$work/notes.md"
    stability=()
    if [[ $version == *-* ]]; then stability=(--prerelease); fi
    gh release create "$tag" --repo Certain1989/PodCairn --verify-tag --draft "${stability[@]}" --latest=false --title "PodCairn $version" --notes-file "$work/notes.md" "$work/candidate/scans/amd64.json" "$work/candidate/scans/arm64.json" "$work/candidate/sboms/"*.json "$work/candidate/sources/"*.json "$work/candidate/sources/"*.tar.gz "$work/candidate/sources/runtime/"*
    printf 'Draft source release staged for %s; no registry write.\n' "$tag"
    exit 0
fi
: "${GH_TOKEN:?missing ephemeral GitHub token}"
auth=$work/auth.json
printf '%s' "$GH_TOKEN" | skopeo login --authfile "$auth" --username "$GITHUB_ACTOR" --password-stdin ghcr.io
chmod 600 "$auth"
target="docker://ghcr.io/certain1989/podcairn:$version"
require_tag_absent "$target" "$auth" "$work"
require_public_package "$target" "$work"
python3 -B tools/release-scan-evidence.py check "$work/candidate/scans" "$work/candidate/inspection.txt" "$revision" "$index" "$archive"
# Check anonymous downloads, not merely authenticated metadata or a draft.
python3 -B tools/release-sources.py public "$tag" "$work/candidate"
python3 -B tools/prepare-release.py recheck "$@" "$work/candidate"
require_tag_absent "$target" "$auth" "$work"
skopeo copy --all --preserve-digests --dest-authfile "$auth" "oci:$work/layout:verified" "$target"
verify_anonymous_transfer "$image" "$index" "$target" "$work"
printf 'Verified version %s at %s; corresponding source is public.\n' "$tag" "$index"
