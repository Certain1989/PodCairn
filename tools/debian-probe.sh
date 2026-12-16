#!/bin/bash
# SPDX-License-Identifier: MIT
# Resolve authenticated builder closures and test a native static PIE decoder
# before changing the admitted application build. No proof binary is published.
set -euo pipefail
export LC_ALL=C
umask 077
[[ $# == 2 && $1 =~ ^(amd64|arm64)$ && $2 == /* && -d $2 && ! -L $2 ]]
arch=$1
source=$2
case "$(uname -m):$arch" in x86_64:amd64|aarch64:arm64) ;; *) exit 1;; esac
cd "$(dirname "${BASH_SOURCE[0]}")/.."
work=$(mktemp -d "${RUNNER_TEMP:-/tmp}/podcairn-debian.XXXXXXXX")
name="podcairn-debian-${work##*.}"
name=${name,,}
tag="podcairn:qualification-${name}"
created=0
expected=''
cid=''
builder_tags=()
builder_ids=()
cleanup() {
    if [[ -n "$cid" ]]; then docker rm -f "$cid" >/dev/null || true; fi
    if [[ -n "$expected" && "$(docker image inspect --format '{{.Id}}' "$tag" 2>/dev/null || true)" == "$expected" ]]; then
        docker image rm "$tag" >/dev/null || true
    fi
    for i in "${!builder_tags[@]}"; do
        if [[ "$(docker image inspect --format '{{.Id}}' "${builder_tags[i]}" 2>/dev/null || true)" == "${builder_ids[i]}" ]]; then
            docker image rm "${builder_tags[i]}" >/dev/null || true
        fi
    done
    if [[ $created == 1 ]]; then docker buildx rm "$name" >/dev/null || true; fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
python3 -B tools/debian-inputs.py materialize tools/debian-inputs.json "$arch" "$work/context" --verify-https
# The actual Dockerfiles now carry the Debian builder and decoder stages.
# Test those stage targets and scan the exact installed builder inventories,
# without a second FFmpeg build or a second recipient compiler proof.
mkdir "$work/source"
for file in ffmpeg-9.1.tar.xz ffmpeg-9.1.tar.xz.asc ffmpeg-devel.asc; do
    [[ -f "$source/$file" && ! -L "$source/$file" ]]
    cp "$source/$file" "$work/source/"
done
docker buildx create --name "$name" --driver docker-container --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
created=1
native=$(cat "$work/context/native-base")
go=$(cat "$work/context/go-base")
build() { env -i PATH="$PATH" HOME="$HOME" docker buildx build --builder "$name" --platform "linux/$arch" --provenance=false --progress=plain "$@"; }
common=(--build-arg "DEBIAN_BASE=$native" --build-context "debian-inputs=$work/context" --secret id=snapshot-ca,src=/etc/ssl/certs/ca-certificates.crt)
# Acquire a fresh scanner database once, after the first real builder exists.
setup_scan() {
    # Actual current vendor records and exact scanner database, not the historic
    # signed APT repository timestamp, determine security review requirements.
    python3 -B tools/debian-security.py fetch "$work/tracker"
    case "$arch" in
        amd64) asset=Linux-64bit; trivy_hash=c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6 ;;
        arm64) asset=Linux-ARM64; trivy_hash=fd74c0251b136a68532f1cdbe38c3a52c2da1b4f11b0b81f643babfbc36ca595 ;;
    esac
    curl --disable -fsSL --proto '=https' --proto-redir '=https' --max-time 180 --max-filesize 268435456 \
        "https://github.com/aquasecurity/trivy/releases/download/v0.77.0/trivy_0.77.0_$asset.tar.gz" -o "$work/trivy.tar.gz"
    printf '%s  %s\n' "$trivy_hash" "$work/trivy.tar.gz" | sha256sum -c -
    tar -xzf "$work/trivy.tar.gz" -C "$work" trivy
    trivy="$work/trivy"
    export TRIVY_CACHE_DIR="$work/trivy-cache"
    "$trivy" image --db-repository mirror.gcr.io/aquasec/trivy-db:2 --download-db-only
    python3 -B tools/trivy_evidence.py snapshot "$TRIVY_CACHE_DIR/db" "$work/trivy-before.json"
}
# No persistent builder tags are created on a user's machine. Record the
# exact image ID before using or removing each local temporary tag.
evidence="${RUNNER_TEMP:-/tmp}/debian-builder-evidence-$arch"
mkdir "$evidence"
scan_failed=0
for role in native go; do
    builder_tag="podcairn:qualification-${name}-$role"
    if docker image inspect "$builder_tag" >/dev/null 2>&1; then exit 1; fi
    case "$role" in
        native) file=tools/decoder/Dockerfile.native; target=debian-native-builder; args=(--build-context "ffmpeg-source=$work/source") ;;
        go) file=Dockerfile; target=debian-builder; args=(--build-arg "DEBIAN_GO_BASE=$go") ;;
    esac
    build --no-cache "${common[@]}" "${args[@]}" --file "$file" --target "$target" --load --tag "$builder_tag" --metadata-file "$work/$role-image.json" .
    builder_id=$(jq -er '."containerimage.config.digest"' "$work/$role-image.json")
    [[ "$builder_id" =~ ^sha256:[a-f0-9]{64}$ && "$(docker image inspect --format '{{.Id}}' "$builder_tag")" == "$builder_id" ]]
    builder_tags+=("$builder_tag")
    builder_ids+=("$builder_id")
    [[ "$(docker image inspect --format '{{.Architecture}}' "$builder_id")" == "$arch" ]]
    cid=$(docker create --entrypoint /bin/true "$builder_id")
    mkdir "$work/$role-builder"
    docker cp "$cid:/provision/evidence" "$work/$role-builder/evidence"
    python3 -B tools/debian-inventory.py "$work/$role-builder/evidence" "$arch" "$role" "$evidence/$role-closure.json"
    # Inspect the same immutable builder image, including generated locale
    # data not listed by dpkg. Retain only path and digest evidence.
    docker export "$cid" | python3 -B tools/debian-security.py builder-files \
        "$evidence/$role-closure.json" "$arch" "$role" "$builder_id" > "$evidence/$role-files.json"
    docker rm "$cid" >/dev/null
    cid=''
    if [[ "$role" == native ]]; then
        # Actual installed header file evidence for the kernel-source review.
        # Do not publish package payloads or infer a waiver from the name.
        docker run --rm -i --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
            --user 65534:65534 --entrypoint /usr/bin/python3 "$builder_id" -B - uapi-files "$builder_id" \
            < tools/debian-security.py > "$evidence/native-uapi-files.json"
        setup_scan
        gzip -n -c "$work/tracker/debian-tracker.json" > "$evidence/debian-tracker.json.gz"
        cp "$work/tracker/retrieval.json" "$evidence/debian-tracker-retrieval.json"
    fi
    python3 -B tools/debian-security.py report "$work/tracker" "$evidence/$role-closure.json" "$arch" "$role" "$evidence/$role-advisories.json"
    "$trivy" image --image-src docker --skip-db-update --scanners vuln --list-all-pkgs --format json --output "$evidence/$role-vulns.json" "$builder_tag"
    "$trivy" image --image-src docker --skip-db-update --format cyclonedx --output "$evidence/$role.cdx.json" "$builder_tag"
    if ! python3 -B tools/debian-security.py builder-scan "$evidence/$role-closure.json" "$evidence/$role-vulns.json" "$evidence/$role.cdx.json" "$arch" "$role" "$builder_tag" "$builder_id" "$evidence/$role-scan.json"; then
        scan_failed=1 # finish gathering native evidence, never admit on failure
    fi
    test "$(docker image inspect --format '{{.Id}}' "$builder_tag")" = "$builder_id"
done
# A source-only native export comes from the same cached authenticated builder
# that was scanned above. Recheck exact installed closure before using it.
build "${common[@]}" --build-context "ffmpeg-source=$work/source" --file tools/decoder/Dockerfile.native \
    --target debian-decoder-artifacts --output "type=local,dest=$work/native" .
python3 -B tools/debian-inventory.py "$work/native/evidence" "$arch" native "$work/native.json"
cmp "$evidence/native-closure.json" "$work/native.json"
python3 -B tools/debian-security.py report "$work/tracker" "$work/native.json" "$arch" native "$evidence/linked-advisories.json" --linked "$work/native/linked-inputs.tsv"
python3 -B tools/debian-proof.py "$work/native" "$work/native.json" "$arch" --source-archive "$evidence/ffmpeg-source.tar.gz"
# Construct the actual application image with the same Go build and scratch
# runtime instructions as the admitted path, using the scanned Debian Go
# builder and the verified native decoder. It remains local to this runner.
mkdir "$work/image"
install -m 0555 "$work/native/podcairn-ffmpeg" "$work/image/podcairn-ffmpeg"
cp -r "$work/native/notices" "$work/image/notices"
if docker image inspect "$tag" >/dev/null 2>&1; then exit 1; fi
build "${common[@]}" --build-arg "DEBIAN_GO_BASE=$go" --build-arg APPLICATION_BUILDER=debian-builder \
    --build-arg DECODER_IMAGE=native-decoder --build-context "native-decoder=$work/image" \
    --load --tag "$tag" --metadata-file "$work/image-metadata.json" .
expected=$(jq -er ' ."containerimage.config.digest" ' "$work/image-metadata.json")
[[ "$expected" =~ ^sha256:[a-f0-9]{64}$ && "$(docker image inspect --format '{{.Id}}' "$tag")" == "$expected" ]]
[[ "$(docker image inspect --format '{{.Architecture}} {{.Config.User}}' "$expected")" == "$arch nobody" ]]
cid=$(docker create "$expected")
docker cp "$cid:/podcairn-ffmpeg" "$work/distributed-decoder"
cmp "$work/distributed-decoder" "$work/native/podcairn-ffmpeg"
docker cp "$cid:/podcairn" "$work/application"
docker cp "$cid:/licenses/ffmpeg" "$work/runtime-notices"
diff -r "$work/native/notices" "$work/runtime-notices"
# Record the complete actual local scratch filesystem, without publishing
# its executable bytes. No external mounts or image-declared volumes.
volumes=$(docker image inspect --format '{{json .Config.Volumes}}' "$expected")
[[ "$volumes" == null || "$volumes" == '{}' ]]
docker export --output "$work/runtime-filesystem.tar" "$cid"
python3 -B tools/debian-security.py runtime-files "$work/runtime-filesystem.tar" "$expected" \
    "$work/application" "$work/distributed-decoder" > "$evidence/runtime-files.json"
docker rm "$cid" >/dev/null
cid=''
opts=(--rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges)
[[ "$(docker run "${opts[@]}" "$expected" --version)" == "PodCairn $(cat pkg/podcairn/VERSION)" ]]
bash tools/decoder/qualify-decoder.sh "$expected" "$work/native"
"$trivy" image --image-src docker --skip-db-update --scanners vuln --list-all-pkgs --format json --output "$evidence/runtime-vulns.json" "$tag"
"$trivy" image --image-src docker --skip-db-update --format cyclonedx --output "$evidence/runtime.cdx.json" "$tag"
if ! python3 -B tools/check-trivy-report.py "$evidence/runtime-vulns.json" "$tag" "$expected" runtime "$work/application" "$evidence/runtime.cdx.json"; then
    scan_failed=1
fi
test "$(docker image inspect --format '{{.Id}}' "$tag")" = "$expected"
python3 -B tools/trivy_evidence.py snapshot "$TRIVY_CACHE_DIR/db" "$work/trivy-after.json"
cmp "$work/trivy-before.json" "$work/trivy-after.json"
cp "$work/trivy-before.json" "$evidence/trivy-db.json"
# The separately established recipient rebuild remains feasibility evidence;
# this qualification tests the actual production Dockerfile's original CLI.
# Require a fresh complete builder scan and linked-runtime review before any
# new Debian runtime can be admitted. Keep all evidence even on refusal.
if ! python3 -B tools/debian-security.py gate "$evidence" "$work/tracker" "$arch" "$work/native/linked-inputs.tsv" \
    --native-export "$work/native" --runtime-filesystem "$work/runtime-filesystem.tar" \
    --runtime-image "$expected" --application "$work/application"; then
    # Collect affected-file evidence once for review after a rejected admission.
    # This never changes the gate result and is not a construction dependency.
    if [[ "$arch" == amd64 && -s "$evidence/native-advisory-union.json" ]]; then
        python3 -B tools/debian-kernel-evidence.py "$evidence" "$work/tracker" "$work/kernel-advisories" ||
            printf 'Kernel affected-file diagnostic unavailable; security admission remains refused\n' >&2
    fi
    exit 1
fi
[[ $scan_failed == 0 ]]
printf 'Native %s Debian construction, builder scans and local service-image checks passed (not distribution admission)\n' "$arch"
