#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Build and qualify a local image from pinned FFmpeg source on a native host.
set -euo pipefail
[[ $# == 1 && "$1" =~ ^[a-z0-9._/-]+:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$ ]] || {
    echo 'expected one local image tag' >&2
    exit 1
}
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root"
command -v docker >/dev/null
for image in podcairn:candidate "$1"; do
    if docker image inspect "$image" >/dev/null 2>&1; then
        echo "image already exists; refusing to overwrite: $image" >&2
        exit 1
    fi
done
source=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-local-source.XXXXXXXX")
output=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-local-output.XXXXXXXX")
rmdir "$output"
loaded=0
cleanup() {
    if [[ "$loaded" == 1 ]]; then docker image rm podcairn:candidate >/dev/null || true; fi
    rm -rf -- "$source" "$output"
}
trap cleanup EXIT
bash tools/decoder/fetch-source.sh "$source"
loaded=1
PODCAIRN_KEEP_IMAGE=1 bash tools/decoder/qualify-native.sh "$output" "$source"
docker tag podcairn:candidate "$1"
docker image rm podcairn:candidate >/dev/null
loaded=0
printf 'Built and qualified local image %s\n' "$1"
