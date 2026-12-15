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
# The pinned Alpine BusyBox wget has no distinct transient exit code.
# Retry only explicit transport failures, never TLS, HTTP, or unknown errors.
# Each attempt owns a new temporary directory; build.sh still checks the exact
# release, signature and key pins and GPG identity offline before extraction.
fetch() (
    dest=$1; url=$2
    for attempt in 1 2; do
        scratch=$(mktemp -d download.XXXXXX)
        trap 'rm -rf -- "$scratch"' EXIT
        if wget -q -T 60 -O "$scratch/body" "$url" 2>"$scratch/error"; then
            test ! -e "$dest"
            mv "$scratch/body" "$dest"
            exit 0
        fi
        cat "$scratch/error" >&2
        if [ "$attempt" = 2 ] || [ "$(wc -l < "$scratch/error")" -ne 1 ] ||
            ! grep -Eq "^wget: (download timed out|can't connect to remote host \([^)]*\): (Connection refused|Connection timed out|Network is unreachable|No route to host)|error getting response: (Connection reset by peer|Connection timed out))$" "$scratch/error"; then
            echo "Source acquisition failed: $dest; inspect transport or upstream availability" >&2
            exit 1
        fi
        echo "Transient source acquisition failure: $dest; retrying once" >&2
        rm -rf -- "$scratch"
        trap - EXIT
        sleep 2
    done
)
fetch ffmpeg-9.1.tar.xz https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz
fetch ffmpeg-9.1.tar.xz.asc https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz.asc
fetch ffmpeg-devel.asc https://ffmpeg.org/ffmpeg-devel.asc
printf '%s  %s\n' \
  1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433 ffmpeg-9.1.tar.xz \
  8c0bf6017492434e11766c6cc841b30e4a6b31e896eaf813de0acd05757fd50e ffmpeg-9.1.tar.xz.asc \
  397b3becedcd5a98769967ff1ff8501ddc89f8368b8f766e4701377d7dbaabe5 ffmpeg-devel.asc | sha256sum -c -
# Exact runtime notices are small, pinned release-revision bytes. The native
# source-availability job independently verifies these against the upstream
# tar archives selected by the signed Alpine package source recipes.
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
    fetch "$dest" "https://raw.githubusercontent.com/$repo/$commit/$name"
    printf '%s  %s\n' "$hash" "$dest" | sha256sum -c -
done < "$script/native-notices.lock"
