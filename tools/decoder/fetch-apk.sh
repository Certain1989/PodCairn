#!/bin/sh
# SPDX-License-Identifier: MIT
# Retrieve one exact locked Alpine APK. Callers still verify the complete lock,
# package digest and Alpine signature before offline installation.
set -eu
export LC_ALL=C

[ "$#" = 4 ] || { echo 'usage: fetch-apk.sh ARCH FILE SHA256 DESTINATION' >&2; exit 2; }
arch=$1
file=$2
expected=$3
destination=$4
case "$arch" in x86_64|aarch64) ;; *) echo 'unsupported Alpine architecture' >&2; exit 2;; esac
case "$file" in
    ''|*/*|*..*|*[!A-Za-z0-9._+~-]*) echo 'invalid pinned APK filename' >&2; exit 2;;
esac
case "$file" in *.apk) ;; *) echo 'invalid pinned APK filename' >&2; exit 2;; esac
case "$expected" in
    *[!0-9a-f]*|'') echo 'invalid APK digest pin' >&2; exit 2;;
esac
[ "${#expected}" = 64 ] || { echo 'invalid APK digest pin' >&2; exit 2; }
case "$destination" in */*) parent=${destination%/*};; *) parent=.;; esac
[ -d "$parent" ] && [ ! -e "$destination" ] && [ ! -L "$destination" ] || {
    echo 'APK destination must be new in an existing directory' >&2; exit 1;
}

scratch=
error=
cleanup() {
    [ -z "$scratch" ] || rm -f -- "$scratch"
    [ -z "$error" ] || rm -f -- "$error"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

version=v3.24
path="$version/main/$arch/$file"
# Both hosts are listed by Alpine's official mirror service. TLS and exact
# SHA-256/APK signature checks remain mandatory regardless of retrieval host.
set -- \
    "https://dl-cdn.alpinelinux.org/alpine/$path" \
    "https://ftp.halifax.rwth-aachen.de/alpine/$path" \
    "https://mirror.fel.cvut.cz/alpine/$path" \
    "https://mirror.latigo.net/alpine/$path"
endpoint=0
while [ "$#" -gt 0 ]; do
    endpoint=$((endpoint + 1))
    url=$1
    shift
    host=$(printf '%s\n' "$url" | cut -d/ -f3)
    attempt=1
    while [ "$attempt" -le 2 ]; do
        scratch=$(mktemp "$parent/.apk-download.XXXXXXXX")
        error=$(mktemp "$parent/.apk-error.XXXXXXXX")
        # Linux RLIMIT_FSIZE uses 512-byte units: the process tree cannot grow
        # this response beyond 128 MiB before the post-transfer size check.
        if (ulimit -f 262144; exec wget -q -T 60 -O "$scratch" "$url") 2>"$error"; then
            size=$(wc -c < "$scratch")
            if [ "$size" -le 134217728 ]; then
                digest=$(sha256sum "$scratch" | cut -d ' ' -f1)
                if [ "$digest" = "$expected" ]; then
                    if ! ln "$scratch" "$destination"; then
                        echo "APK $arch/$file: destination appeared during retrieval; refusing replacement" >&2
                        rm -f -- "$scratch" "$error"
                        scratch= error=
                        exit 1
                    fi
                    rm -f -- "$scratch" "$error"
                    scratch= error=
                    echo "APK $arch/$file endpoint $host: downloaded and SHA-256 verified ($size bytes)" >&2
                    exit 0
                fi
                echo "APK $arch/$file endpoint $host: integrity mismatch; refusing fallback" >&2
                rm -f -- "$scratch" "$error"
                scratch= error=
                exit 1
            fi
            echo "APK $arch/$file endpoint $host: object exceeds 128 MiB" >&2
            rm -f -- "$scratch" "$error"
            scratch= error=
            exit 1
        fi
        message=$(cat "$error")
        rm -f -- "$scratch"
        scratch=
        if printf '%s\n' "$message" | grep -Eq 'HTTP[^[:cntrl:]]*404|404 Not Found'; then
            echo "APK $arch/$file endpoint $host: not found; trying next approved mirror" >&2
            rm -f -- "$error"
            error=
            break
        fi
        if printf '%s\n' "$message" | grep -Eq "^wget: (download timed out|bad address '[A-Za-z0-9.-]+'|can.t connect to remote host \\([^)]*\\): (Connection refused|Connection timed out|Network is unreachable|No route to host)|error getting response: (Connection reset by peer|Connection timed out))$"; then
            rm -f -- "$error"
            error=
            if [ "$attempt" -lt 2 ]; then
                echo "APK $arch/$file endpoint $host: transient transport failure; retrying once" >&2
                attempt=$((attempt + 1))
                sleep 2
                continue
            fi
            echo "APK $arch/$file endpoint $host: transient retries exhausted; trying next approved mirror" >&2
            break
        fi
        # Certificate, TLS, authentication and unknown failures never get
        # hidden by another host. This keeps alternate retrieval narrow.
        echo "APK $arch/$file endpoint $host: retrieval failed; refusing fallback" >&2
        rm -f -- "$error"
        error=
        exit 1
    done
done
echo "APK $arch/$file: all approved endpoints failed" >&2
exit 1
