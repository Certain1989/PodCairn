#!/bin/bash
# SPDX-License-Identifier: MIT
# Run only as the nonroot process in the native read-only build container.
set -euo pipefail
umask 077
export LC_ALL=C HOME=/work TMPDIR=/work/tmp BUILD_JOBS=2
export GOENV=off GOWORK=off GOFLAGS=-mod=readonly GOTOOLCHAIN=local
export CGO_ENABLED=0 GOOS=linux GOPROXY=off GOMODCACHE=/modules GOCACHE=/work/go-cache
[[ $# -ge 2 && "$(id -u):$(id -g)" == 65534:65534 ]]
stage=$1
shift
[[ $stage == build || $stage == relink ]]

# Send only the fixed regular output stream on stdout. Build diagnostics go to
# the host's capped private stream, never to Actions without redaction.
exec 3>&1
exec 1>&2
mkdir /work/tmp /work/export
export_dir=/work/export
cd /repository
case "$stage" in
    build)
        export GOARCH
        GOARCH=$(dpkg --print-architecture)
        [[ $GOARCH == amd64 || $GOARCH == arm64 ]]
        printf '%s\n' native-stage:go-module-verify
        /sdk/bin/go mod verify
        printf '%s\n' native-stage:go-build
        /sdk/bin/go build -trimpath -buildvcs=false -o "$export_dir/podcairn" .
        printf '%s\n' native-stage:ffmpeg-build
        sh tools/decoder/build.sh /ffmpeg/ffmpeg-9.1.tar.xz /ffmpeg/ffmpeg-9.1.tar.xz.asc \
            /ffmpeg/ffmpeg-devel.asc /work/decoder --static-pie
        printf '%s\n' native-stage:linked-inventory
        bash tools/debian-link-inputs.sh /work/decoder/build/ffmpeg-link.map "$export_dir/linked-inputs.tsv"
        printf '%s\n' native-stage:native-tests
        cc -static-pie -Wl,-z,relro,-z,now -pthread -O2 -Wall -Wextra \
            -o "$export_dir/sandbox-test" tools/decoder/sandbox-test.c
        cc -static-pie -Wl,-z,relro,-z,now -O2 -Wall -Wextra \
            -o "$export_dir/descriptor-test" tools/decoder/descriptor-test.c
        install -m 0555 /work/decoder/podcairn-ffmpeg "$export_dir/podcairn-ffmpeg"
        install -m 0444 /etc/ssl/certs/ca-certificates.crt "$export_dir/ca-certificates.crt"
        mkdir "$export_dir/material" "$export_dir/notices"
        material=/work/decoder/corresponding-source
        for file in binary-sha256 compiler-version config.h config_components.h config.mak \
                    configure-arguments configure-summary elf-inventory ffmpeg-link.map linker-version; do
            install -m 0444 "$material/$file" "$export_dir/material/$file"
        done
        for file in COPYING.LGPLv2.1 COPYING.LGPLv3 LICENSE.md CREDITS PodCairn-MIT; do
            install -m 0444 "/work/decoder/notices/$file" "$export_dir/notices/$file"
        done
        while IFS= read -r owner; do
            [[ $owner == libc6-dev || $owner == libgcc-14-dev ]]
            path=$(realpath -e "/usr/share/doc/$owner/copyright")
            [[ $path == /usr/share/doc/*/copyright && -f $path && -s $path ]]
            install -m 0444 "$path" "$export_dir/notices/debian-$owner.copyright"
        done < <(cut -f3 "$export_dir/linked-inputs.tsv" | cut -d: -f1 | sort -u)
        for file in GPL-2 GPL-3 LGPL-2.1 LGPL-3; do
            install -m 0444 "/usr/share/common-licenses/$file" "$export_dir/notices/debian-$file"
        done
        chmod 0555 "$export_dir/podcairn" "$export_dir/sandbox-test" "$export_dir/descriptor-test"
        chmod 0444 "$export_dir/linked-inputs.tsv"
        ;;
    relink)
        printf '%s\n' native-stage:recipient-relink
        bash tools/decoder/relink-glibc.sh /material /debian-sources /work/relink
        for file in libc.a libc-path libc-sha256 libc-start.c glibc-version ffmpeg-link.map; do
            install -m 0444 "/work/relink/$file" "$export_dir/$file"
        done
        install -m 0555 /work/relink/podcairn-ffmpeg "$export_dir/podcairn-ffmpeg"
        ;;
esac
printf '%s\n' native-stage:fixed-output
for file do
    [[ -s "$export_dir/$file" && -f "$export_dir/$file" && ! -L "$export_dir/$file" ]]
    [[ $(stat -c '%h:%u:%g' "$export_dir/$file") == 1:65534:65534 ]]
done
tar --format=ustar --no-recursion -C "$export_dir" -cf - -- "$@" >&3
