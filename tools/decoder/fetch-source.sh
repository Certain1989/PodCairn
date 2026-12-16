#!/bin/sh
# SPDX-License-Identifier: MIT
# Fetch the fixed upstream release. build.sh authenticates the exact bytes
# and release signature before unpacking or building anything.
set -eu
export LC_ALL=C
[ "$#" = 1 ] || exit 1
script=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
mkdir "$1"
cd "$1"
# curl >= 8.4 enforces --max-filesize also for a response without a
# declared Content-Length. Disable user curl configuration and restrict both
# the original request and redirects to HTTPS. Only transport failures are
# retried, always in a new scratch directory; HTTP/TLS/integrity errors fail.
curl --disable --version | awk 'NR == 1 && $1 == "curl" {split($2,v,"."); good=(v[1]>8 || (v[1]==8 && v[2]>=4))} END {exit !good}' || {
    echo 'Source acquisition requires curl 8.4 or newer' >&2; exit 1;
}
fetch() (
    dest=$1; url=$2; limit=$3; seconds=$4; pin=$5
    for attempt in 1 2; do
        scratch=$(mktemp -d download.XXXXXX)
        trap 'rm -rf -- "$scratch"' EXIT
        rc=0
        curl --disable --fail --silent --show-error --location \
            --proto '=https' --proto-redir '=https' --max-redirs 4 \
            --connect-timeout 10 --max-time "$seconds" --max-filesize "$limit" \
            --output "$scratch/body" "$url" || rc=$?
        if [ "$rc" = 0 ]; then
            size=$(wc -c < "$scratch/body")
            test "$size" -gt 0 && test "$size" -le "$limit" || exit 1
            printf '%s  %s\n' "$pin" "$scratch/body" | sha256sum -c - >/dev/null
            test ! -e "$dest"
            mv "$scratch/body" "$dest"
            exit 0
        fi
        case "$rc" in
            6|7|18|28|52|55|56) ;; # DNS/connect/partial transfer/timeout/transport
            *) echo "Source acquisition failed: $dest (curl $rc)" >&2; exit 1;;
        esac
        if [ "$attempt" = 2 ]; then
            echo "Source acquisition failed: $dest (curl $rc)" >&2; exit 1
        fi
        echo "Transient source acquisition failure: $dest; retrying once" >&2
        rm -rf -- "$scratch"
        trap - EXIT
        sleep 2
    done
)
# At most two attempts per file: 60 seconds for the archive, 20 each
# for the signature, key and six notices. Aggregate transfer/retry time
# is at most 458 seconds; the workflow also bounds the containing step.
fetch ffmpeg-9.1.tar.xz https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz 67108864 60 \
    1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433
fetch ffmpeg-9.1.tar.xz.asc https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz.asc 1048576 20 \
    8c0bf6017492434e11766c6cc841b30e4a6b31e896eaf813de0acd05757fd50e
fetch ffmpeg-devel.asc https://ffmpeg.org/ffmpeg-devel.asc 1048576 20 \
    397b3becedcd5a98769967ff1ff8501ddc89f8368b8f766e4701377d7dbaabe5
# Exact runtime notices are small, pinned release-revision bytes. The native
# source-availability job independently verifies these against the upstream
# tar archives selected by the signed Alpine package source recipes.
test "$(wc -l < "$script/native-notices.lock")" -eq 6
mkdir native-notices
while read -r hash origin name commit; do
    case "$origin/$name" in
        musl/COPYRIGHT) repo=ifduyue/musl;;
        gcc/COPYING|gcc/COPYING3|gcc/COPYING.LIB|gcc/COPYING3.LIB|gcc/COPYING.RUNTIME) repo=gcc-mirror/gcc;;
        *) exit 1;;
    esac
    printf '%s\n' "$hash $commit" | grep -Eq '^[0-9a-f]{64} [0-9a-f]{40}$'
    dest="native-notices/$origin-$name"
    test ! -e "$dest"
    fetch "$dest" "https://raw.githubusercontent.com/$repo/$commit/$name" 131072 20 "$hash"
done < "$script/native-notices.lock"
