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
    amd64) asset=Linux-64bit; expected=c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6 ;;
    arm64) asset=Linux-ARM64; expected=fd74c0251b136a68532f1cdbe38c3a52c2da1b4f11b0b81f643babfbc36ca595 ;;
    *) exit 1 ;;
esac
mkdir "$output"
work=$(mktemp -d "$RUNNER_TEMP/native-trivy.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
curl --disable -fsSL --proto '=https' --proto-redir '=https' --max-time 180 --max-filesize 268435456 \
    "https://github.com/aquasecurity/trivy/releases/download/v0.77.0/trivy_0.77.0_$asset.tar.gz" -o "$work/trivy.tar.gz"
printf '%s  %s\n' "$expected" "$work/trivy.tar.gz" | sha256sum -c -
tar -xzf "$work/trivy.tar.gz" -C "$work" trivy
trivy=$work/trivy
export TRIVY_CACHE_DIR=$work/cache
test "$(docker image inspect --format '{{.Id}}' "$tag")" = "$image"
timeout 180s "$trivy" image --db-repository mirror.gcr.io/aquasec/trivy-db:2 --download-db-only
python3 -B tools/trivy_evidence.py snapshot "$TRIVY_CACHE_DIR/db" "$work/db-before.json"
timeout 120s "$trivy" image --image-src docker --skip-db-update --scanners vuln --list-all-pkgs \
    --format json --output "$output/runtime-vulns.json" "$tag"
timeout 120s "$trivy" image --image-src docker --skip-db-update --format cyclonedx \
    --output "$output/runtime.cdx.json" "$tag"
test "$(docker image inspect --format '{{.Id}}' "$tag")" = "$image"
python3 -B tools/check-trivy-report.py "$output/runtime-vulns.json" "$tag" "$image" runtime \
    "$binary" "$output/runtime.cdx.json"
python3 -B tools/trivy_evidence.py finish-runtime "$TRIVY_CACHE_DIR/db" "$output/database.json" \
    "$work/db-before.json" "$output/runtime-vulns.json"
