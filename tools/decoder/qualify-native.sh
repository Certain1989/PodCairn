#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Native build and real restricted-container qualification. No registry writes.
# Run from the exact application source checkout on a native Linux runner.
set -euo pipefail
umask 077
export LC_ALL=C
case "$(uname -m)" in x86_64) arch=amd64;; aarch64) arch=arm64;; *) exit 1;; esac
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root"
command -v docker >/dev/null
command -v python3 >/dev/null
command -v ffmpeg >/dev/null
[[ $# == 1 && "$1" = /* && ! -e "$1" ]]
output=$1
revision=$(git rev-parse HEAD)
version=$(cat pkg/podcairn/VERSION)
origin=$(git remote get-url origin)
origin=${origin%.git}
[[ "$revision" =~ ^[0-9a-f]{40}$ && "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
test -z "$(git status --porcelain --untracked-files=all --ignored)"
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/podcairn-native-decoder.XXXXXXXX")
suffix=${work##*.}
name="podcairn-decoder-${suffix,,}"
tag=podcairn:candidate
builder_created=0
image_created=0
restore_dockerfile=0
cid=''
cleanup() {
    status=$?
    trap - EXIT
    if [[ -n "$cid" ]]; then docker rm -f "$cid" >/dev/null || true; fi
    if [[ "$image_created" == 1 ]]; then docker image rm "$tag" >/dev/null || true; fi
    if [[ "$builder_created" == 1 ]]; then docker buildx rm "$name" >/dev/null || true; fi
    if [[ "$restore_dockerfile" == 1 ]]; then
        cp -p -- "$work/Dockerfile.original" "$root/Dockerfile" || status=1
    fi
    rm -rf -- "$work" || status=1
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
offline_args=()
provenance_args=()
git_dirty_check=1
if [[ -n "${PODCAIRN_BUILD_INPUT_BUNDLE:-}" ]]; then
    verified_inputs="$work/verified-inputs"
    python3 -B tools/build-input-bundle.py verify "$PODCAIRN_BUILD_INPUT_BUNDLE" \
        --revision "$revision" --extract "$verified_inputs"
    cp -p -- Dockerfile "$work/Dockerfile.original"
    restore_dockerfile=1
    python3 -B tools/build-input-bundle.py offline-dockerfile "$work/Dockerfile.offline"
    install -m 0644 "$work/Dockerfile.offline" Dockerfile
    offline_args+=(--build-context "podcairn-inputs=$verified_inputs")
    provenance_args+=(--offline-inputs)
    # The generated recipe differs by the verified offline input mounts only.
    # Source cleanliness was checked above; preserve VCS provenance without
    # asking BuildKit to reject this controlled temporary recipe replacement.
    git_dirty_check=0
fi
# Separate disposable builder; no global image or cache prune.
docker buildx create --name "$name" --driver docker-container --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
builder_created=1
common=(--builder "$name" --platform "linux/$arch" --progress=plain "${offline_args[@]}")
# Isolated build environment, no credentials or private runtime inputs.
build() { env -i PATH="$PATH" HOME="$HOME" "BUILDX_GIT_CHECK_DIRTY=$git_dirty_check" docker buildx build "${common[@]}" "$@"; }
cold_args=()
if [[ -n "${PODCAIRN_BUILD_INPUT_BUNDLE:-}" ]]; then cold_args+=(--no-cache); fi
build "${cold_args[@]}" --provenance=false --target decoder-artifacts --output "type=local,dest=$work/export" . 2>&1 | tee "$work/export-build.log"
python3 -B tools/decoder/verify-artifacts.py "$work/export" "$arch"
fingerprint=$(awk '$1 ~ /^#[0-9]+$/ && $3 == "PODCAIRN_BUILDER_FINGERPRINT" && NF == 5 {print $4 " " $5}' "$work/export-build.log" | sort -u)
case "$arch" in
    amd64) [[ "$fingerprint" =~ ^x86_64\ [a-f0-9]{64}$ ]];;
    arm64) [[ "$fingerprint" =~ ^aarch64\ [a-f0-9]{64}$ ]];;
esac
mkdir "$work/native"
# The final Dockerfile stage is runtime. Use the same implicit target as
# release builds, so provenance does not acquire an extra target argument.
build --provenance=mode=min --tag "$tag" \
    --label "org.opencontainers.image.revision=$revision" --label "org.opencontainers.image.version=$version" \
    --output "type=oci,dest=$work/native/platform.oci.tar,compression=gzip" \
    --metadata-file "$work/build-metadata.json" .
index=$(jq -er '."containerimage.digest"' "$work/build-metadata.json")
python3 -B tools/inspect-oci.py "$work/native/platform.oci.tar" "$index" "$revision" --origin "$origin" \
    --native "$arch" "${provenance_args[@]}" --arch "$arch" --docker-tar "$work/platform.tar" | tee "$work/inspection.txt"
if [[ -n "${PODCAIRN_BUILD_INPUT_BUNDLE:-}" ]]; then
    payload_context="$work/build-input-payload-context"
    mkdir "$payload_context"
    install -m 0644 -- "$PODCAIRN_BUILD_INPUT_BUNDLE" "$payload_context/podcairn-build-inputs.tar"
    payload_archive="$work/native/build-input-payload.oci.tar"
    payload_metadata="$work/build-input-payload-metadata.json"
    build --no-cache --provenance=false --file "$root/tools/build-inputs.Dockerfile" \
        --metadata-file "$payload_metadata" \
        --output "type=oci,dest=$payload_archive,compression=gzip" "$payload_context"
    payload_digest=$(jq -er '."containerimage.digest"' "$payload_metadata")
    python3 -B tools/inspect-build-input-oci.py "$payload_archive" "$payload_digest" "$arch" \
        "$PODCAIRN_BUILD_INPUT_BUNDLE" "$revision" "$verified_inputs"
fi
expected=$(awk '/^expected loaded config / {print $4}' "$work/inspection.txt")
# Never overwrite a pre-existing image on a developer host.
if docker image inspect "$tag" >/dev/null 2>&1; then
    echo 'candidate tag already exists; use a clean qualification runner' >&2; exit 1
fi
docker load -i "$work/platform.tar"
image_created=1
[[ "$(docker image inspect --format '{{.Id}}' "$tag")" == "$expected" ]]
[[ "$(docker image inspect --format '{{.Architecture}} {{.Config.User}}' "$tag")" == "$arch nobody" ]]
cid=$(docker create "$tag")
docker cp "$cid:/podcairn-ffmpeg" "$work/distributed-decoder"
cmp "$work/distributed-decoder" "$work/export/podcairn-ffmpeg"
docker rm "$cid" >/dev/null
cid=''
# No production archive, config, network, elevated permissions or policy changes.
opts=(--rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges)
[[ "$(docker run "${opts[@]}" "$tag" --version)" == "PodCairn $(cat pkg/podcairn/VERSION)" ]]
install -m 0555 "$work/export/sandbox-test" "$work/canary"
install -m 0555 "$work/export/descriptor-test" "$work/descriptor"
fixture="$work/fixture"
install -m 0444 pkg/podcairn/testdata/episode.mp3 "$fixture"
mounts=(--mount "type=bind,src=$fixture,dst=/fixture,readonly")
docker run "${opts[@]}" "${mounts[@]}" --mount "type=bind,src=$work/canary,dst=/native-test,readonly" --entrypoint /native-test "$tag" /fixture
# Actual confined CLI, same byte sequence as the verified native export.
decode() {
    docker run "${opts[@]}" "${mounts[@]}" --mount "type=bind,src=$work/descriptor,dst=/native-test,readonly" --entrypoint /native-test "$tag"
}
# Test all checked-in positive audio fixtures; generate the negative AAC cases
# from the independently generated tracked AAC fixtures using the independent host tool.
python3 -B tools/decoder/container-fixtures.py "$work/fixtures"
for path in "$work/fixtures"/positive/*; do
    install -m 0444 "$path" "$fixture"
    before=$(sha256sum "$fixture")
    decode
    [[ "$(sha256sum "$fixture")" == "$before" ]]
done
for path in "$work/fixtures"/negative/*; do
    install -m 0444 "$path" "$fixture"
    before=$(sha256sum "$fixture")
    status=0
    decode || status=$?
    # Distinguish an actual parser/decoder rejection from container invocation
    # failure, sandbox setup refusal, missing executable or a killed child.
    [[ "$status" == 183 || "$status" == 234 || "$status" == 1 ]]
    [[ "$(sha256sum "$fixture")" == "$before" ]]
done
printf 'Native %s runtime descriptor and confinement qualification passed\n' "$arch"
# Independent host media matrix and actual static Go acquisition/repair tests
# exercise the very same native decoder bytes; no test-only path in production.
python3 -B tools/decoder/test-decoder.py "$work/export/podcairn-ffmpeg" pkg/podcairn/testdata/media
PODCAIRN_TEST_DECODER="$work/export/podcairn-ffmpeg" PODCAIRN_REQUIRE_MEDIA_TOOLS=1 CGO_ENABLED=0 GOPROXY=off \
    go test -count=1 -timeout=180s -run '^(TestConfinedDecoder.*|TestConfinedVorbisCodebookNative|TestDecoderAdmissionAndMissingExecutable|TestVariablePacketPublicationVariants)$' ./pkg/podcairn
# Require the populated catalogue, native audio ingest, private RSS and
# restoration lifecycle on each architecture, not just decoder admission.
PODCAIRN_TEST_DECODER="$work/export/podcairn-ffmpeg" PODCAIRN_REQUIRE_MEDIA_TOOLS=1 CGO_ENABLED=0 GOPROXY=off \
    go test -json -count=1 -timeout=90s -run '^(TestRSSSemanticFixtureDelivery|TestRestoreForwardBaseline)$' ./pkg/podcairn | tee "$work/lifecycle-tests.jsonl"
python3 -B - "$work/lifecycle-tests.jsonl" <<'PYTEST'
import json
from pathlib import Path
import runpy
import sys
check = runpy.run_path("tools/race-shard.py")["check_events"]
check((json.loads(line) for line in Path(sys.argv[1]).read_text().splitlines()),
      expected=["TestRSSSemanticFixtureDelivery", "TestRestoreForwardBaseline"])
PYTEST
# Print only hashes and locked component identities, not raw linker-map paths.
sha256sum "$work/export/podcairn-ffmpeg" | awk '{print "decoder-sha256=" $1}'
# Only after every qualification step succeeds, record the exact same image,
# source and decoder. No registry publication occurs here.
python3 -B tools/decoder/native-handoff.py record "$work/native" "$work/export" \
    --arch "$arch" --index "$index" --fingerprint "${fingerprint#* }"
mkdir "$output"
mkdir "$output/native" "$output/test-decoder"
cp "$work/native/"* "$output/native/"
cp "$work/native/native.json" "$output/test-decoder/"
install -m 0555 "$work/export/podcairn-ffmpeg" "$output/test-decoder/podcairn-ffmpeg"
