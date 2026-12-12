#!/bin/sh
# Rebuild the official pinned builder with only the exact Alpine fixes.
# Acquire signed files in a network-enabled step; install offline.
set -eu
export LC_ALL=C
dir=/tmp/podcairn-builder-apks
lock=/tmp/builder-apks.lock
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
test "$(cut -d. -f1,2 /etc/alpine-release)" = 3.24
arch=$(apk --print-arch)
case "$arch" in x86_64|aarch64) ;; *) echo "unsupported builder architecture" >&2; exit 1 ;; esac
ca_version=20261020-r0
# Keep the CA package identity checked against the pinned builder on both architectures.
for package in ca-certificates ca-certificates-bundle; do
    awk '/^P:/ { p=substr($0,3) } /^V:/ { print p "=" substr($0,3) }' /lib/apk/db/installed | grep -Fx "$package=$ca_version"
done

# The tracked lock is the single source for exact versions and per-arch hashes.
# Validate its complete schema and symmetry before forming filenames or URLs.
prepare_lock() {
    awk -v arch="$arch" '
        NF != 4 || ($1 != "x86_64" && $1 != "aarch64") ||
        length($2) != 64 || $2 !~ /^[0-9a-f]+$/ ||
        $3 !~ /^[a-z0-9][a-z0-9_-]*$/ || $4 !~ /^[0-9][0-9a-z.]*-r[0-9]+$/ { bad=1; next }
        {
            key=$1 SUBSEP $3
            if (key in pins) bad=1
            pins[key]=$4
            count++
            if ($1==arch) {
                print $2 "  " $3 "-" $4 ".apk" > "SHA256SUMS"
                print $3 "=" $4 > "expected.txt"
            }
        }
        END {
            if (count==0) bad=1
            for (key in pins) {
                split(key, pair, SUBSEP)
                other=(pair[1]=="x86_64" ? "aarch64" : "x86_64") SUBSEP pair[2]
                if (!(other in pins) || pins[other]!=pins[key]) bad=1
            }
            if (bad) exit 1
        }
    ' "$lock"
    test -s SHA256SUMS && test -s expected.txt
}

check_packages() {
    sha256sum -c SHA256SUMS
    set --
    while read -r hash filename; do set -- "$@" "./$filename"; done < SHA256SUMS
    apk verify "$@"
}

inventory() {
    awk '/^P:/ { p=substr($0,3) } /^V:/ { print p "=" substr($0,3) }' /lib/apk/db/installed | sort
}

unchanged_packages() {
    awk -F= 'NR==FNR { pinned[$1]=1; next } !($1 in pinned)' expected.txt "$1"
}

case "${1:-}" in
    fetch)
        umask 077
        mkdir "$dir"
        cd "$dir"
        prepare_lock
        fetch_started=$(date +%s)
        total_bytes=0
        if [ -n "${PODCAIRN_BUILD_INPUTS:-}" ]; then
            input_dir="$PODCAIRN_BUILD_INPUTS/apks/$arch"
            test -d "$input_dir" && test ! -L "$input_dir"
            expected_files=$(awk '{print $2}' SHA256SUMS | sort)
            actual_files=$(find "$input_dir" -maxdepth 1 -type f -name '*.apk' -print | sed 's|.*/||' | sort)
            test "$actual_files" = "$expected_files" || {
                echo "Verified bundle APK inventory differs from builder lock for $arch" >&2
                exit 1
            }
            while read -r hash filename; do
                test -f "$input_dir/$filename" && test ! -L "$input_dir/$filename"
                cp "$input_dir/$filename" "$filename"
                size=$(wc -c < "$filename")
                total_bytes=$((total_bytes + size))
                test "$total_bytes" -le 2147483648 || {
                    echo "Builder APK inputs for $arch exceed 2 GiB aggregate limit" >&2
                    exit 1
                }
                test "$(($(date +%s) - fetch_started))" -le 1800 || {
                    echo "Builder APK input staging for $arch exceeds 30 minute aggregate limit" >&2
                    exit 1
                }
            done < SHA256SUMS
        else
        while read -r hash filename; do
            elapsed=$(($(date +%s) - fetch_started))
            remaining=$((1800 - elapsed))
            test "$remaining" -gt 0 || {
                echo "Builder APK retrieval for $arch exceeds 30 minute aggregate limit" >&2
                exit 1
            }
            timeout "$remaining" sh "$script_dir/decoder/fetch-apk.sh" "$arch" "$filename" "$hash" "$filename" || {
                echo "Builder APK retrieval for $arch failed or exceeded its aggregate deadline" >&2
                exit 1
            }
            size=$(wc -c < "$filename")
            total_bytes=$((total_bytes + size))
            test "$total_bytes" -le 2147483648 || {
                echo "Builder APK inputs for $arch exceed 2 GiB aggregate limit" >&2
                exit 1
            }
            elapsed=$(($(date +%s) - fetch_started))
            test "$elapsed" -le 1800 || {
                echo "Builder APK retrieval for $arch exceeds 30 minute aggregate limit" >&2
                exit 1
            }
        done < SHA256SUMS
        fi
        check_packages
        ;;
    install)
        cd "$dir"
        rm SHA256SUMS expected.txt
        prepare_lock
        check_packages
        inventory > before.txt
        # BusyBox may update the builder account database. Snapshot the original
        # pinned runtime identity before that installation, without reverting
        # the package-managed builder account database.
        test ! -e /tmp/podcairn-runtime-passwd
        cp /etc/passwd /tmp/podcairn-runtime-passwd
        chmod 644 /tmp/podcairn-runtime-passwd
        sha256sum /tmp/podcairn-runtime-passwd /etc/ssl/certs/ca-certificates.crt > runtime-files.sha256
        set --
        while read -r hash filename; do set -- "$@" "./$filename"; done < SHA256SUMS
        apk --no-network --repositories-file /dev/null --no-cache add --upgrade "$@"
        inventory > after.txt
        # No package outside the explicit lock may change, appear or disappear.
        unchanged_packages before.txt > before-other.txt
        unchanged_packages after.txt > after-other.txt
        cmp before-other.txt after-other.txt
        while IFS= read -r item; do grep -Fx "$item" after.txt; done < expected.txt
        sha256sum -c runtime-files.sha256
        test "$(go env GOVERSION)" = go1.27.5
        cd /
        rm -rf "$dir"
        ;;
    *) echo "usage: $0 fetch|install" >&2; exit 1 ;;
esac
