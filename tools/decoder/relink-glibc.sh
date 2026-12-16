#!/bin/bash
# SPDX-License-Identifier: MIT
# Demonstrate a recipient source rebuild using a modified, compatible libc.a.
# Run offline in the authenticated native Debian compiler environment. No
# installed system libraries are changed and the rebuilt decoder is not admitted.
set -euo pipefail
export LC_ALL=C
umask 022
[[ $# == 3 && -d $1 && -d $2 && ! -e $3 ]]
material=$(realpath -e "$1")
sources=$(realpath -e "$2")
mkdir "$3"; output=$(realpath -e "$3")
[[ "$output" =~ ^/[A-Za-z0-9_./+-]+$ ]]
[[ -f "$material/tools/decoder/build.sh" ]]
# APT has authenticated the exact source closure; dpkg-source additionally
# verifies the .dsc checksums and applies the distribution's source patches.
version=$(dpkg-query -W -f='${source:Version}' libc6-dev)
[[ $version =~ ^[0-9][0-9A-Za-z.+:~\-]*$ ]]
dsc="$sources/glibc_${version#*:}.dsc"
[[ -f $dsc && ! -L $dsc ]]
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
dpkg-source -x "$dsc" "$work/glibc"
# An additive, retained marker in the actual libc startup translation unit
# makes replacement observable in the linked executable without changing ABI
# or media behavior. This is a recipient modification, not a production patch.
marker=podcairn_recipient_libc_rebuild_v1
cat >> "$work/glibc/csu/libc-start.c" <<'C'
const char podcairn_recipient_libc_rebuild[] __attribute__((used, retain)) =
  "podcairn_recipient_libc_rebuild_v1";
C
mkdir "$work/build" "$work/replacement"
(
    cd "$work/build"
    CFLAGS=-O2 "$work/glibc/configure" --prefix=/usr --disable-werror --with-headers=/usr/include
    make -j"${BUILD_JOBS:-2}"
)
install -m 0444 "$work/build/libc.a" "$work/replacement/libc.a"
# Run the real delivered source recipe from the corresponding-source directory,
# not the producer's FFmpeg object tree. The replacement libc is explicit.
sh "$material/tools/decoder/build.sh" "$material/ffmpeg-9.1.tar.xz" \
    "$material/ffmpeg-9.1.tar.xz.asc" "$material/ffmpeg-devel.asc" "$work/decoder" \
    --static-pie "$work/replacement"
# Record and check the actual map rather than trusting a requested -L flag.
map="$work/decoder/build/ffmpeg-link.map"
awk -v expected="$work/replacement/libc.a" '
    /^LOAD / && $2 ~ /(^|\/)libc\.a$/ { if ($2 != expected) bad=1; else good++ }
    END { exit !(good > 0 && !bad) }
' "$map"
grep -aFq "$marker" "$work/decoder/podcairn-ffmpeg"
install -m 0555 "$work/decoder/podcairn-ffmpeg" "$output/podcairn-ffmpeg"
# The raw link map contains only the isolated build directory and source paths.
cp "$map" "$output/ffmpeg-link.map"
printf '%s\n' "$work/replacement/libc.a" > "$output/libc-path"
install -m 0444 "$work/replacement/libc.a" "$output/libc.a"
sha256sum "$output/libc.a" | cut -d' ' -f1 > "$output/libc-sha256"
printf '%s\n' "$version" > "$output/glibc-version"
cp "$work/glibc/csu/libc-start.c" "$output/libc-start.c"
printf 'Recipient rebuild with modified glibc %s completed\n' "$version"
