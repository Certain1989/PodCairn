#!/bin/bash
# SPDX-License-Identifier: MIT
# Scan only the exact locally loaded scratch image and its linked Go inventory.
set -euo pipefail
umask 077
export LC_ALL=C
[[ $# == 5 && $2 =~ ^podcairn:(candidate|qualification-[a-z0-9]{8})$ && $3 =~ ^sha256:[a-f0-9]{64}$ ]]
arch=$1
tag=$2
image=$3
binary=$4
output=$5
case "$arch" in
    amd64) asset=Linux-64bit ;;
    arm64) asset=Linux-ARM64 ;;
    *) exit 1 ;;
esac
pins() { python3 -B "$(dirname "$0")/check-toolchain-pins.py" --get "$1"; }
version=$(pins trivy)
expected=$(pins "trivy_sha256.$arch")
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && $expected =~ ^[0-9a-f]{64}$ ]]
mkdir "$output"
work=$(mktemp -d "$RUNNER_TEMP/native-trivy.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
curl --disable -fsSL --proto '=https' --proto-redir '=https' --max-time 180 --max-filesize 268435456 \
    --retry 2 --retry-delay 5 --retry-all-errors \
    "https://github.com/aquasecurity/trivy/releases/download/$version/trivy_${version#v}_$asset.tar.gz" -o "$work/trivy.tar.gz"
printf '%s  %s\n' "$expected" "$work/trivy.tar.gz" | sha256sum -c -
tar -xzf "$work/trivy.tar.gz" -C "$work" trivy
trivy=$work/trivy
export TRIVY_CACHE_DIR=$work/cache
test "$(docker image inspect --format '{{.Id}}' "$tag")" = "$image"
# A registry can list a database whose bytes it does not have. Ask the next
# published location then, and record the one that delivered the database.
sources=$(python3 -B tools/trivy_evidence.py sources)
source=
for attempt in 1 2 3; do
    for candidate in $sources; do
        if timeout 180s "$trivy" image --db-repository "$candidate" --download-db-only; then
            source=$candidate
            break 2
        fi
        rm -rf -- "$TRIVY_CACHE_DIR/db"
    done
    [[ $attempt != 3 ]]
    sleep 5
done
python3 -B tools/trivy_evidence.py snapshot "$TRIVY_CACHE_DIR/db" "$work/db-before.json" "$source"
timeout 120s "$trivy" image --image-src docker --skip-db-update --scanners vuln --list-all-pkgs \
    --format json --output "$output/runtime-vulns.json" "$tag"
timeout 120s "$trivy" image --image-src docker --skip-db-update --format cyclonedx \
    --output "$output/runtime.cdx.json" "$tag"
test "$(docker image inspect --format '{{.Id}}' "$tag")" = "$image"
python3 -B tools/check-trivy-report.py "$output/runtime-vulns.json" "$tag" "$image" \
    "$binary" "$output/runtime.cdx.json"
python3 -B tools/trivy_evidence.py finish-runtime "$TRIVY_CACHE_DIR/db" "$output/database.json" \
    "$work/db-before.json" "$output/runtime-vulns.json"
