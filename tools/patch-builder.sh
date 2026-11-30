#!/bin/sh
# Rebuild the official pinned builder with only the exact Alpine fixes.
# Acquire signed files in a network-enabled step; install offline.
set -eu
dir=/tmp/podcairn-builder-apks
test "$(cut -d. -f1,2 /etc/alpine-release)" = 3.24
arch=$(apk --print-arch)
ca_version=20261020-r0
# Keep the CA package identity checked against the pinned builder on both architectures.
for package in ca-certificates ca-certificates-bundle; do
    awk '/^P:/ { p=substr($0,3) } /^V:/ { print p "=" substr($0,3) }' /lib/apk/db/installed | grep -Fx "$package=$ca_version"
done
case "$arch" in
    x86_64)
        crypto=042026082cc9bc7872d1baa81755c50efa70b05f03b5369fdc5f0a1303009720
        ssl=18c5778cbe52e1991303f8531970b05d4e6e036ea08349322f7422f42a689dc7
        zlib=7b05bc778b8b25cd880835b40114182bd4d1581717504d0129c810c0a14291cb
        ;;
    aarch64)
        crypto=58ea027d8bd64fffac7d2106a9034341d6735387298a5e01b551429c73a13c71
        ssl=4aff30f84e7ac922b026f8b2dd574d91bb3bb01d22767a8a9a0a10c5ef64a44b
        zlib=d3e30d012a3445222b0b4a28f1d4d97ce67387f8b48561921111696da174f0de
        ;;
    *) echo "unsupported builder architecture" >&2; exit 1 ;;
esac

check_packages() {
    printf '%s  %s\n' "$crypto" libcrypto3-3.5.9-r1.apk \
        "$ssl" libssl3-3.5.9-r1.apk "$zlib" zlib-1.4-r0.apk | sha256sum -c -
    apk verify ./*.apk
}

inventory() {
    awk '/^P:/ { p=substr($0,3) } /^V:/ { print p "=" substr($0,3) }' /lib/apk/db/installed | sort
}

case "${1:-}" in
    fetch)
        umask 077
        mkdir "$dir"
        cd "$dir"
        for package in libcrypto3-3.5.9-r1 libssl3-3.5.9-r1 zlib-1.4-r0; do
            wget -q -O "$package.apk" "https://dl-cdn.alpinelinux.org/alpine/v3.24/main/$arch/$package.apk"
        done
        check_packages
        ;;
    install)
        cd "$dir"
        check_packages
        inventory > before.txt
        sha256sum /etc/passwd /etc/ssl/certs/ca-certificates.crt > runtime-files.sha256
        apk --no-network --repositories-file /dev/null --no-cache add --upgrade ./*.apk
        inventory > after.txt
        # Fail if any package other than the three expected ones changed.
        grep -Ev '^(libcrypto3|libssl3|zlib)=' before.txt > before-other.txt
        grep -Ev '^(libcrypto3|libssl3|zlib)=' after.txt > after-other.txt
        cmp before-other.txt after-other.txt
        for item in libcrypto3=3.5.9-r1 libssl3=3.5.9-r1 zlib=1.4-r0; do
            grep -Fx "$item" after.txt
        done
        sha256sum -c runtime-files.sha256
        test "$(go env GOVERSION)" = go1.27.4
        cd /
        rm -rf "$dir"
        ;;
    *) echo "usage: $0 fetch|install" >&2; exit 1 ;;
esac
