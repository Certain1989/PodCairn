#!/bin/bash
# SPDX-License-Identifier: MIT
# Collect the exact authenticated Debian source closure and actual linked
# package notices into the decoder's existing corresponding-source directory.
# Run offline in the native build stage, after authenticated source acquisition.
set -euo pipefail
export LC_ALL=C
umask 022
[[ $# == 0 && -d /decoder/corresponding-source && -d /provision/sources && -s /decoder/linked-inputs.tsv ]]
material=/decoder/corresponding-source
mkdir "$material/debian" "$material/debian/package-notices" "$material/debian/licenses"
arch=$(dpkg --print-architecture)
python3 -B tools/debian-inventory.py /provision/evidence "$arch" native "$material/debian/package-closure.json"
cp /decoder/linked-inputs.tsv "$material/debian/linked-inputs.tsv"
cp /inputs/snapshot.sources /inputs/inrelease.sha256 /inputs/keyring.sha256 "$material/debian/"
cp tools/debian-inputs.json "$material/debian/snapshot.json"
cp tools/debian-inputs.py tools/debian-inventory.py tools/debian-provision.sh tools/debian-link-inputs.sh tools/debian-source-material.sh "$material/tools/"
cp tools/decoder/relink-glibc.sh tools/decoder/RECIPIENT-REBUILD.md "$material/tools/decoder/"
# Package copyright files can be symlinked to another installed package's
# documentation. Copy the resolved regular contents, not a dangling symlink.
mapfile -t owners < <(cut -f3 /decoder/linked-inputs.tsv | sort -u)
((${#owners[@]} > 0 && ${#owners[@]} <= 32))
for owner in "${owners[@]}"; do
    name=${owner%%:*}
    [[ "$name" =~ ^[a-z0-9][a-z0-9+.-]*$ ]]
    path=$(realpath -e "/usr/share/doc/$name/copyright")
    [[ "$path" == /usr/share/doc/*/copyright && -f $path && -s $path && $(stat -c %s "$path") -le 1048576 ]]
    install -m 0444 "$path" "$material/debian/package-notices/$name.copyright"
done
for license in GPL-2 GPL-3 LGPL-2.1 LGPL-3; do
    [[ -s /usr/share/common-licenses/$license ]]
    install -m 0444 "/usr/share/common-licenses/$license" "$material/debian/licenses/$license"
done
mv /provision/sources "$material/debian/sources"
for path in "$material/debian/package-notices/"* "$material/debian/licenses/"*; do
    install -m 0444 "$path" "/decoder/notices/debian-${path##*/}"
done
chmod 0444 /decoder/notices/*
# Do not include the native compiler packages or the build tree in distributed
# source. The corresponding source, source recipe and exact package inventory
# are the recipient materials; the alternate proof binary remains local.
printf 'Collected Debian source material for %s\n' "$arch"
