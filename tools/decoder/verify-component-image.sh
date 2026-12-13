#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Read a local OCI component through the container daemon and re-admit its rootfs.
set -euo pipefail
test "$#" -eq 3
package=$1
arch=$2
archive=$3
case "$arch" in
  amd64) platform=amd64;;
  arm64) platform=arm64;;
  *) echo "unsupported architecture" >&2; exit 2;;
esac
case "$package" in /*) ;; *) echo "component package path must be absolute" >&2; exit 2;; esac
case "$archive" in /*) ;; *) echo "component OCI archive path must be absolute" >&2; exit 2;; esac
test -d "$package" && test ! -L "$package"
test -f "$archive" && test ! -L "$archive"
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$root"
command -v docker >/dev/null
command -v skopeo >/dev/null
command -v sha256sum >/dev/null
python3 -B tools/decoder/component.py verify "$package" --arch "$arch"
image="podcairn-decoder-component:$arch-review"
if docker image inspect "$image" >/dev/null 2>&1; then
  echo "component readback image tag already exists" >&2
  exit 1
fi
tmp=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-component-readback.XXXXXXXX")
cid=
loaded=0
cleanup() {
  status=$?
  trap - EXIT HUP INT TERM
  if [ -n "$cid" ]; then
    if docker rm "$cid" >/dev/null; then cid=; elif [ "$status" -eq 0 ]; then status=1; fi
  fi
  if [ "$loaded" -eq 1 ]; then
    if docker image rm "$image" >/dev/null; then loaded=0; elif [ "$status" -eq 0 ]; then status=1; fi
  fi
  if ! rm -rf -- "$tmp" && [ "$status" -eq 0 ]; then status=1; fi
  exit "$status"
}
trap cleanup EXIT HUP INT TERM
# The assembly runner may differ from the architecture of this data-only image.
skopeo --override-os linux --override-arch "$platform" copy "oci-archive:$archive" "docker-daemon:$image"
loaded=1
test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")" = "linux/$platform"
cid=$(docker create --platform "linux/$platform" "$image" /podcairn-ffmpeg)
test -n "$cid"
docker export "$cid" > "$tmp/component-rootfs.tar"
docker rm "$cid" >/dev/null
cid=
manifest_sha=$(sha256sum "$package/component.json" | cut -d ' ' -f1)
python3 -B tools/decoder/component-consumer.py stage-rootfs "$tmp/component-rootfs.tar" "$tmp/staged" \
  --arch "$arch" --manifest-sha256 "$manifest_sha"
cmp "$package/podcairn-ffmpeg" "$tmp/staged/podcairn-ffmpeg"
diff -r --no-dereference "$package/notices" "$tmp/staged/notices"
printf 'Verified local OCI component readback for %s; manifest sha256:%s\n' "$arch" "$manifest_sha"
