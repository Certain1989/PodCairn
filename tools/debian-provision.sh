#!/bin/bash
# SPDX-License-Identifier: MIT
# Run only inside the disposable pinned Debian builder. APT resolves the
# complete installed closure. Keep acquisition and networkless install separate.
# The production decoder does not rebuild libc. Its recipient source recipe
# uses the same pinned packages and provisioning path, with extra tools only
# when explicitly rebuilding the library itself.
package_roots() {
    [[ $# == 3 ]] || return 1
    local role=$1 arch=$2 profile=$3
    [[ $role =~ ^(native|go)$ && $arch =~ ^(amd64|arm64)$ && $profile =~ ^(build|recipient)$ ]] || return 1
    [[ $profile == build || $role == native ]] || return 1
    local -a packages=(ca-certificates)
    if [[ $role == native ]]; then
        packages+=(gcc libc6-dev make binutils linux-libc-dev patch xz-utils gpg gpg-agent gnupg-utils python3)
        [[ $arch != amd64 ]] || packages+=(nasm)
        if [[ $profile == recipient ]]; then
            packages+=(dpkg-dev bison gawk texinfo)
        fi
    fi
    printf '%s\n' "${packages[@]}"
}
# Permit testing the pure package-root selector without running APT or
# modifying the caller's filesystem.
if [[ ${BASH_SOURCE[0]} != "$0" ]]; then return; fi
set -euo pipefail
export LC_ALL=C DEBIAN_FRONTEND=noninteractive
umask 022
[[ ( $# == 4 || $# == 5 ) && $1 =~ ^(fetch|install|source)$ && $2 =~ ^(native|go)$ && $3 == /inputs && $4 == /provision ]]
phase=$1 role=$2 inputs=$3 work=$4
profile=build
if [[ $# == 5 ]]; then
    [[ $5 == recipient && $role == native && $phase != source ]]
    profile=recipient
fi
[[ $(id -u) == 0 ]]
. /etc/os-release
[[ $ID == debian && $VERSION_CODENAME == trixie ]]
arch=$(dpkg --print-architecture)
[[ $arch == amd64 || $arch == arm64 ]]
[[ -z $(dpkg --print-foreign-architectures) ]]
[[ $(grep -c "^Architectures: $arch$" "$inputs/snapshot.sources") == 3 ]]
sha256sum -c "$inputs/keyring.sha256"
options=(-o "Dir::Etc::sourcelist=$inputs/snapshot.sources" -o Dir::Etc::sourceparts=-
    -o "Dir::State::lists=$work/lists" -o "Dir::Cache::archives=$work/archives"
    -o Dir::Cache::pkgcache= -o Dir::Cache::srcpkgcache=
    -o Acquire::Retries=2 -o Acquire::http::Timeout=60 -o Acquire::https::Timeout=60
    -o Acquire::AllowInsecureRepositories=false -o Acquire::AllowDowngradeToInsecureRepositories=false
    -o APT::Get::AllowUnauthenticated=false -o Acquire::https::Verify-Peer=true
    -o Acquire::https::Verify-Host=true -o APT::Update::Error-Mode=any)
apt() { timeout --kill-after=10s 600 apt-get "${options[@]}" "$@"; }
cache() { timeout --kill-after=10s 120 apt-cache "${options[@]}" "$@"; }
check_release() { (cd "$work/lists"; sha256sum -c "$inputs/inrelease.sha256"); }
installed() {
    dpkg-query -W -f='${db:Status-Abbrev}\t${binary:Package}\t${Architecture}\t${Version}\t${source:Package}\t${source:Version}\n' |
        awk -F '\t' 'NF!=6 || $1!="ii " {bad=1; next} {sub(/^[^\t]*\t/, ""); print} END {exit bad}' | sort
}
# Use the runner's already qualified HTTPS trust for acquisition only.
if [[ $phase != install ]]; then
    transport_ca=/run/secrets/snapshot-ca
    [[ -f $transport_ca && -s $transport_ca && $(stat -c %s "$transport_ca") -le 4194304 ]]
    options+=(-o "Acquire::https::CAInfo=$transport_ca")
fi
if [[ $phase == source ]]; then
    [[ $role == native && $(cat "$work/role") == native && $(cat "$work/profile") == build && -s /decoder/linked-inputs.tsv ]]
    check_release
    mapfile -t requested < <(awk -F '\t' 'NF==7 {print $6 "=" $7}' /decoder/linked-inputs.tsv | sort -u)
    ((${#requested[@]} > 0 && ${#requested[@]} <= 32))
    if printf '%s\n' "${requested[@]}" | grep -Ev '^[a-z0-9][a-z0-9+.-]*=[0-9][0-9A-Za-z.+:~\-]*$'; then exit 1; fi
    install -d -o _apt -g root -m 0755 "$work/sources"
    cd "$work/sources"
    apt --print-uris --download-only --only-source source "${requested[@]}" > "$work/source-plan"
    awk '/^\047/ {if ($1 !~ /^\047https:\/\/snapshot.debian.org\/archive\// || $3 !~ /^[0-9]+$/) exit 1; bytes += $3} END {if (bytes <= 0 || bytes > 1073741824) exit 1}' "$work/source-plan"
    apt --download-only --only-source source "${requested[@]}"
    [[ $(du -sb "$work" | cut -f1) -le 2147483648 ]]
    exit 0
fi
if [[ $phase == fetch ]]; then
    mkdir "$work"; mkdir "$work/lists" "$work/archives" "$work/evidence"
    installed > "$work/evidence/before.tsv"
    roots=$(package_roots "$role" "$arch" "$profile")
    { cut -f1 "$work/evidence/before.tsv"; printf '%s\n' "$roots"; } | sort -u > "$work/requested"
    if grep -Ev '^[a-z0-9][a-z0-9+.-]*(:[a-z0-9-]+)?$' "$work/requested"; then exit 1; fi
    apt update -qq
    check_release
    mapfile -t requested < "$work/requested"
    apt --print-uris --download-only --no-install-recommends --no-remove -y install "${requested[@]}" > "$work/plan"
    # Bound planned archive bytes before downloading. Only APT interprets URIs.
    awk '/^\047/ {if ($1 !~ /^\047https:\/\/snapshot.debian.org\/archive\// || $3 !~ /^[0-9]+$/) exit 1; bytes += $3} END {if (bytes > 1073741824) exit 1}' "$work/plan"
    apt --download-only --no-install-recommends --no-remove -y install "${requested[@]}"
    (cd "$work/archives"; shopt -s nullglob; debs=(*.deb); if ((${#debs[@]})); then sha256sum -- "${debs[@]}"; fi) > "$work/download.sha256"
    (cd "$work/archives"; shopt -s nullglob; for deb in *.deb; do
        printf '%s\t%s\t%s\t%s\t%s\n' "$(dpkg-deb -f "$deb" Package)" "$(dpkg-deb -f "$deb" Architecture)" \
            "$(dpkg-deb -f "$deb" Version)" "$(sha256sum -- "$deb" | cut -d' ' -f1)" "$(stat -c %s -- "$deb")"
    done) | sort > "$work/evidence/downloads.tsv"
    [[ $(du -sb "$work" | cut -f1) -le 2147483648 ]]
    printf '%s\n' "$role" > "$work/role"
    printf '%s\n' "$profile" > "$work/profile"
else
    [[ $(cat "$work/role") == "$role" && $(cat "$work/profile") == "$profile" ]]
    check_release
    (cd "$work/archives"; shopt -s nullglob; debs=(*.deb); if ((${#debs[@]})); then sha256sum -- "${debs[@]}"; fi) > "$work/download.current"
    cmp "$work/download.sha256" "$work/download.current"
    mapfile -t requested < "$work/requested"
    # The caller runs this phase in a BuildKit RUN --network=none layer.
    apt --no-download --no-install-recommends --no-remove -y install "${requested[@]}"
    installed > "$work/evidence/installed.tsv"
    mapfile -t installed_versions < <(awk -F '\t' '{print $1 "=" $3}' "$work/evidence/installed.tsv")
    ((${#installed_versions[@]} > 0))
    cache show "${installed_versions[@]}" > "$work/evidence/binary-index.txt"
    mapfile -t source_names < <(cut -f4 "$work/evidence/installed.tsv" | sort -u)
    cache --only-source showsrc "${source_names[@]}" > "$work/evidence/source-index.txt"
    [[ $(du -sb "$work" | cut -f1) -le 2147483648 ]]
fi
