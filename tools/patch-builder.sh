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
        crypto=aeefa2c86329553f6303cec6eeff7a36fd4045828ad94116d6a0cbf1e3d1fef5
        ssl=d7650314d10804e342c36b73f7258c3420376933689ebe985a65627767666daa
        zlib=7b05bc778b8b25cd880835b40114182bd4d1581717504d0129c810c0a14291cb
        ;;
    aarch64)
        crypto=80d6fd375a428a828742f094ef2211adc0fb1d7307fbb70ffb3e8064782bbc6a
        ssl=0c9b58b12c5f26c0b59cae1c1d88b2c8357d0c327abf1769647147ab2109a269
        zlib=d3e30d012a3445222b0b4a28f1d4d97ce67387f8b48561921111696da174f0de
        ;;
    *) echo "unsupported builder architecture" >&2; exit 1 ;;
esac

check_packages() {
    printf '%s  %s\n' "$crypto" libcrypto3-3.5.9-r2.apk \
        "$ssl" libssl3-3.5.9-r2.apk "$zlib" zlib-1.4-r0.apk | sha256sum -c -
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
        for package in libcrypto3-3.5.9-r2 libssl3-3.5.9-r2 zlib-1.4-r0; do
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
        for item in libcrypto3=3.5.9-r2 libssl3=3.5.9-r2 zlib=1.4-r0; do
            grep -Fx "$item" after.txt
        done
        sha256sum -c runtime-files.sha256
        test "$(go env GOVERSION)" = go1.27.4
        cd /
        rm -rf "$dir"
        ;;
    *) echo "usage: $0 fetch|install" >&2; exit 1 ;;
esac
