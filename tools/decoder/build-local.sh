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
[[ "$1" != podcairn:candidate ]] || { echo 'reserved image tag' >&2; exit 1; }
if docker image inspect "$1" >/dev/null 2>&1; then
    echo "image already exists; refusing to overwrite: $1" >&2
    exit 1
fi
work=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-local.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
bash tools/decoder/fetch-source.sh "$work/source"
bash tools/decoder/qualify-native.sh "$work/output" "$work/source" "$1"
printf 'Built and qualified local image %s (not a CI release candidate)\n' "$1"
