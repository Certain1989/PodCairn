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
[[ ( $# == 2 || $# == 3 ) && "$1" = /* && ! -e "$1" && "$2" = /* && -d "$2" && ! -L "$2" ]]
output=$1
source_input=$2
local_target=${3:-}
if [[ $# == 3 ]]; then
    [[ "$local_target" =~ ^[a-z0-9._/-]+:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$ && "$local_target" != podcairn:candidate ]]
    if docker image inspect "$local_target" >/dev/null 2>&1; then
        echo 'local target already exists; refusing overwrite' >&2; exit 1
    fi
else
    [[ "${GITHUB_ACTIONS:-}" == true && "${GITHUB_RUN_ID:-}" =~ ^[1-9][0-9]{0,19}$ && "${GITHUB_RUN_ATTEMPT:-}" =~ ^[1-9][0-9]{0,8}$ ]]
fi
for name in ffmpeg-9.1.tar.xz ffmpeg-9.1.tar.xz.asc ffmpeg-devel.asc; do
    [[ -f "$source_input/$name" && ! -L "$source_input/$name" ]]
done
revision=$(git rev-parse HEAD)
version=$(cat pkg/podcairn/VERSION)
origin=$(git remote get-url origin)
origin=${origin%.git}
[[ "$revision" =~ ^[0-9a-f]{40}$ && "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
test -z "$(git status --porcelain --untracked-files=all --ignored)"
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/podcairn-native-decoder.XXXXXXXX")
suffix=${work##*.}
name="podcairn-decoder-${suffix,,}"
tag="podcairn:qualification-${suffix,,}"
builder_created=0
load_attempted=0
expected=''
cid=''
cleanup() {
    if [[ -n "$cid" ]]; then docker rm -f "$cid" >/dev/null || true; fi
    if [[ "$load_attempted" == 1 && -n "$expected" ]]; then
        # A failed load may have created the temporary tag. Never remove a
        # pre-existing tag or a tag whose current image is not ours.
        if [[ "$(docker image inspect --format '{{.Id}}' "$tag" 2>/dev/null || true)" == "$expected" ]]; then
            docker image rm "$tag" >/dev/null || true
        fi
    fi
    if [[ "$builder_created" == 1 ]]; then docker buildx rm "$name" >/dev/null || true; fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
[[ "$local_target" != "$tag" ]]
# Separate disposable builder; no global image or cache prune.
docker buildx create --name "$name" --driver docker-container --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
builder_created=1
common=(--builder "$name" --platform "linux/$arch" --progress=plain)
# Isolated build environment, no credentials or private runtime inputs.
build() { env -i PATH="$PATH" HOME="$HOME" BUILDX_GIT_CHECK_DIRTY=1 docker buildx build "${common[@]}" "$@"; }
build --file tools/decoder/Dockerfile.native --build-context "ffmpeg-source=$source_input" --provenance=false --target decoder-artifacts --output "type=local,dest=$work/export" . 2>&1 | tee "$work/export-build.log"
python3 -B tools/decoder/verify-artifacts.py "$work/export" "$arch"
fingerprint=$(awk '$1 ~ /^#[0-9]+$/ && $3 == "PODCAIRN_BUILDER_FINGERPRINT" && NF == 5 {print $4 " " $5}' "$work/export-build.log" | sort -u)
case "$arch" in
    amd64) [[ "$fingerprint" =~ ^x86_64\ [a-f0-9]{64}$ ]];;
    arm64) [[ "$fingerprint" =~ ^aarch64\ [a-f0-9]{64}$ ]];;
esac
# The already verified native export is the direct local named context for the
# app image. The runtime Dockerfile never invokes the compiler.
mkdir "$work/native"
# The final Dockerfile stage is runtime. Use the same implicit target as
# release builds, so provenance does not acquire an extra target argument.
build --build-arg DECODER_IMAGE=native-decoder --build-context "native-decoder=$work/export" \
    --provenance=mode=min --tag podcairn:candidate \
    --label "org.opencontainers.image.revision=$revision" --label "org.opencontainers.image.version=$version" \
    --label org.podcairn.decoder-source=same-run-native \
    --output "type=oci,dest=$work/native/platform.oci.tar,compression=gzip" \
    --metadata-file "$work/build-metadata.json" .
index=$(jq -er '."containerimage.digest"' "$work/build-metadata.json")
python3 -B tools/inspect-oci.py "$work/native/platform.oci.tar" "$index" "$revision" --origin "$origin" \
    --native "$arch" --arch "$arch" --docker-tar "$work/platform.tar" --load-tag "$tag" | tee "$work/inspection.txt"
expected=$(awk '/^expected loaded config / {print $4}' "$work/inspection.txt")
[[ "$expected" =~ ^sha256:[a-f0-9]{64}$ ]]
# Never overwrite a pre-existing image on a developer host.
if docker image inspect "$tag" >/dev/null 2>&1; then
    echo 'candidate tag already exists; use a clean qualification runner' >&2; exit 1
fi
load_attempted=1
docker load -i "$work/platform.tar"
[[ "$(docker image inspect --format '{{.Id}}' "$tag")" == "$expected" ]]
[[ "$(docker image inspect --format '{{.Architecture}} {{.Config.User}}' "$tag")" == "$arch nobody" ]]
cid=$(docker create "$expected")
docker cp "$cid:/podcairn-ffmpeg" "$work/distributed-decoder"
cmp "$work/distributed-decoder" "$work/export/podcairn-ffmpeg"
docker rm "$cid" >/dev/null
cid=''
# No production archive, config, network, elevated permissions or policy changes.
opts=(--rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges)
[[ "$(docker run "${opts[@]}" "$expected" --version)" == "PodCairn $(cat pkg/podcairn/VERSION)" ]]
install -m 0555 "$work/export/sandbox-test" "$work/canary"
install -m 0555 "$work/export/descriptor-test" "$work/descriptor"
fixture="$work/fixture"
install -m 0444 pkg/podcairn/testdata/episode.mp3 "$fixture"
mounts=(--mount "type=bind,src=$fixture,dst=/fixture,readonly")
docker run "${opts[@]}" "${mounts[@]}" --mount "type=bind,src=$work/canary,dst=/native-test,readonly" --entrypoint /native-test "$expected" /fixture
# Actual confined CLI, same byte sequence as the verified native export.
decode() {
    docker run "${opts[@]}" "${mounts[@]}" --mount "type=bind,src=$work/descriptor,dst=/native-test,readonly" --entrypoint /native-test "$expected"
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
# Print only hashes and locked native identities, not raw linker-map paths.
sha256sum "$work/export/podcairn-ffmpeg" | awk '{print "decoder-sha256=" $1}'
# Local outputs never contain a hosted producer receipt, even when called
# from a shell with Actions variables. Test by immutable image ID, not tag.
if [[ -n "$local_target" ]]; then
    if docker image inspect "$local_target" >/dev/null 2>&1; then
        echo 'local target appeared during qualification; refusing overwrite' >&2; exit 1
    fi
    docker tag "$expected" "$local_target"
    [[ "$(docker image inspect --format '{{.Id}}' "$local_target")" == "$expected" ]]
    exit 0
fi
# Only after every qualification step succeeds, record the exact same image,
# source and decoder. No registry publication occurs here.
python3 -B tools/decoder/native-handoff.py record "$work/native" "$work/export" \
    --arch "$arch" --index "$index" --fingerprint "${fingerprint#* }"
mkdir "$output"
mkdir "$output/native" "$output/test-decoder"
cp "$work/native/"* "$output/native/"
cp "$work/native/native.json" "$output/test-decoder/"
install -m 0555 "$work/export/podcairn-ffmpeg" "$output/test-decoder/podcairn-ffmpeg"
