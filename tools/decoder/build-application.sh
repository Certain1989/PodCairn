#!/usr/bin/env sh
# SPDX-License-Identifier: MIT
# Build an application OCI image from an owner-admitted, immutable component pin.
set -eu
test "$#" -ge 2 && test "$#" -le 5
arch=$1
output=$2
test_decoder_output=${3:-}
component_package_output=${4:-}
image_tag=${5:-podcairn:candidate}
case "$arch" in
  amd64) platform=amd64;;
  arm64) platform=arm64;;
  *) echo "unsupported architecture" >&2; exit 2;;
esac
load_image=0
existing_image=0
if [ "$output" = --load ]; then
  load_image=1
  case "$image_tag" in
    podcairn:*) case "$image_tag" in *[!A-Za-z0-9_.:/-]*|*:|*/*/*) echo "invalid local image tag" >&2; exit 2;; esac;;
    *) echo "local image tag must use the podcairn repository" >&2; exit 2;;
  esac
  if docker image inspect "$image_tag" >/dev/null 2>&1; then existing_image=1; fi
else
  case "$output" in /*) ;; *) echo "output path must be absolute" >&2; exit 2;; esac
  test ! -e "$output" && test ! -L "$output"
fi
if [ -n "$test_decoder_output" ]; then
  case "$test_decoder_output" in /*) ;; *) echo "test decoder output path must be absolute" >&2; exit 2;; esac
  test ! -e "$test_decoder_output" && test ! -L "$test_decoder_output"
fi
if [ -n "$component_package_output" ]; then
  case "$component_package_output" in /*) ;; *) echo "component package output path must be absolute" >&2; exit 2;; esac
  test ! -e "$component_package_output" && test ! -L "$component_package_output"
fi
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$root"
pin=$(python3 -B tools/decoder/component-consumer.py resolve --arch "$arch")
command -v docker >/dev/null
command -v jq >/dev/null
command -v sha256sum >/dev/null
image=$(printf '%s' "$pin" | jq -er .image)
manifest_sha=$(printf '%s' "$pin" | jq -er .manifest_sha256)
revision=$(git rev-parse HEAD)
version=$(cat pkg/podcairn/VERSION)
test -z "$(git status --porcelain --untracked-files=all --ignored)"
case "$(uname -m):$arch" in x86_64:amd64|aarch64:arm64) ;; *) echo "native app builder required" >&2; exit 1;; esac
tmp=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-app-component.XXXXXXXX")
name="podcairn-app-$(basename "$tmp" | tr '[:upper:]' '[:lower:]')"
builder_created=0
cid=
cleanup() {
  if [ -n "$cid" ]; then docker rm -f "$cid" >/dev/null 2>&1 || true; fi
  if [ "$builder_created" -eq 1 ]; then docker buildx rm "$name" >/dev/null 2>&1 || true; fi
  rm -rf -- "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
docker pull --platform "linux/$platform" "$image"
test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")" = "linux/$platform"
# Read the actual stored image, not a container's daemon-created init layer.
image_id=$(docker image inspect --format '{{.Id}}' "$image")
docker image save --platform "linux/$platform" "$image_id" > "$tmp/component-image.tar"
python3 -B tools/decoder/component-consumer.py extract-image-layer \
  "$tmp/component-image.tar" "$tmp/component-rootfs.tar" --arch "$arch" --image-id "$image_id"
if [ -n "$component_package_output" ]; then
  python3 -B tools/decoder/component-consumer.py stage-rootfs "$tmp/component-rootfs.tar" "$tmp/decoder-component" \
    --arch "$arch" --manifest-sha256 "$manifest_sha" --package-output "$component_package_output"
else
  python3 -B tools/decoder/component-consumer.py stage-rootfs "$tmp/component-rootfs.tar" "$tmp/decoder-component" \
    --arch "$arch" --manifest-sha256 "$manifest_sha"
fi
if [ -n "$test_decoder_output" ]; then
  cp -a -- "$tmp/decoder-component" "$test_decoder_output"
fi
if [ "$existing_image" -eq 1 ]; then
  test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image_tag")" = "linux/$platform"
  test "$(docker image inspect --format '{{.Config.User}}' "$image_tag")" = nobody
  test "$(docker image inspect --format '{{index .Config.Labels \"org.opencontainers.image.revision\"}}' "$image_tag")" = "$revision"
  test "$(docker image inspect --format '{{index .Config.Labels \"org.opencontainers.image.version\"}}' "$image_tag")" = "$version"
  test "$(docker image inspect --format '{{index .Config.Labels \"org.podcairn.decoder-component\"}}' "$image_tag")" = "$image"
  cid=$(docker create "$image_tag")
  docker cp "$cid:/podcairn-ffmpeg" "$tmp/distributed-decoder"
  cmp "$tmp/distributed-decoder" "$tmp/decoder-component/podcairn-ffmpeg"
  docker rm "$cid" >/dev/null
  cid=
  echo 'Existing local application image matches the current source and admitted decoder component'
  exit 0
fi
docker buildx create --name "$name" --driver docker-container \
  --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
builder_created=1
if [ "$load_image" -eq 1 ]; then
  if ! env -i PATH="$PATH" HOME="$HOME" BUILDX_GIT_CHECK_DIRTY=1 docker buildx build \
    --builder "$name" --platform "linux/$platform" --progress=plain \
    --build-arg "DECODER_COMPONENT_IMAGE=$image" \
    --label "org.opencontainers.image.revision=$revision" \
    --label "org.opencontainers.image.version=$version" \
    --label "org.podcairn.decoder-component=$image" \
    --tag "$image_tag" --load . > "$tmp/build.log" 2>&1; then
    cat "$tmp/build.log"
    exit 1
  fi
else
  if ! env -i PATH="$PATH" HOME="$HOME" BUILDX_GIT_CHECK_DIRTY=1 docker buildx build \
    --builder "$name" --platform "linux/$platform" --progress=plain \
    --build-arg "DECODER_COMPONENT_IMAGE=$image" \
    --provenance=mode=min --tag podcairn:candidate \
    --label "org.opencontainers.image.revision=$revision" \
    --label "org.opencontainers.image.version=$version" \
    --label "org.podcairn.decoder-component=$image" \
    --output "type=oci,dest=$output,compression=gzip" . > "$tmp/build.log" 2>&1; then
    cat "$tmp/build.log"
    exit 1
  fi
fi
cat "$tmp/build.log"
fingerprint=$(awk '$1 ~ /^#[0-9]+$/ && $3 == "PODCAIRN_BUILDER_FINGERPRINT" && NF == 5 {print $4 " " $5}' "$tmp/build.log" | sort -u)
case "$arch" in amd64) machine=x86_64;; arm64) machine=aarch64;; esac
printf '%s\n' "$fingerprint" | grep -Eq "^$machine [a-f0-9]{64}$"
printf 'APP_BUILDER_FINGERPRINT %s\n' "${fingerprint##* }"
if [ "$load_image" -eq 1 ]; then
  test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image_tag")" = "linux/$platform"
  test "$(docker image inspect --format '{{.Config.User}}' "$image_tag")" = nobody
  test "$(docker image inspect --format '{{index .Config.Labels \"org.opencontainers.image.version\"}}' "$image_tag")" = "$version"
  cid=$(docker create "$image_tag")
  docker cp "$cid:/podcairn-ffmpeg" "$tmp/distributed-decoder"
  cmp "$tmp/distributed-decoder" "$tmp/decoder-component/podcairn-ffmpeg"
  docker rm "$cid" >/dev/null
  cid=
  echo 'Loaded local application image verified against the admitted decoder component'
fi
