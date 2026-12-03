#!/bin/sh
# SPDX-License-Identifier: MIT
# Build-only evidence: every external linker LOAD input must match a file
# from the pinned signed Alpine APKs. This is a conservative input inventory,
# not a claim that every archive contributed retained object sections.
set -eu
fail() { printf 'Native linker input verification: %s\n' "$1" >&2; exit 1; }
export LC_ALL=C
[ "$#" = 4 ] || exit 1
script=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
build=$(realpath "$1") || fail 'build directory unavailable'
root=$(realpath "$2") || fail 'input root unavailable'
root=${root%/}
arch=$3; output=$4
case "$arch" in x86_64|aarch64) ;; *) fail 'unsupported package architecture';; esac
case "$output" in /*) ;; *) exit 1;; esac
test ! -e "$output"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$build"
# GNU ld on AArch64 creates an internal input named "linker stubs".
# It is not a file or external library. Accept only this exact synthetic
# record on that architecture, never arbitrary multi-field LOAD records.
awk -v arch="$arch" '
    /^LOAD / {
        if (arch == "aarch64" && $0 == "LOAD linker stubs") next
        if (NF != 2) exit 1
        print $2
    }
' ffmpeg-link.map > "$work/loads" || fail 'unexpected LOAD record shape'
test -s "$work/loads" || fail 'no linker LOAD records'
: > "$work/actual"
while IFS= read -r input; do
    real=$(realpath "$input") || fail 'unresolved linker input'
    test -f "$real" || fail 'non-file linker input'
    case "$real" in
        "$build"/*) ;;
        "$root"/usr/lib/*) printf '%s\n' "${real#"$root/"}" >> "$work/actual";;
        *) echo 'Unrecognized external decoder linker input' >&2; exit 1;;
    esac
done < "$work/loads"
awk -v arch="$arch" '$1==arch {print}' "$script/native-inputs.lock" > "$work/expected"
test "$(wc -l < "$work/expected")" -eq 12 || fail 'wrong architecture lock row count'
awk '{print $5}' "$work/expected" | sort > "$work/paths"
sort -u "$work/actual" > "$work/actual-sorted"
cmp -s "$work/paths" "$work/actual-sorted" || { echo 'Native linker input inventory changed' >&2; exit 1; }
while read -r target hash package version path; do
    printf '%s  %s\n' "$hash" "$root/$path" | sha256sum -c - >/dev/null || fail "hash mismatch for $package/${path##*/}"
    # The source recipe is tied to the exact package version already checked
    # during signed installation. Never accept a similarly named new package.
    awk -v a="$target" -v p="$package" -v v="$version" '$1==a && $3==p && $4==v {n++} END {exit !(n==1)}' "$script/apks.lock" || fail "package identity mismatch for $package"
done < "$work/expected"
cp "$work/expected" "$output"
printf 'Verified %s native external linker input hashes and locked APK identities\n' "$arch"
