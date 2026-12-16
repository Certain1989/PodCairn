#!/bin/bash
# SPDX-License-Identifier: MIT
# Record actual externally loaded files, their installed package owners and
# corresponding source identities from the GNU linker map. No guessed paths.
set -euo pipefail
export LC_ALL=C
[[ $# == 2 && -f $1 && ! -e $2 ]]
map=$1
out=$2
arch=$(dpkg --print-architecture)
[[ $arch == amd64 || $arch == arm64 ]]
# Ignore build-relative objects and archives, not unknown absolute inputs.
# GNU ld on arm64 also emits the literal generated "linker stubs" record.
inputs=$(awk -v arch="$arch" '/^LOAD / {
    if ($0 == "LOAD linker stubs" && arch == "arm64") next
    if (NF != 2) exit 1
    if ($2 ~ /^\//) print $2
    else if ($2 !~ /^[A-Za-z0-9_+./-]+\.(o|a)$/ || $2 ~ /(^|\/)\.\.(\/|$)/) exit 1
}' "$map" | sort -u)
[[ -n $inputs ]]
while IFS= read -r input; do
    path=$(realpath -e -- "$input")
    [[ $path =~ ^/usr/lib/[A-Za-z0-9_+./-]+\.(a|o)$ && -f $path && ! -L $path ]]
    ownership=$(dpkg-query -S "$path")
    owner=${ownership%: "$path"}
    [[ $ownership == "$owner: $path" && $owner =~ ^[a-z0-9][a-z0-9+.-]*(:[a-z0-9-]+)?$ ]]
    identity=$(dpkg-query -W -f='${binary:Package}\t${Architecture}\t${Version}\t${source:Package}\t${source:Version}' "$owner")
    printf '%s\t%s\t%s\n' "$(sha256sum -- "$path" | cut -d' ' -f1)" "$path" "$identity"
done <<< "$inputs" | sort -u > "$out"
[[ -s $out ]]
