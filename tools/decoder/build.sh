#!/bin/sh
# SPDX-License-Identifier: MIT
# Native, offline, minimal standalone CLI. No PodCairn/FFmpeg linkage.
# Usage: sh tools/decoder/build.sh SOURCE.tar.xz SOURCE.asc KEY.asc EMPTY-OUTPUT [--static-pie [REPLACEMENT-LIBC-DIR]]
set -eu
export LC_ALL=C
umask 022
[ "$#" = 4 ] || { { [ "$#" = 5 ] || [ "$#" = 6 ]; } && [ "$5" = --static-pie ]; } || { echo 'expected source, signature, key, new output directory and optional static PIE/replacement libc directory' >&2; exit 1; }
link_flags="-static -Wl,-Map=ffmpeg-link.map"
static_pie=${5:-}
if [ "$static_pie" = --static-pie ]; then
    link_flags="-static-pie -Wl,-z,relro,-z,now,-Map=ffmpeg-link.map"
    if [ "$#" = 6 ]; then
        # Explicit recipient rebuild only. Keep the compatible installed
        # startup files and other runtime archives; replace libc.a itself.
        replacement=$(realpath -e "$6")
        case "$replacement" in /*) ;; *) exit 1;; esac
        case "$replacement" in *[!A-Za-z0-9_./+-]*) exit 1;; esac
        test -f "$replacement/libc.a" && test ! -L "$replacement/libc.a"
        link_flags="$link_flags -L$replacement"
    fi
fi
script=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
source=$(realpath "$1"); signature=$(realpath "$2"); key=$(realpath "$3")
mkdir "$4"; out=$(realpath "$4")
version=9.1
fingerprint=FCF986EA15E6E293A5644F10B4322F04D67658D8
# These pins were verified against the upstream release signature.
printf '%s  %s\n' 1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433 "$source" | sha256sum -c -
printf '%s  %s\n' 8c0bf6017492434e11766c6cc841b30e4a6b31e896eaf813de0acd05757fd50e "$signature" | sha256sum -c -
printf '%s  %s\n' 397b3becedcd5a98769967ff1ff8501ddc89f8368b8f766e4701377d7dbaabe5 "$key" | sha256sum -c -
mkdir -m 700 "$out/keyring"
cleanup_keyring() {
    # Stop only this build's private GPG agents before removing their sockets.
    # BusyBox rm can otherwise race an agent unlinking its own socket.
    if [ -d "$out/keyring" ]; then
        gpgconf --homedir "$out/keyring" --kill all >/dev/null 2>&1 || :
        rm -rf -- "$out/keyring" 2>/dev/null || rm -rf -- "$out/keyring"
    fi
    test ! -e "$out/keyring"
}
trap 'status=$?; cleanup_keyring || status=1; exit "$status"' EXIT
# Trust the pinned upstream fingerprint, not ambient GPG configuration.
gpg --homedir "$out/keyring" --batch --import "$key" > /dev/null 2>&1
gpg --homedir "$out/keyring" --batch --status-fd 1 --verify "$signature" "$source" > "$out/signature-status" 2>/dev/null
awk -v fp="$fingerprint" '$1=="[GNUPG:]" && $2=="VALIDSIG" { if ($3==fp) good++; else bad++ } END { exit !(good==1 && !bad) }' "$out/signature-status"
# The keyring is no longer needed; do not retain agents through compilation.
cleanup_keyring
trap - EXIT
# Exact upstream archive, verified before extraction; no network during build.
mkdir "$out/source" "$out/build" "$out/notices" "$out/corresponding-source"
tar -xJf "$source" -C "$out/source" --no-same-owner
src="$out/source/ffmpeg-$version"
test "$(cat "$src/RELEASE")" = "$version"
patch -d "$src" -p1 < "$script/ffmpeg.patch"
cp "$script/sandbox.h" "$src/fftools/podcairn_sandbox.h"
cd "$out/build"
# Normal CLI needs a small internal audio conversion path to its null muxer.
# No encoded output is ever retained or provided to a consumer.
set -- --disable-autodetect --disable-everything --disable-network --disable-devices \
  --disable-avdevice --disable-doc --disable-ffplay --disable-ffprobe \
  --disable-shared --enable-static --disable-iconv --enable-ffmpeg \
  --enable-protocol=fd \
  --enable-demuxer=aac,ac3,eac3,aiff,amr,amrnb,amrwb,asf,au,caf,flac,loas,matroska,mov,mp3,ogg,tta,w64,wav,wv \
  --enable-decoder=aac,aac_latm,ac3,eac3,alac,amrnb,amrwb,flac,mp1,mp1float,mp2,mp2float,mp3,mp3float,opus,vorbis,speex,tta,wavpack,wmav1,wmav2,wmapro,wmalossless,gsm,gsm_ms,adpcm_g722,adpcm_ima_wav,adpcm_ima_qt,adpcm_ms,pcm_alaw,pcm_mulaw,pcm_s8,pcm_u8,pcm_s16le,pcm_s16be,pcm_u16le,pcm_u16be,pcm_s24le,pcm_s24be,pcm_u24le,pcm_u24be,pcm_s32le,pcm_s32be,pcm_u32le,pcm_u32be,pcm_s64le,pcm_s64be,pcm_f32le,pcm_f32be,pcm_f64le,pcm_f64be \
  --enable-parser=aac,aac_latm,ac3,amr,flac,mpegaudio,opus,vorbis \
  --enable-filter=aresample --enable-muxer=null --enable-encoder=pcm_s16le \
  --extra-ldflags="$link_flags"
if [ "$static_pie" = --static-pie ]; then
    set -- "$@" --cc=cc --ld=cc --enable-pic
fi
case "$(uname -m)" in
  x86_64) command -v nasm >/dev/null; nasm -v > "$out/nasm-version"; set -- "$@" --x86asmexe="$(command -v nasm)";;
  aarch64) ;;
  *) echo 'unsupported native architecture' >&2; exit 1;;
esac
printf '%s\n' "$@" > "$out/configure-arguments"
echo "Configuring FFmpeg $version for $(uname -m)"
"$src/configure" "$@" > "$out/configure-summary"
echo "FFmpeg configuration complete"
for flag in GPL NONFREE VERSION3; do grep -Fx "#define CONFIG_$flag 0" config.h >/dev/null; done
grep -Fx 'License: LGPL version 2.1 or later' "$out/configure-summary" >/dev/null
# Compile-time inventory: only the descriptor input protocol and null muxer.
test "$(grep -E '^#define CONFIG_[A-Z0-9_]+_PROTOCOL 1$' config_components.h)" = '#define CONFIG_FD_PROTOCOL 1'
test "$(grep -E '^#define CONFIG_[A-Z0-9_]+_MUXER 1$' config_components.h)" = '#define CONFIG_NULL_MUXER 1'
echo "Compiling FFmpeg with ${BUILD_JOBS:-2} jobs"
make -j"${BUILD_JOBS:-2}" ffmpeg
echo "FFmpeg compilation complete; checking executable and collecting corresponding source"
# Keep the actual linker map and toolchain identity, not merely a list of
# requested dependencies. This is input to the native link-input/SBOM review.
test -s ffmpeg-link.map
readelf -W -h -l -d ffmpeg > "$out/elf-inventory"
if grep -E 'INTERP|\(NEEDED\)' "$out/elf-inventory"; then
    echo 'decoder is not a self-contained executable' >&2; exit 1
fi
cc -v > "$out/compiler-version" 2>&1
ld --version > "$out/linker-version"
cp ffmpeg "$out/podcairn-ffmpeg"
(cd "$out"; sha256sum podcairn-ffmpeg) > "$out/binary-sha256"
# Exact upstream notices, plus original integration code licence. These are
# necessary inputs to packaging, not evidence that all runtime libc/other
# toolchain distribution obligations have been satisfied.
cp "$src/COPYING.LGPLv2.1" "$src/COPYING.LGPLv3" "$src/LICENSE.md" "$src/CREDITS" "$out/notices/"
cp "$script/../../LICENSE" "$out/notices/PodCairn-MIT"
# Preserve complete source and actual build material. Production release
# tooling must associate this with the distributed binary and provide durable
# corresponding-source access, including any additional bundled components.
cp "$source" "$out/corresponding-source/ffmpeg-$version.tar.xz"
cp "$signature" "$out/corresponding-source/ffmpeg-$version.tar.xz.asc"
cp "$key" "$out/corresponding-source/ffmpeg-devel.asc"
mkdir -p "$out/corresponding-source/tools/decoder"
cp "$script/../../LICENSE" "$out/corresponding-source/LICENSE"
cp "$script/ffmpeg.patch" "$script/sandbox.h" "$script/build.sh" "$out/corresponding-source/tools/decoder/"
cp "$out/configure-arguments" "$out/configure-summary" "$out/binary-sha256" config.h config_components.h "$out/corresponding-source/"

cp ffmpeg-link.map "$out/elf-inventory" "$out/compiler-version" "$out/linker-version" "$out/corresponding-source/"
cp ffbuild/config.mak "$out/corresponding-source/"
