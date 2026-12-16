#!/bin/bash
# SPDX-License-Identifier: MIT
# Resolve the target builder closure without compiling or admitting a binary.
set -euo pipefail
export LC_ALL=C
umask 077
[[ $# == 1 && $1 =~ ^(amd64|arm64)$ ]]
arch=$1
case "$(uname -m):$arch" in x86_64:amd64|aarch64:arm64) ;; *) exit 1;; esac
cd "$(dirname "${BASH_SOURCE[0]}")/.."
work=$(mktemp -d "${RUNNER_TEMP:-/tmp}/podcairn-debian.XXXXXXXX")
name="podcairn-debian-${work##*.}"
name=${name,,}
created=0
cleanup() { if [[ $created == 1 ]]; then docker buildx rm "$name" >/dev/null || true; fi; rm -rf -- "$work"; }
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
python3 -B tools/debian-inputs.py materialize tools/debian-inputs.json "$arch" "$work/context" --verify-https
cp tools/debian-provision.sh "$work/context/"
# Same native pinned BuildKit as the candidate build. The output contains
# only package metadata; there is no decoder, OCI or registry transfer.
docker buildx create --name "$name" --driver docker-container --driver-opt image=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c >/dev/null
created=1
native=$(cat "$work/context/native-base")
go=$(cat "$work/context/go-base")
for role in native go; do
    base=$native
    [[ $role != go ]] || base=$go
    env -i PATH="$PATH" HOME="$HOME" docker buildx build --builder "$name" --platform "linux/$arch" \
        --no-cache --provenance=false --progress=plain --build-arg "DEBIAN_BASE=$native" \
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
FROM scratch
COPY --from=builder /provision/evidence/ /
DOCKER
    python3 -B tools/debian-inventory.py "$work/$role" "$arch" "$role" "$work/$role.json"
    printf 'BEGIN DEBIAN CLOSURE %s %s\n' "$arch" "$role"
    sha256sum "$work/$role.json" | cut -d' ' -f1
    cat "$work/$role.json"
    printf 'END DEBIAN CLOSURE %s %s\n' "$arch" "$role"
done
