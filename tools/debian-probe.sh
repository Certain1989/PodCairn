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
cleanup() {
    if [[ -n "$cid" ]]; then docker rm -f "$cid" >/dev/null || true; fi
    if [[ -n "$expected" && "$(docker image inspect --format '{{.Id}}' "$tag" 2>/dev/null || true)" == "$expected" ]]; then
        docker image rm "$tag" >/dev/null || true
    fi
    if [[ $created == 1 ]]; then docker buildx rm "$name" >/dev/null || true; fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
python3 -B tools/debian-inputs.py materialize tools/debian-inputs.json "$arch" "$work/context" --verify-https
cp tools/debian-provision.sh tools/debian-link-inputs.sh "$work/context/"
mkdir -p "$work/context/proof/tools/decoder" "$work/context/source"
cp LICENSE "$work/context/proof/"
cp tools/debian-inputs.json tools/debian-inputs.py tools/debian-inventory.py tools/debian-provision.sh tools/debian-link-inputs.sh tools/debian-source-material.sh "$work/context/proof/tools/"
cp tools/decoder/build.sh tools/decoder/ffmpeg.patch tools/decoder/sandbox.h tools/decoder/sandbox-test.c tools/decoder/descriptor-test.c tools/decoder/relink-glibc.sh tools/decoder/RECIPIENT-REBUILD.md "$work/context/proof/tools/decoder/"
for file in ffmpeg-9.1.tar.xz ffmpeg-9.1.tar.xz.asc ffmpeg-devel.asc; do
    [[ -f "$source/$file" && ! -L "$source/$file" ]]
    cp "$source/$file" "$work/context/source/"
done
# Use the same pinned native BuildKit as the candidate build. The proof stays
# on this runner: no registry writes, admission record, or artifact upload.
docker buildx create --name "$name" --driver docker-container --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
created=1
native=$(cat "$work/context/native-base")
go=$(cat "$work/context/go-base")
build() { env -i PATH="$PATH" HOME="$HOME" docker buildx build --builder "$name" --platform "linux/$arch" --provenance=false --progress=plain "$@"; }
for role in native go; do
    base=$native
    target=proof-export
    [[ $role != go ]] || { base=$go; target=closure; }
    build --no-cache --build-arg "DEBIAN_BASE=$native" --target "$target" \
        --secret id=snapshot-ca,src=/etc/ssl/certs/ca-certificates.crt \
        --build-arg "BUILDER_BASE=$base" --build-arg "ROLE=$role" --output "type=local,dest=$work/$role" \
        -f - "$work/context" <<'DOCKER'
ARG DEBIAN_BASE
ARG BUILDER_BASE
FROM ${DEBIAN_BASE} AS trust
FROM ${BUILDER_BASE} AS builder
ARG ROLE
COPY --from=trust /usr/share/keyrings/debian-archive-keyring.gpg /usr/share/keyrings/podcairn-debian-archive-keyring.gpg
COPY snapshot.sources inrelease.sha256 keyring.sha256 /inputs/
COPY debian-provision.sh /debian-provision.sh
RUN --mount=type=secret,id=snapshot-ca,required=true,mode=0444 bash /debian-provision.sh fetch "$ROLE" /inputs /provision
RUN --network=none bash /debian-provision.sh install "$ROLE" /inputs /provision
FROM builder AS proof
WORKDIR /src
COPY proof/ /src/
COPY source/ /source/
COPY debian-link-inputs.sh /debian-link-inputs.sh
RUN --network=none sh tools/decoder/build.sh /source/ffmpeg-9.1.tar.xz /source/ffmpeg-9.1.tar.xz.asc /source/ffmpeg-devel.asc /decoder --static-pie
RUN --network=none bash /debian-link-inputs.sh /decoder/build/ffmpeg-link.map /decoder/linked-inputs.tsv && \
    cc -static-pie -Wl,-z,relro,-z,now -pthread -O2 -Wall -Wextra -o /decoder/sandbox-test tools/decoder/sandbox-test.c && \
    cc -static-pie -Wl,-z,relro,-z,now -O2 -Wall -Wextra -o /decoder/descriptor-test tools/decoder/descriptor-test.c
RUN --mount=type=secret,id=snapshot-ca,required=true,mode=0444 bash /debian-provision.sh source native /inputs /provision
RUN --network=none bash tools/debian-source-material.sh
RUN --network=none bash /decoder/corresponding-source/tools/decoder/relink-glibc.sh /decoder/corresponding-source /decoder/corresponding-source/debian/sources /relink
FROM scratch AS proof-export
COPY --from=proof /decoder/podcairn-ffmpeg /podcairn-ffmpeg
COPY --from=proof /decoder/sandbox-test /sandbox-test
COPY --from=proof /decoder/descriptor-test /descriptor-test
COPY --from=proof /decoder/linked-inputs.tsv /linked-inputs.tsv
COPY --from=proof /decoder/corresponding-source/ /material/
COPY --from=proof /provision/evidence/ /evidence/
COPY --from=proof /relink/ /relink/
FROM scratch AS closure
COPY --from=builder /provision/evidence/ /evidence/
DOCKER
    python3 -B tools/debian-inventory.py "$work/$role/evidence" "$arch" "$role" "$work/$role.json"
    printf 'BEGIN DEBIAN CLOSURE %s %s\n' "$arch" "$role"
    sha256sum "$work/$role.json" | cut -d' ' -f1
    cat "$work/$role.json"
    printf 'END DEBIAN CLOSURE %s %s\n' "$arch" "$role"
done
python3 -B tools/debian-proof.py "$work/native" "$work/native.json" "$arch" --require-relink
# Test exactly the exported binary in an otherwise empty, nonroot scratch
# image. This is not the final service image; no application admission here.
mkdir "$work/image"
install -m 0555 "$work/native/podcairn-ffmpeg" "$work/image/podcairn-ffmpeg"
if docker image inspect "$tag" >/dev/null 2>&1; then exit 1; fi
build --load --tag "$tag" --metadata-file "$work/image-metadata.json" -f - "$work/image" <<'DOCKER'
FROM scratch
COPY --chmod=0555 podcairn-ffmpeg /podcairn-ffmpeg
USER 65534:65534
ENTRYPOINT ["/podcairn-ffmpeg"]
DOCKER
expected=$(jq -er ' ."containerimage.config.digest" ' "$work/image-metadata.json")
[[ "$expected" =~ ^sha256:[a-f0-9]{64}$ && "$(docker image inspect --format '{{.Id}}' "$tag")" == "$expected" ]]
[[ "$(docker image inspect --format '{{.Architecture}} {{.Config.User}}' "$expected")" == "$arch 65534:65534" ]]
cid=$(docker create "$expected")
docker cp "$cid:/podcairn-ffmpeg" "$work/distributed-decoder"
cmp "$work/distributed-decoder" "$work/native/podcairn-ffmpeg"
docker rm "$cid" >/dev/null
cid=''
bash tools/decoder/qualify-decoder.sh "$expected" "$work/native"
# Verify actual recipient-rebuilt bytes under the same runtime restrictions.
# The original temporary image remains unchanged; bind only the replacement
# executable into its fixed path, and use the exact descriptor launcher.
install -m 0444 pkg/podcairn/testdata/episode.mp3 "$work/relink-fixture"
install -m 0555 "$work/native/descriptor-test" "$work/relink-descriptor"
install -m 0555 "$work/native/relink/podcairn-ffmpeg" "$work/relink-decoder"
before=$(sha256sum "$work/relink-fixture")
docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --mount "type=bind,src=$work/relink-fixture,dst=/fixture,readonly" \
    --mount "type=bind,src=$work/relink-descriptor,dst=/native-test,readonly" \
    --mount "type=bind,src=$work/relink-decoder,dst=/podcairn-ffmpeg,readonly" \
    --entrypoint /native-test "$expected"
[[ "$(sha256sum "$work/relink-fixture")" == "$before" ]]
printf 'Native %s Debian static PIE and recipient relink checks passed (not service-image admission)\n' "$arch"
