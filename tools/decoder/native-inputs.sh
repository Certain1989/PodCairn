#!/bin/sh
# SPDX-License-Identifier: MIT
# Build-only evidence: every external linker LOAD input must match a file
# from the pinned signed Alpine APKs. This is a conservative input inventory,
# not a claim that every archive contributed retained object sections.
set -eu
export LC_ALL=C
[ "$#" = 4 ] || exit 1
script=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
build=$(realpath "$1"); root=$(realpath "$2"); root=${root%/}
arch=$3; output=$4
case "$arch" in x86_64|aarch64) ;; *) exit 1;; esac
case "$output" in /*) ;; *) exit 1;; esac
test ! -e "$output"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$build"
awk '/^LOAD / { if (NF != 2) exit 1; print $2 }' ffmpeg-link.map > "$work/loads"
test -s "$work/loads"
: > "$work/actual"
while IFS= read -r input; do
    real=$(realpath "$input")
    test -f "$real"
    case "$real" in
        "$build"/*) ;;
        "$root"/usr/lib/*) printf '%s\n' "${real#"$root/"}" >> "$work/actual";;
        *) echo 'Unrecognized external decoder linker input' >&2; exit 1;;
    esac
done < "$work/loads"
awk -v arch="$arch" '$1==arch {print}' "$script/native-inputs.lock" > "$work/expected"
test "$(wc -l < "$work/expected")" -eq 12
awk '{print $5}' "$work/expected" | sort > "$work/paths"
sort -u "$work/actual" > "$work/actual-sorted"
cmp -s "$work/paths" "$work/actual-sorted" || { echo 'Native linker input inventory changed' >&2; exit 1; }
while read -r target hash package version path; do
    printf '%s  %s\n' "$hash" "$root/$path" | sha256sum -c - >/dev/null
    # The source recipe is tied to the exact package version already checked
    # during signed installation. Never accept a similarly named new package.
    awk -v a="$target" -v p="$package" -v v="$version" '$1==a && $3==p && $4==v {n++} END {exit !(n==1)}' "$script/apks.lock"
done < "$work/expected"
cp "$work/expected" "$output"
printf 'Verified %s native external linker input hashes and locked APK identities\n' "$arch"
