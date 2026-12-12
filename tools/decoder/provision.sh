#!/bin/sh
# SPDX-License-Identifier: MIT
# Prepare a native Alpine decoder compiler, using only pinned signed APKs.
# Usage: provision.sh fetch DIR | provision.sh install DIR
set -eu
export LC_ALL=C
umask 022
[ "$#" = 2 ] || exit 1
operation=$1
[ "$(cut -d. -f1,2 /etc/alpine-release)" = 3.24 ]
arch=$(apk --print-arch)
case "$arch" in x86_64|aarch64) ;; *) exit 1;; esac
script=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
case "$operation" in fetch) mkdir "$2";; install) test -d "$2";; *) exit 1;; esac
cd "$2"
# Do not trust the supplied directory's manifest or generate installation URLs
# from downloaded metadata. The complete lock must be consistent across arches.
awk -v arch="$arch" -f "$script/lock.awk" "$script/apks.lock" > locked.sha256
test -s locked.sha256
if [ "$operation" = fetch ]; then
    fetch_started=$(date +%s)
    total_bytes=0
    if [ -n "${PODCAIRN_BUILD_INPUTS:-}" ]; then
        input_dir="$PODCAIRN_BUILD_INPUTS/apks/$arch"
        [ -d "$input_dir" ] && [ ! -L "$input_dir" ]
        expected_files=$(awk '{print $2}' locked.sha256 | sort)
        actual_files=$(find "$input_dir" -maxdepth 1 -type f -name '*.apk' -print | sed 's|.*/||' | sort)
        [ "$actual_files" = "$expected_files" ] || {
            echo "Verified bundle APK inventory differs from decoder lock for $arch" >&2
            exit 1
        }
        while read -r hash filename; do
            [ -f "$input_dir/$filename" ] && [ ! -L "$input_dir/$filename" ]
            cp "$input_dir/$filename" "$filename"
            size=$(wc -c < "$filename")
            total_bytes=$((total_bytes + size))
            [ "$total_bytes" -le 2147483648 ] || {
                echo "Decoder APK inputs for $arch exceed 2 GiB aggregate limit" >&2
                exit 1
            }
            [ "$(($(date +%s) - fetch_started))" -le 1800 ] || {
                echo "Decoder APK input staging for $arch exceeds 30 minute aggregate limit" >&2
                exit 1
            }
        done < locked.sha256
    else
    while read -r hash filename; do
        elapsed=$(($(date +%s) - fetch_started))
        remaining=$((1800 - elapsed))
        [ "$remaining" -gt 0 ] || {
            echo "Decoder APK retrieval for $arch exceeds 30 minute aggregate limit" >&2
            exit 1
        }
        timeout "$remaining" sh "$script/fetch-apk.sh" "$arch" "$filename" "$hash" "$filename" || {
            echo "Decoder APK retrieval for $arch failed or exceeded its aggregate deadline" >&2
            exit 1
        }
        size=$(wc -c < "$filename")
        total_bytes=$((total_bytes + size))
        [ "$total_bytes" -le 2147483648 ] || {
            echo "Decoder APK inputs for $arch exceed 2 GiB aggregate limit" >&2
            exit 1
        }
        elapsed=$(($(date +%s) - fetch_started))
        [ "$elapsed" -le 1800 ] || {
            echo "Decoder APK retrieval for $arch exceeds 30 minute aggregate limit" >&2
            exit 1
        }
    done < locked.sha256
    fi
fi
sha256sum -c locked.sha256
set --
while read -r hash filename; do set -- "$@" "./$filename"; done < locked.sha256
# Authenticate with the pinned native Alpine trust store. No allow-untrusted.
apk verify "$@"
# Reject extras rather than letting an unexpected package participate in solving.
actual=$(find . -maxdepth 1 -type f -name '*.apk' -print | sort)
expected=$(printf '%s\n' "$@" | sort)
[ "$actual" = "$expected" ]
if [ "$operation" = install ]; then
    inventory() { awk '/^P:/ { p=substr($0,3) } /^V:/ { print p "=" substr($0,3) }' /lib/apk/db/installed | sort; }
    inventory > before.txt
    awk -v arch="$arch" '$1==arch {print $3 "=" $4}' "$script/apks.lock" | sort > expected.txt
    apk --no-network --repositories-file /dev/null --no-cache add --upgrade "$@"
    inventory > after.txt
    while IFS= read -r item; do grep -Fx "$item" after.txt; done < expected.txt
    for phase in before after; do
        awk -F= 'NR==FNR { pinned[$1]=1; next } !($1 in pinned)' expected.txt "$phase.txt" > "$phase-other.txt"
    done
    cmp before-other.txt after-other.txt
fi
