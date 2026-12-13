#!/usr/bin/env sh
# SPDX-License-Identifier: MIT
# Package one verified platform component as a local OCI image; never publish.
set -eu
test "$#" -eq 3
package=$1
arch=$2
output=$3
case "$arch" in
  amd64) platform=amd64;;
  arm64) platform=arm64;;
  *) echo "unsupported architecture" >&2; exit 2;;
esac
case "$package" in /*) ;; *) echo "component package path must be absolute" >&2; exit 2;; esac
case "$output" in /*) ;; *) echo "output path must be absolute" >&2; exit 2;; esac
test -d "$package" && test ! -L "$package" && test ! -e "$output" && test ! -L "$output"
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$root"
command -v docker >/dev/null
python3 -B tools/decoder/component.py verify "$package" --arch "$arch"
# OCI export with the default Docker driver depends on the daemon's image
# store. Use the same pinned, disposable BuildKit driver as native builds.
work=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-component-image.XXXXXXXX")
suffix=$(printf '%s' "${work##*.}" | tr '[:upper:]' '[:lower:]')
builder="podcairn-component-$suffix"
created=0
cleanup() {
  status=$?
  trap - EXIT
  if [ "$created" -eq 1 ]; then
    if ! docker buildx rm "$builder" >/dev/null && [ "$status" -eq 0 ]; then status=1; fi
  fi
  if ! rmdir "$work" && [ "$status" -eq 0 ]; then status=1; fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
docker buildx create --name "$builder" --driver docker-container \
  --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
created=1
env -i PATH="$PATH" HOME="$HOME" docker buildx build --builder "$builder" --platform "linux/$platform" \
  --file "$root/tools/decoder/Dockerfile.component-image" \
  --provenance=false --output "type=oci,dest=$output" "$package"
