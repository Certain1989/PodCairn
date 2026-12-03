#!/bin/sh
# SPDX-License-Identifier: MIT
# Fetch the fixed upstream release. build.sh authenticates the exact bytes
# and release signature before unpacking or building anything.
set -eu
[ "$#" = 1 ] || exit 1
script=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
mkdir "$1"
cd "$1"
wget -q -T 60 -O ffmpeg-9.1.tar.xz https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz
wget -q -T 60 -O ffmpeg-9.1.tar.xz.asc https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz.asc
wget -q -T 60 -O ffmpeg-devel.asc https://ffmpeg.org/ffmpeg-devel.asc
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
    wget -q -T 60 -O "$dest" "https://raw.githubusercontent.com/$repo/$commit/$name"
    printf '%s  %s\n' "$hash" "$dest" | sha256sum -c -
done < "$script/native-notices.lock"
