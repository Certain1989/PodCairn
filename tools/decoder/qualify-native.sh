#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Native Debian build and real restricted-container qualification of a local
# image. No registry writes; the result is never a release candidate.
# Run from the exact application source checkout on a native Linux host.
set -euo pipefail
umask 077
export LC_ALL=C
case "$(uname -m)" in x86_64) arch=amd64;; aarch64) arch=arm64;; *) exit 1;; esac
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root"
command -v docker >/dev/null
command -v python3 >/dev/null
command -v ffmpeg >/dev/null
command -v jq >/dev/null
[[ $# == 2 && "$1" = /* && -d "$1" && ! -L "$1" ]]
source_input=$1
local_target=$2
[[ "$local_target" =~ ^[a-z0-9._/-]+:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$ && "$local_target" != podcairn:candidate ]]
if docker image inspect "$local_target" >/dev/null 2>&1; then
    echo 'local target already exists; refusing overwrite' >&2; exit 1
fi
for name in ffmpeg-9.1.tar.xz ffmpeg-9.1.tar.xz.asc ffmpeg-devel.asc; do
    [[ -f "$source_input/$name" && ! -L "$source_input/$name" ]]
done
test -z "$(git status --porcelain --untracked-files=all --ignored)"
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/podcairn-native-decoder.XXXXXXXX")
suffix=${work##*.}
name="podcairn-decoder-${suffix,,}"
tag="podcairn:qualification-${suffix,,}"
builder_created=0
expected=''
cid=''
cleanup() {
    if [[ -n "$cid" ]]; then docker rm -f "$cid" >/dev/null || true; fi
    # Never remove a pre-existing tag or a tag whose current image is not ours.
    if [[ -n "$expected" && "$(docker image inspect --format '{{.Id}}' "$tag" 2>/dev/null || true)" == "$expected" ]]; then
        docker image rm "$tag" >/dev/null || true
    fi
    if [[ "$builder_created" == 1 ]]; then docker buildx rm "$name" >/dev/null || true; fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
[[ "$local_target" != "$tag" ]]
if docker image inspect "$tag" >/dev/null 2>&1; then
    echo 'qualification tag already exists; refusing overwrite' >&2; exit 1
fi
# Frozen, signed Debian snapshot inputs for this architecture.
python3 -B tools/debian-inputs.py materialize tools/debian-inputs.json "$arch" "$work/context" --verify-https
# Separate disposable builder; no global image or cache prune.
docker buildx create --name "$name" --driver docker-container --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
builder_created=1
native=$(cat "$work/context/native-base")
go=$(cat "$work/context/go-base")
# Isolated build environment, no credentials or private runtime inputs.
build() { env -i PATH="$PATH" HOME="$HOME" docker buildx build --builder "$name" --platform "linux/$arch" --provenance=false --progress=plain "$@"; }
common=(--build-arg "DEBIAN_BASE=$native" --build-context "debian-inputs=$work/context" --secret id=snapshot-ca,src=/etc/ssl/certs/ca-certificates.crt)
build "${common[@]}" --build-context "ffmpeg-source=$source_input" --file tools/decoder/Dockerfile.native \
    --target debian-decoder-artifacts --output "type=local,dest=$work/native" .
python3 -B tools/debian-inventory.py "$work/native/evidence" "$arch" native "$work/native.json"
python3 -B tools/debian-proof.py "$work/native" "$work/native.json" "$arch"
# The verified native export is the only decoder context for the app image.
# The runtime Dockerfile stages never invoke the C compiler.
mkdir "$work/image"
install -m 0555 "$work/native/podcairn-ffmpeg" "$work/image/podcairn-ffmpeg"
cp -r "$work/native/notices" "$work/image/notices"
build "${common[@]}" --build-arg "DEBIAN_GO_BASE=$go" \
    --build-arg DECODER_IMAGE=native-decoder --build-context "native-decoder=$work/image" \
    --load --tag "$tag" --metadata-file "$work/image-metadata.json" .
expected=$(jq -er '."containerimage.config.digest"' "$work/image-metadata.json")
[[ "$expected" =~ ^sha256:[a-f0-9]{64}$ && "$(docker image inspect --format '{{.Id}}' "$tag")" == "$expected" ]]
[[ "$(docker image inspect --format '{{.Architecture}} {{.Config.User}}' "$expected")" == "$arch nobody" ]]
cid=$(docker create "$expected")
docker cp "$cid:/podcairn-ffmpeg" "$work/distributed-decoder"
cmp "$work/distributed-decoder" "$work/native/podcairn-ffmpeg"
docker cp "$cid:/licenses/ffmpeg" "$work/runtime-notices"
diff -r "$work/native/notices" "$work/runtime-notices"
docker rm "$cid" >/dev/null
cid=''
# No production archive, config, network, elevated permissions or policy changes.
opts=(--rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges)
[[ "$(docker run "${opts[@]}" "$expected" --version)" == "PodCairn $(cat pkg/podcairn/VERSION)" ]]
bash tools/decoder/qualify-decoder.sh "$expected" "$work/native"
# Print only hashes, not raw linker-map paths.
sha256sum "$work/native/podcairn-ffmpeg" | awk '{print "decoder-sha256=" $1}'
# Test by immutable image ID, not tag.
if docker image inspect "$local_target" >/dev/null 2>&1; then
    echo 'local target appeared during qualification; refusing overwrite' >&2; exit 1
fi
docker tag "$expected" "$local_target"
[[ "$(docker image inspect --format '{{.Id}}' "$local_target")" == "$expected" ]]
