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
if [ -n "${PODCAIRN_BUILD_INPUTS:-}" ]; then
    input="$PODCAIRN_BUILD_INPUTS/ffmpeg"
    test -d "$input" && test ! -L "$input"
    for file in ffmpeg-9.1.tar.xz ffmpeg-9.1.tar.xz.asc ffmpeg-devel.asc; do
        test -f "$input/$file" && test ! -L "$input/$file"
        cp "$input/$file" "$file"
    done
    mkdir native-notices
    while read -r hash origin name commit; do
        test -f "$input/native-notices/$origin-$name" && test ! -L "$input/native-notices/$origin-$name"
        # Bundle members are intentionally private 0600 files. Normalize the
        # checked notice copy for the public image's expected 0644 metadata.
        install -m 0644 "$input/native-notices/$origin-$name" "native-notices/$origin-$name"
        printf '%s  %s\n' "$hash" "native-notices/$origin-$name" | sha256sum -c -
    done < "$script/native-notices.lock"
    expected=$(awk '{print $2 "-" $3}' "$script/native-notices.lock" | sort)
    actual=$(find "$input/native-notices" -maxdepth 1 -type f -print | sed 's|.*/||' | sort)
    test "$actual" = "$expected" || {
        echo 'Verified bundle notice inventory differs from native notice lock' >&2
        exit 1
    }
    printf 'Using lock-verified FFmpeg source and notices from the build-input bundle\n' >&2
    exit 0
fi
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
