#!/bin/sh
# Identify the actual installed toolchain/OS inputs used by the build. Do not
# include runner-injected /etc/hosts, resolv.conf or ephemeral APK timestamps.
set -eu
set -o pipefail
export LC_ALL=C
arch=$(apk --print-arch)
case "$arch" in x86_64|aarch64) ;; *) exit 1 ;; esac
# The signed APK package inventory, compiler files, system binaries, dynamic
# libraries, trust roots and original runtime account snapshot must agree.
# Include symlink targets; sorted lines remove traversal/order differences.
digest=$(
    {
        apk list --installed | sort
        find /bin /sbin /lib /usr/bin /usr/sbin /usr/lib /usr/local/go /etc/apk /etc/ssl \
            /etc/passwd /etc/group /etc/alpine-release /tmp/podcairn-runtime-passwd \
            -path /lib/apk -prune -o -type f -exec sha256sum {} +
        find /bin /sbin /lib /usr/bin /usr/sbin /usr/lib /usr/local/go /etc/apk /etc/ssl \
            -path /lib/apk -prune -o -type l -exec sh -ec 'for path do printf "%s -> %s\n" "$path" "$(readlink "$path")"; done' sh {} +
    } | sort | sha256sum | cut -d ' ' -f1
)
printf 'PODCAIRN_BUILDER_FINGERPRINT %s %s\n' "$arch" "$digest"
