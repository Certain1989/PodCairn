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
docker buildx build --platform "linux/$platform" \
  --file "$root/tools/decoder/Dockerfile.component-image" \
  --provenance=false --output "type=oci,dest=$output" "$package"
