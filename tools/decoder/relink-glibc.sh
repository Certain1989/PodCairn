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
# glibc builds with -nostdinc. Debian puts the native asm UAPI headers in
# a multiarch directory, which the ordinary GCC include search no longer
# supplies. Give configure a kernel-header-only view of the installed,
# authenticated linux-libc-dev package; never import installed libc headers
# or change /usr/include. Preserve symlink targets in Debian's UAPI layout.
arch=$(dpkg --print-architecture)
multiarch=$(gcc -print-multiarch)
case "$arch:$multiarch" in
    amd64:x86_64-linux-gnu|arm64:aarch64-linux-gnu) ;;
    *) echo "Unsupported native kernel header architecture" >&2; exit 1;;
esac
dpkg-query -L linux-libc-dev > "$work/kernel-files"
mkdir "$work/headers"
for path in /usr/include/linux /usr/include/asm-generic "/usr/include/$multiarch/asm"; do
    if [[ ! -d $path ]] || ! grep -Fxq "$path" "$work/kernel-files"; then
        printf 'Missing installed Linux UAPI directory: %s\n' "$path" >&2
        exit 1
    fi
    ln -s "$path" "$work/headers/${path##*/}"
done
# Fail before the expensive libc build if its actual restricted header search
# cannot resolve common and native UAPI headers.
{
    printf '#include <linux/errno.h>\n#include <linux/version.h>\n#include <linux/futex.h>\n#include <asm/unistd.h>\n'
    if [[ $arch == amd64 ]]; then printf '#include <asm/prctl.h>\n'; fi
} | gcc -nostdinc -isystem "$(gcc -print-file-name=include)" -isystem "$work/headers" -E -x c - >/dev/null
printf 'Verified native Linux UAPI header view for %s\n' "$multiarch"
printf '%s\n' native-stage:recipient-source-extract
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
    printf '%s\n' native-stage:recipient-libc-configure
    CFLAGS=-O2 "$work/glibc/configure" --prefix=/usr --disable-werror --with-headers="$work/headers"
    printf '%s\n' native-stage:recipient-libc-build
    # The recipient links libc.a. Do not build glibc's unrelated test/support programs.
    make -j"${BUILD_JOBS:-2}" lib
)
install -m 0444 "$work/build/libc.a" "$work/replacement/libc.a"
# Run the real delivered source recipe from the corresponding-source directory,
# not the producer's FFmpeg object tree. The replacement libc is explicit.
printf '%s\n' native-stage:recipient-decoder-build
sh "$material/tools/decoder/build.sh" "$material/ffmpeg-9.1.tar.xz" \
    "$material/ffmpeg-9.1.tar.xz.asc" "$material/ffmpeg-devel.asc" "$work/decoder" \
    --static-pie "$work/replacement"
# Record and check the actual map rather than trusting a requested -L flag.
printf '%s\n' native-stage:recipient-link-check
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
