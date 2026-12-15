#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Pull and verify one exact owner-admitted component package without building it.
set -euo pipefail
test "$#" -eq 2
arch=$1
output=$2
case "$arch" in
  amd64) platform=amd64;;
  arm64) platform=arm64;;
  *) echo "unsupported component architecture" >&2; exit 2;;
esac
case "$output" in /*) ;; *) echo "component output path must be absolute" >&2; exit 2;; esac
test ! -e "$output" && test ! -L "$output"
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$root"
command -v docker >/dev/null
command -v jq >/dev/null
pin=$(python3 -B tools/decoder/component-consumer.py resolve --arch "$arch")
image=$(printf '%s' "$pin" | jq -er .image)
manifest=$(printf '%s' "$pin" | jq -er .manifest_sha256)
work=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-admitted-component.XXXXXXXX")
cleanup() { rm -rf -- "$work"; }
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
docker pull --platform "linux/$platform" "$image"
test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")" = "linux/$platform"
image_id=$(docker image inspect --format '{{.Id}}' "$image")
docker image save --platform "linux/$platform" "$image_id" > "$work/component-image.tar"
python3 -B tools/decoder/component-consumer.py extract-image-layer \
  "$work/component-image.tar" "$work/component-rootfs.tar" --arch "$arch" --image-id "$image_id"
python3 -B tools/decoder/component-consumer.py stage-rootfs \
  "$work/component-rootfs.tar" "$work/staged" --arch "$arch" \
  --manifest-sha256 "$manifest" --package-output "$output"
python3 -B tools/decoder/component.py verify-consumed "$output" --arch "$arch"
