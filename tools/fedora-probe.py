#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Experimental Fedora input acquisition, never application admission."""
import datetime
import hashlib
import io
import json
import lzma
import os
from pathlib import Path, PurePosixPath
import platform
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest

KEY = '4F50A6114CD5C6976A7F1179655A4B02F577861E'
RELEASE = 'https://dl.fedoraproject.org/pub/fedora/linux/releases/45/Container/'
PINS = {
    'amd64': ('x86_64', '6cb5046c15bb3cada2a5ed76f86d8ee273b42bc99dbcd74d88c837788788a95d',
              '174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91'),
    'arm64': ('aarch64', 'd0f15f18bd42d94f50a5fcde3bf3acbae70e872453df3c391b28ae6bfbbfef75',
              '6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb'),
}
LIMIT = 512 * 1024 * 1024


def require(ok, message):
    if not ok:
        raise ValueError(message)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def file_hash(path):
    with path.open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def run(args, *, timeout=120, data=None, capture=False, env=None):
    return subprocess.run(args, input=data, stdout=subprocess.PIPE if capture else None,
                          check=True, timeout=timeout, env=env).stdout


def fetch(url, path, limit):
    run(['curl', '--disable', '--fail', '--silent', '--show-error', '--location',
         '--proto', '=https', '--proto-redir', '=https', '--max-redirs', '4',
         '--connect-timeout', '20', '--max-time', '180', '--max-filesize', str(limit),
         '--output', str(path), url], timeout=190)
    require(0 < path.stat().st_size <= limit, 'unexpected download size')


def signed_checksum(data, name, pin):
    matches = re.findall(r'^SHA256 \(' + re.escape(name) + r'\) = ([a-f0-9]{64})$',
                         data.decode('ascii'), re.M)
    require(matches == [pin], 'missing, ambiguous or changed signed archive checksum')


def archive_identity(path, arch):
    # Verify the exact OCI descriptor graph and all referenced compressed blobs
    # before allowing the local image transport to interpret the archive.
    with tarfile.open(path, 'r:*') as archive:
        files = {}
        total = 0
        for member in archive:
            name = PurePosixPath(member.name)
            require(not name.is_absolute() and '..' not in name.parts, 'unsafe OCI member')
            if member.isdir():
                continue
            require(member.isfile() and str(name) not in files and len(files) < 128,
                    'invalid or duplicate OCI member')
            total += member.size
            require(total <= LIMIT, 'OCI archive too large')
            files[str(name)] = archive.extractfile(member).read()
        require(json.loads(files['oci-layout']) == {'imageLayoutVersion': '1.0.0'}, 'invalid OCI layout')
        index = json.loads(files['index.json'])
        require(index.get('schemaVersion') == 2 and len(index.get('manifests', [])) == 1,
                'expected one native image manifest')

        def blob(desc):
            digest = desc['digest']
            require(re.fullmatch(r'sha256:[a-f0-9]{64}', digest), 'invalid OCI digest')
            content = files['blobs/sha256/' + digest[7:]]
            require(len(content) == desc['size'] and sha(content) == digest[7:], 'OCI blob mismatch')
            return content

        descriptor = index['manifests'][0]
        manifest = json.loads(blob(descriptor))
        require(manifest.get('schemaVersion') == 2, 'invalid OCI manifest')
        config = json.loads(blob(manifest['config']))
        require(config.get('architecture') == arch and config.get('os') == 'linux', 'wrong native image')
        layers = manifest['layers']
        diff_ids = config['rootfs']['diff_ids']
        require(layers and len(layers) == len(diff_ids) and all(re.fullmatch(r'sha256:[a-f0-9]{64}', x)
                for x in diff_ids), 'invalid layer inventory')
        for layer in layers:
            blob(layer)
        return {'index': 'sha256:' + sha(files['index.json']), 'manifest': descriptor['digest'],
                'config': manifest['config']['digest'], 'architecture': arch, 'diff_ids': diff_ids,
                'layers': [layer['digest'] for layer in layers]}


RPM_PROBE = r'''set -euo pipefail
export LC_ALL=C
umask 022
ulimit -f 2097152
[[ $# == 3 && $1 =~ ^(fetch|install|recover)$ && $2 =~ ^(go|native)$ && $3 =~ ^(x86_64|aarch64)$ ]]
phase=$1 role=$2 arch=$3
. /etc/os-release
[[ $ID == fedora && $VERSION_ID == 45 && $(uname -m) == "$arch" ]]
cd /probe
roots=(ca-certificates)
if [[ $role == native ]]; then
    roots+=(gcc glibc-devel glibc-static make binutils kernel-headers patch xz gnupg2 python3)
    [[ $arch != x86_64 ]] || roots+=(nasm)
fi
format='%{NAME}\t%{EPOCHNUM}\t%{VERSION}\t%{RELEASE}\t%{ARCH}\t%{SOURCERPM}\n'
inventory() { rpm -qa --qf "$format" | awk -F '\t' '$1 != "gpg-pubkey"' | sort; }
hash() { sha256sum | cut -d ' ' -f1; }
same() {
    local left right
    left=$(hash < "$1") && right=$(hash < "$2") && [[ $left =~ ^[a-f0-9]{64}$ && $left == "$right" ]]
}
source_plan() {
    awk 'NF != 2 || $1 !~ /^[A-Za-z0-9_.+~-]+-[0-9]+:[A-Za-z0-9_.+~-]+\.src$/ || $2 !~ /^[0-9]+$/ || $2 <= 0 {bad=1; next}
         {name=$1; sub(/-[0-9]+:/,"-",name); if (seen[name]++) bad=1; print name ".rpm"; bytes += $2}
         END {exit (bad || NR == 0 || bytes > 2147483648)}' "$1" | sort > planned-sources.tsv
    same planned-sources.tsv "$2"
}
source_receipt() {
    # The SRPM header ARCH is the build architecture, not DNF's logical
    # source architecture. Preserve it in the receipt, check SOURCEPACKAGE
    # on the signed header, and compare the logical source NEVRA and size.
    awk -F '\t' 'NF != 9 || $1 != $4 "-" $6 "-" $7 ".src.rpm" || $9 != "(none)" || $8 == "" {bad=1; next}
         {print $4 "-" $5 ":" $6 "-" $7 ".src " $3}
         END {exit (bad || NR == 0)}' "$1" | sort
}
keys=(--define '_keyring fs' --define '_keyringpath /probe/signing' --define '_pkgverify_level all')
if [[ $phase == fetch ]]; then
    mkdir repos signing rpms
    rpmkeys "${keys[@]}" --import /probe/key.asc
    rpmkeys "${keys[@]}" --list
    for repo in fedora updates fedora-source updates-source; do
        case "$repo" in
            fedora) path="releases/45/Everything/$arch/os/"; enabled=1;;
            updates) path="updates/45/Everything/$arch/"; enabled=1;;
            fedora-source) path='releases/45/Everything/source/tree/'; enabled=0;;
            updates-source) path='updates/45/Everything/source/tree/'; enabled=0;;
        esac
        printf '[%s]\nname=%s\nbaseurl=https://dl.fedoraproject.org/pub/fedora/linux/%s\nenabled=%s\npkg_gpgcheck=1\ngpgkey=file:///probe/key.asc\nsslverify=1\nskip_if_unavailable=0\n' \
            "$repo" "$repo" "$path" "$enabled" > "repos/$repo.repo"
    done
fi
opts=(--releasever=45 --setopt=reposdir=/probe/repos --setopt=system_cachedir=/probe/cache
      --setopt=keepcache=1 --setopt=install_weak_deps=0 --setopt=localpkg_gpgcheck=1 --setopt=best=1 --setopt=skip_unavailable=0)
check_rpms() {
    local folder=$1 out=$2 rpmfile
    shopt -s nullglob
    local -a rpms=("$folder"/*.rpm)
    ((${#rpms[@]} > 0))
    for rpmfile in "${rpms[@]}"; do
        rpmkeys "${keys[@]}" --checksig "$rpmfile" >&2
        printf '%s\t%s\t%s\t' "${rpmfile##*/}" "$(sha256sum "$rpmfile" | cut -d' ' -f1)" "$(stat -c %s "$rpmfile")"
        rpm -qp --qf "$format" "$rpmfile"
    done | sort > "$out"
}
check_source_rpms() {
    local folder=$1 out=$2 rpmfile flag
    check_rpms "$folder" "$out"
    for rpmfile in "$folder"/*.rpm; do
        flag=$(rpm -qp --qf '%{SOURCEPACKAGE}' "$rpmfile")
        [[ $flag == 1 && $rpmfile == *.src.rpm ]]
        printf '%s\t%s\n' "${rpmfile##*/}" "$flag"
    done | sort > "${out%.tsv}-type.tsv"
}
if [[ $phase == fetch ]]; then
    inventory > before.tsv
    dnf5 "${opts[@]}" --repo=fedora,updates --dump-repo-config=fedora,updates | grep -E '^(\[|baseurl|repo_gpgcheck|pkg_gpgcheck|sslverify|gpgkey)' > repo-trust.txt
    dnf5 "${opts[@]}" --repo=fedora,updates -y --setopt=destdir=/probe/rpms do --downloadonly --action=upgrade '*' --action=install "${roots[@]}"
    check_rpms rpms downloaded.tsv
    find cache -type f -name repomd.xml -exec sha256sum {} + | sort > metadata.sha256
    [[ -s metadata.sha256 ]]
    # Negative controls against the same actual vendor package.
    first=$(find rpms -maxdepth 1 -name '*.rpm' -print -quit)
    mkdir empty-keys
    if rpmkeys --define '_keyring fs' --define '_keyringpath /probe/empty-keys' --define '_pkgverify_level all' --checksig "$first"; then exit 1; fi
    cp "$first" bad.rpm
    printf '\000' | dd of=bad.rpm bs=1 count=1 conv=notrunc status=none
    if rpmkeys "${keys[@]}" --checksig bad.rpm; then exit 1; fi
    rm bad.rpm
elif [[ $phase == install ]]; then
    check_rpms rpms current.tsv
    same downloaded.tsv current.tsv
    rpmkeys --import /probe/key.asc
    dnf5 "${opts[@]}" --disable-repo='*' -y install /probe/rpms/*.rpm
    rpm -q "${roots[@]}"
    inventory > installed.tsv
    rpm -qa --qf '[%{=NAME}\t%{=ARCH}\t%{FILENAMES}\n]' | sort > files.tsv
    if [[ $role == native ]]; then
        { gcc --version; ld --version; } > versions.txt
    else
        [[ $(/sdk/go/bin/go env GOVERSION) == go1.27.5 ]]
        /sdk/go/bin/go version > versions.txt
    fi
else
    # Clean metadata cache and exact installed NEVRA requests; unavailable
    # historical packages must fail, never silently resolve to newer versions.
    mkdir recovered sources historical
    opts+=(--setopt=system_cachedir=/probe/recovery-cache)
    mapfile -t specs < <(awk -F '\t' '{print $1 "-" $2 ":" $3 "-" $4 "." $5}' installed.tsv)
    dnf5 "${opts[@]}" --repo=fedora,updates download --destdir=/probe/recovered "${specs[@]}"
    check_rpms recovered recovered.tsv
    cut -f4- recovered.tsv | sort > recovered-inventory.tsv
    same recovered-inventory.tsv installed.tsv
    awk 'NR==FNR {want[$0]=1;next} {delete want[$0]} END {for(row in want) exit 1}' downloaded.tsv recovered.tsv
    # Every installed package's exact corresponding SRPM, including noarch.
    mapfile -t sources < <(cut -f6 installed.tsv | sort -u | sed 's/\.rpm$//')
    dnf5 "${opts[@]}" --repo=fedora-source,updates-source repoquery --available --arch=src --queryformat '%{full_nevra} %{downloadsize}\n' "${sources[@]}" | sort -u > source-plan.txt
    cut -f6 installed.tsv | sort -u > expected-sources.tsv
    source_plan source-plan.txt expected-sources.tsv
    mapfile -t source_specs < <(cut -d ' ' -f1 source-plan.txt)
    dnf5 "${opts[@]}" --repo=fedora-source,updates-source download --destdir=/probe/sources --srpm "${source_specs[@]}"
    check_source_rpms sources sources.tsv
    cut -f1 sources.tsv | sort > actual-sources.tsv
    same actual-sources.tsv expected-sources.tsv
    source_receipt sources.tsv > actual-source-plan.txt
    same actual-source-plan.txt source-plan.txt
    mapfile -t historical < <(awk -F '\t' '$1 == "glibc" {print $1 "-" $2 ":" $3 "-" $4 "." $5}' before.tsv)
    ((${#historical[@]} == 1))
    dnf5 "${opts[@]}" --repo=fedora download --destdir=/probe/historical "${historical[@]}"
    check_rpms historical historical.tsv
    cut -f4- historical.tsv > historical-inventory.tsv
    awk -F '\t' '$1 == "glibc"' before.tsv > expected-historical.tsv
    same historical-inventory.tsv expected-historical.tsv
    historical_source=$(awk -F '\t' '$1 == "glibc" {print $6}' before.tsv)
    mkdir historical-source
    dnf5 "${opts[@]}" --repo=fedora-source download --destdir=/probe/historical-source --srpm "${historical_source%.rpm}"
    check_source_rpms historical-source historical-source.tsv
    [[ $(cut -f1 historical-source.tsv) == "$historical_source" ]]
    find recovery-cache -type f -name repomd.xml -exec sha256sum {} + | sort > recovery-metadata.sha256
    [[ -s recovery-metadata.sha256 ]]
    # Record source payload identity, not just package names or a changelog.
    if [[ $role == native ]]; then
        for component in glibc binutils; do
            mapfile -t selected < <(awk -F '\t' -v name="$component" '$4 == name {print $1}' sources.tsv)
            ((${#selected[@]} == 1))
            rpm -qp --qf '[%{FILENAMES}\t%{FILESIZES}\t%{FILEDIGESTS}\n]' "sources/${selected[0]}" > "$component-source-files.tsv"
            rpm2archive --nocompression "sources/${selected[0]}" > "$component-source.tar"
        done
    fi
fi
'''


def spec_sections(lines):
    # Retain exact vendor recipe lines, not expanded or executed macros.
    start = [i for i, line in enumerate(lines) if re.match(r'^%prep(?:\s|$)', line)]
    build = [i for i, line in enumerate(lines) if re.match(r'^%build(?:\s|$)', line)]
    end = [i for i, line in enumerate(lines) if re.match(r'^%install(?:\s|$)', line)]
    require(len(start) == len(build) == 1 and start[0] < build[0], 'ambiguous spec sections')
    stop = next((i for i in end if i > build[0]), len(lines))
    return [{'line': i + 1, 'text': lines[i]} for i in range(start[0], stop)]


BINUTILS_PIN = 'bb8fcd4bb9ffcdcabf1ff292cd5c6824b87b89d9e7eb60829aa32b2b49ae3677'
BINUTILS_REPLAY = r'''set -euo pipefail
export LC_ALL=C
umask 022
cd /probe
. /etc/os-release
[[ $ID == fedora && $VERSION_ID == 45 ]]
mkdir repos signing sources
keys=(--define '_keyring fs' --define '_keyringpath /probe/signing' --define '_pkgverify_level all')
rpmkeys "${keys[@]}" --import /probe/key.asc
for repo in fedora-source updates-source; do
    case "$repo" in
        fedora-source) path='releases/45/Everything/source/tree/' ;;
        updates-source) path='updates/45/Everything/source/tree/' ;;
    esac
    printf '[%s]\nname=%s\nbaseurl=https://dl.fedoraproject.org/pub/fedora/linux/%s\nenabled=1\npkg_gpgcheck=1\ngpgkey=file:///probe/key.asc\nsslverify=1\nskip_if_unavailable=0\n' \
        "$repo" "$repo" "$path" > "repos/$repo.repo"
done
opts=(--releasever=45 --setopt=reposdir=/probe/repos --setopt=system_cachedir=/probe/cache
      --setopt=keepcache=1 --setopt=skip_unavailable=0)
dnf5 "${opts[@]}" --repo=fedora-source,updates-source repoquery --available --arch=src --queryformat '%{full_nevra} %{downloadsize}\n' binutils | sort -u > available.txt
[[ -s available.txt ]]
dnf5 "${opts[@]}" --repo=fedora-source,updates-source download --destdir=/probe/sources --srpm binutils-0:2.47-1.fc45.src
shopt -s nullglob
packages=(sources/*.rpm)
[[ ${#packages[@]} == 1 && ${packages[0]} == sources/binutils-2.47-1.fc45.src.rpm ]]
printf '%s  %s\n' "$1" "${packages[0]}" | sha256sum -c -
rpmkeys "${keys[@]}" --checksig "${packages[0]}"
[[ $(rpm -qp --qf '%{SOURCEPACKAGE} %{NAME} %{EPOCHNUM} %{VERSION} %{RELEASE}' "${packages[0]}") == '1 binutils 0 2.47 1.fc45' ]]
rpm -qp --qf '[%{FILENAMES}\t%{FILESIZES}\t%{FILEDIGESTS}\n]' "${packages[0]}" > source-files.tsv
rpm2archive --nocompression "${packages[0]}" > source.tar
'''


GLIBC_PIN = '48f85abda7b9cb5cae06a433ec3f31aa94831de5726d05792233d7bbb3eed4d5'
REVIEW_SOURCE_PINS = {'glibc': GLIBC_PIN, 'binutils': BINUTILS_PIN}
REVIEW_FILES = {
    'glibc': ('sysdeps/x86_64/nptl/tls.h', 'sysdeps/aarch64/nptl/tls.h',
              'sysdeps/generic/stackguard-macros.h', 'elf/ldd.bash.in', 'elf/dl-load.c',
              'elf/dl-map-segments.h', 'nptl/allocatestack.c', 'nptl/nptl-stack.c',
              'nptl/pthread_create.c', 'malloc/arena.c', 'malloc/malloc.c', 'SECURITY.md'),
    'binutils': ('bfd/cache.c', 'bfd/libbfd.c', 'bfd/elf64-x86-64.c', 'bfd/elf-eh-frame.c',
                 'ld/ldelf.c', 'bfd/elf.c', 'bfd/merge.c', 'bfd/elf-strtab.c',
                 'bfd/elflink.c', 'bfd/elfxx-x86.c'),
}

def replay_binutils(arch, image_id, key, work, evidence, component='binutils', review=False):
    require(component in REVIEW_SOURCE_PINS, 'unexpected source review component')
    root = work / (component + '-replay')
    root.mkdir()
    shutil.copyfile(key, root / 'key.asc')
    cidfile = work / (component + '-replay.cid')
    script = BINUTILS_REPLAY if component == 'binutils' else BINUTILS_REPLAY.replace('binutils', 'glibc').replace('2.47-1.fc45', '2.44-3.fc45').replace('2.47 1.fc45', '2.44 3.fc45')
    try:
        run(['docker', 'run', '--rm', '-i', '--cidfile', str(cidfile), '--pull=never',
             '--platform=linux/' + arch, '--security-opt=no-new-privileges', '--entrypoint=/bin/bash',
             '--network=bridge', '--mount', f'type=bind,src={root},dst=/probe', image_id,
             '-s', '--', REVIEW_SOURCE_PINS[component]], timeout=480, data=script.encode())
        available = (root / 'available.txt').read_text().splitlines()
        require(available and all(re.fullmatch(component + r'-[0-9]+:[A-Za-z0-9_.+~-]+\.src [1-9][0-9]*', row)
                                  for row in available), 'invalid available source inventory')
        (evidence / 'available.txt').write_text('\n'.join(available) + '\n')
        files = root / 'source-files.tsv'
        require(files.stat().st_size <= 2**20, 'oversize source inventory')
        shutil.copyfile(files, evidence / 'source-files.tsv')
        try:
            details = source_payload_evidence(root / 'source.tar', component, review=review)
        except (ValueError, OSError, tarfile.TarError) as exc:
            # Report a fixed diagnostic reason without raw third-party data.
            (evidence / 'source-failure.txt').write_text((str(exc) if type(exc) is ValueError else type(exc).__name__) + '\n')
            raise
        (evidence / 'source-evidence.json').write_text(json.dumps({**details, 'srpm_sha256': REVIEW_SOURCE_PINS[component],
            'architecture': arch, 'admission': 'not_qualified'}, indent=2) + '\n')
    finally:
        if cidfile.is_file():
            cid = cidfile.read_text().strip()
            require(re.fullmatch(r'[a-f0-9]{64}', cid), 'invalid owned container ID')
            subprocess.run(['docker', 'rm', '-f', cid], stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=30)
        # Match the full probe's cleanup: only the owned temporary root,
        # never follow symlinks or change the runner's broader filesystem.
        run(['sudo', 'chown', '-hR', str(work.stat().st_uid), str(root)])


# Signed RPM identities retained from the exact earlier native closure.
REVIEW_BINARY_PINS = {'amd64': {'binutils': ['binutils-2.47-1.fc45.x86_64.rpm',
                        '9a3060e6686dd00a239a86e95140816968fa68a782cb385613dea620676c1dfb',
                        6545927,
                        'binutils-2.47-1.fc45.src.rpm'],
           'glibc': ['glibc-2.44-3.fc45.x86_64.rpm',
                     '3697d887f28f2b33099ca22b59191d9e6f630cc0fc8e784be7d68f9493e02162',
                     2593026,
                     'glibc-2.44-3.fc45.src.rpm'],
           'glibc-common': ['glibc-common-2.44-3.fc45.x86_64.rpm',
                            'f3d37a4c3ca3f85fd474765b2e175222e03115f99fc8dbc44a542546756903f0',
                            430544,
                            'glibc-2.44-3.fc45.src.rpm'],
           'glibc-devel': ['glibc-devel-2.44-3.fc45.x86_64.rpm',
                           'e716f8dbce9027cfca2ba49b84554d675a1b55c3415911333ef5f8a7f4544476',
                           680565,
                           'glibc-2.44-3.fc45.src.rpm'],
           'glibc-minimal-langpack': ['glibc-minimal-langpack-2.44-3.fc45.x86_64.rpm',
                                      '0a3ab10125341e5cf192c24397bdbe1954d32b656da06d302f4b14a014022030',
                                      131261,
                                      'glibc-2.44-3.fc45.src.rpm'],
           'glibc-static': ['glibc-static-2.44-3.fc45.x86_64.rpm',
                            '441078d96328c10ccbb3e6aa23a5d39eeb8b594d058fcdc6b347f9c777f3b67a',
                            7363276,
                            'glibc-2.44-3.fc45.src.rpm']},
 'arm64': {'binutils': ['binutils-2.47-1.fc45.aarch64.rpm',
                        'd9b83923ee78bc1f096aa1d97ba4b9ad23631e8312a4d1a945dc5321865d1419',
                        6818470,
                        'binutils-2.47-1.fc45.src.rpm'],
           'glibc': ['glibc-2.44-3.fc45.aarch64.rpm',
                     'a821c7ee6ca5f0f1a97d049a1e39fdc2342a5bb84bfbc2f3c157c8ad39f06356',
                     2152559,
                     'glibc-2.44-3.fc45.src.rpm'],
           'glibc-common': ['glibc-common-2.44-3.fc45.aarch64.rpm',
                            'e6bb628a13cf933e5cbaa642e2d722d55786b86bca4dfd41c70e04fc23e3bfaa',
                            415218,
                            'glibc-2.44-3.fc45.src.rpm'],
           'glibc-devel': ['glibc-devel-2.44-3.fc45.aarch64.rpm',
                           '08e5fcbfcdd603adfe6c48394bc595e5f82339bedfc0268d93f6fb124f734d3c',
                           673372,
                           'glibc-2.44-3.fc45.src.rpm'],
           'glibc-minimal-langpack': ['glibc-minimal-langpack-2.44-3.fc45.aarch64.rpm',
                                      '9bf921d9f5c2d3c0b43cdcc1b439775f3e30b072fdf5aff638591b5e5cb13e43',
                                      131229,
                                      'glibc-2.44-3.fc45.src.rpm'],
           'glibc-static': ['glibc-static-2.44-3.fc45.aarch64.rpm',
                            '44e527e8e44df99e7b977ec95d61a96de2dfc4c83aa5e4cd2c36735a028175ae',
                            6683449,
                            'glibc-2.44-3.fc45.src.rpm']}}

REVIEW_BINARY_SCRIPT = r'''set -euo pipefail
export LC_ALL=C
umask 022
cd /probe
. /etc/os-release
[[ $ID == fedora && $VERSION_ID == 45 ]]
mkdir repos signing packages
keys=(--define '_keyring fs' --define '_keyringpath /probe/signing' --define '_pkgverify_level all')
rpmkeys "${keys[@]}" --import /probe/key.asc
for repo in fedora updates; do
    case "$repo" in
        fedora) path="releases/45/Everything/$1/os/" ;;
        updates) path="updates/45/Everything/$1/" ;;
    esac
    printf '[%s]\nname=%s\nbaseurl=https://dl.fedoraproject.org/pub/fedora/linux/%s\nenabled=1\npkg_gpgcheck=1\ngpgkey=file:///probe/key.asc\nsslverify=1\nskip_if_unavailable=0\n'         "$repo" "$repo" "$path" > "repos/$repo.repo"
done
shift
opts=(--releasever=45 --setopt=reposdir=/probe/repos --setopt=system_cachedir=/probe/cache
      --setopt=keepcache=1 --setopt=skip_unavailable=0)
dnf5 "${opts[@]}" --repo=fedora,updates download --destdir=/probe/packages "$@"
'''


def binary_review(arch, image_id, key, work, evidence):
    root = work / 'binary-review'
    root.mkdir()
    shutil.copyfile(key, root / 'key.asc')
    pins = REVIEW_BINARY_PINS[arch]
    machine = PINS[arch][0]
    specs = [name + '-0:' + row[0][len(name)+1:-4] for name, row in pins.items()]
    # Download the exact RPMs; no package script or affected linker executes.
    # Bind the scripts/triggers and ELF bytes to both vendor signatures and
    # the previously observed exact installed package identities.
    script = REVIEW_BINARY_SCRIPT + r'''
for file in packages/*.rpm; do
    rpmkeys "${keys[@]}" --checksig "$file"
    rpm -qp --qf '%{NAME}\t%{SOURCERPM}\t%{ARCH}\n' "$file" > "$file.identity"
    { rpm -qp --scripts "$file"; rpm -qp --triggers "$file"; rpm -qp --filetriggers "$file"; } > "$file.scripts"
    if [[ $(rpm -qp --qf '%{NAME}' "$file") == binutils ]]; then
        rpm2archive --nocompression "$file" > binutils.tar
    fi
done
'''
    cidfile = work / 'binary-review.cid'
    try:
        run(['docker', 'run', '--rm', '-i', '--cidfile', str(cidfile), '--pull=never',
             '--platform=linux/' + arch, '--security-opt=no-new-privileges', '--entrypoint=/bin/bash',
             '--network=bridge', '--mount', f'type=bind,src={root},dst=/probe', image_id,
             '-s', '--', machine, *specs], timeout=480, data=script.encode())
        packages = root / 'packages'
        require({p.name for p in packages.glob('*.rpm')} == {r[0] for r in pins.values()}, 'unexpected review RPM set')
        records = {}
        for name, (filename, expected, size, source) in pins.items():
            path = packages / filename
            require(path.stat().st_size == size and file_hash(path) == expected, 'review RPM differs from prior closure')
            require((packages / (filename + '.identity')).read_text().strip().split('\t') ==
                    [name, source, machine], 'review RPM source or architecture mismatch')
            scripts = (packages / (filename + '.scripts')).read_bytes()
            require(len(scripts) <= 1024**2, 'oversize vendor script evidence')
            records[name] = {'rpm_sha256': expected, 'source': source, 'script_sha256': sha(scripts),
                             'script_bytes': len(scripts), 'loader_references': [
                                 {'line': i, 'text': line} for i, line in enumerate(scripts.decode('utf-8').splitlines(), 1)
                                 if re.search(r'\bldd\b|LD_TRACE_LOADED_OBJECTS|ld-linux|ldconfig', line)]}
        # Inspect actual signed linker and library metadata without executing
        # them. Missing stripped symbols do not establish affected-code absence.
        targets = {'usr/bin/ld.bfd', 'usr/bin/as', 'usr/lib64/libbfd-2.47.20260726.so',
                   'usr/lib64/libopcodes-2.47.20260726.so'}
        functions = {'cache_bwrite', 'bfd_putl64', 'elf_x86_64_relocate_section', '_bfd_elf_write_section_eh_frame',
                     'elf_orphan_compatible', 'bfd_elf_set_group_contents', '_bfd_write_merged_section',
                     '_bfd_elf_strtab_delref', '_bfd_elf_eh_frame_section_offset', 'elf_link_add_object_symbols',
                     'elf_x86_64_common_section_index', 'elf_x86_allocate_dynrelocs'}
        found = {}
        with tarfile.open(root / 'binutils.tar', 'r:*') as archive:
            for member in archive:
                path = PurePosixPath(member.name)
                name = str(path)
                if name not in targets:
                    continue
                require(member.isfile() and name not in found and 64 <= member.size <= 64 * 2**20,
                        'invalid linker evidence member')
                binary = work / ('elf-' + path.name)
                with binary.open('xb') as output:
                    shutil.copyfileobj(archive.extractfile(member), output)
                binary.chmod(0o400)
                elf = run(['readelf', '-W', '-h', '-d', '-s', str(binary)], capture=True).decode('utf-8')
                found[name] = {'sha256': file_hash(binary), 'machine': [l.strip() for l in elf.splitlines() if 'Machine:' in l],
                               'dynamic_dependencies': [l.strip() for l in elf.splitlines() if '(NEEDED)' in l],
                               'visible_symbols': sorted({line.split()[-1].split('@')[0] for line in elf.splitlines()
                                                           if line.split() and line.split()[-1].split('@')[0] in functions})}
        require(set(found) == targets, 'incomplete signed linker file inventory')
        (evidence / 'binary-review.json').write_text(json.dumps({'architecture': arch, 'packages': records,
              'binutils_files': found, 'execution': 'not_run', 'admission': 'not_qualified'}, indent=2) + '\n')
    finally:
        if cidfile.is_file():
            cid = cidfile.read_text().strip()
            require(re.fullmatch(r'[a-f0-9]{64}', cid), 'invalid owned container ID')
            subprocess.run(['docker', 'rm', '-f', cid], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
        run(['sudo', 'chown', '-hR', str(work.stat().st_uid), str(root)])


def source_payload_evidence(path, component, *, review=False):
    wanted = {'glibc': ('localedata/charmaps/CP1255', 'localedata/charmaps/CP1258'),
              'binutils': ('bfd/cache.c', 'ld/ldelf.c', 'bfd/elf-eh-frame.c')}[component]
    if review:
        wanted = REVIEW_FILES[component]
    result = {'component': component, 'payloads': [], 'source_files': {}, 'patch_references': []}
    # Different source archives in one SRPM can contain the same logical
    # filename (for example the separate gold and BFD trees). Collect
    # candidates by archive, without silently deciding which was built.
    candidates = {target: [] for target in wanted}
    if component == 'binutils':
        result['source_candidates'] = candidates
        result['selection'] = 'unresolved'
    # The input is an archive converted from a verified vendor SRPM. Never
    # unpack a path or run a spec/script; inspect bounded regular-file data.
    with tarfile.open(path, 'r:*') as archive:
        total, seen = 0, set()
        for member in archive:
            name = PurePosixPath(member.name)
            require(not name.is_absolute() and '..' not in name.parts, 'unsafe source payload member')
            if member.isdir():
                continue
            require(member.isfile() and str(name) not in seen and len(seen) < 4096, 'invalid source payload member')
            seen.add(str(name))
            total += member.size
            require(total <= LIMIT, 'oversize source payload')
            data = archive.extractfile(member).read()
            result['payloads'].append({'name': str(name), 'sha256': sha(data), 'size': len(data)})
            if (component == 'binutils' or review) and name.name.endswith('.spec'):
                require('spec' not in result and 0 < len(data) <= 1024**2, 'invalid or ambiguous source spec')
                lines = data.decode('utf-8').splitlines()
                # Preserve the declarations and relevant section boundaries
                # for subsequent review; do not evaluate RPM macros here.
                directives = re.compile(
                    r'^\s*(?:Source[0-9]*:|Patch[0-9]*:|%(?:prep|setup|autosetup|autopatch|'
                    r'patch[0-9]*|build|if(?:arch|narch|os|nos)?|elif(?:arch|narch|os|nos)?|'
                    r'else|endif|global|define|bcond(?:_with|_without)?)(?:\s|$))', re.I)
                result['spec'] = {
                    'name': str(name), 'sha256': sha(data),
                    'directives': [{'line': number, 'text': line} for number, line in enumerate(lines, 1)
                                   if directives.match(line)],
                    'prep_and_build': spec_sections(lines)
                }
            if name.name.endswith(('.patch', '.diff')):
                for target in wanted:
                    if target.encode() in data:
                        result['patch_references'].append({'patch': str(name), 'file': target})
            if not name.name.endswith(('.tar.xz', '.tar.gz', '.tar.bz2', '.tar')):
                continue
            # Stream nested source archives. Only the listed files are read
            # into memory; record their hashes and the charmap directive.
            with tarfile.open(fileobj=io.BytesIO(data), mode='r|*') as source:
                expanded, count, archive_seen = 0, 0, set()
                for item in source:
                    expanded += item.size
                    count += 1
                    require(expanded <= 2 * 1024**3 and count <= 200000, 'oversize nested source archive')
                    parts = PurePosixPath(item.name).parts
                    for target in wanted:
                        if '/'.join(parts[-len(target.split('/')):]) != target:
                            continue
                        require(not PurePosixPath(item.name).is_absolute() and '..' not in parts
                                and item.isfile() and 0 < item.size <= 8 * 2**20
                                and target not in archive_seen, 'invalid or ambiguous source file within archive')
                        archive_seen.add(target)
                        if component != 'binutils':
                            require(target not in result['source_files'], 'ambiguous selected source file across archives')
                        raw = source.extractfile(item).read()
                        record = {'archive': str(name), 'path': item.name, 'sha256': sha(raw)}
                        if component == 'glibc' and not review:
                            record['mb_cur_max'] = re.findall(rb'^\s*<mb_cur_max>\s+([0-9]+)', raw, re.M)
                            record['mb_cur_max'] = [int(x) for x in record['mb_cur_max']]
                        if component == 'binutils':
                            candidates[target].append(record)
                        else:
                            result['source_files'][target] = record
    if component == 'binutils':
        require('spec' in result and all(candidates.values()), 'source spec or candidate files missing')
    else:
        require(set(result['source_files']) == set(wanted), 'selected source files missing')
    if review:
        require('spec' in result, 'missing source review spec')
        result['preparation'] = 'unexpanded-vendor-recipe; applied patch proof not established'
    return result


SCANNER_PINS = {
    'grype': ('0.122.1', {'amd64': 'f1ba7e2917ee1395618de20a98da0aa7c0fb1788927797651047c50502a37538',
                         'arm64': '819e5be3d9516432fedb7b6b56df7306c3a16607606dfc05826eefbb00e471da'}),
    'syft': ('1.57.2', {'amd64': 'ad92bd3ec1b94a3df01d4d0aec199afa9c42b72e86da436ff5f837914d32706b',
                        'arm64': '8efe605309c98798e1ee0cffdcf8c05ca26819b4cd44c0b03650f1e963e9bdb6'}),
}
CONTROL_CVE = 'CVE-2026-107929'  # FEDORA-2026-37b304a832, curl 8.21.0-13.fc45


def check_sbom(doc, inventory):
    distro = doc['distro']
    require(distro['id'] == 'fedora' and distro['versionID'] == '45', 'unsupported SBOM distro')
    expected = sorted(tuple(row.split('\t')) for row in inventory.splitlines())
    actual = []
    for pkg in doc['artifacts']:
        if pkg['type'] != 'rpm' or pkg['name'] == 'gpg-pubkey':
            continue
        m = pkg['metadata']
        require(pkg['metadataType'] == 'rpm-db-entry' and pkg['name'] == m['name'], 'unexpected RPM cataloger')
        actual.append((m['name'], str(m['epoch'] or 0), m['version'], m['release'], m['architecture'], m['sourceRpm']))
    require(expected and sorted(actual) == expected, 'incomplete or contradictory RPM SBOM')


def check_db(status, now):
    require(status['valid'] is True and status['schemaVersion'].startswith('v6.'), 'invalid scanner database')
    age = now - datetime.datetime.fromisoformat(status['built'].replace('Z', '+00:00'))
    require(datetime.timedelta(0) <= age <= datetime.timedelta(hours=72), 'stale or future scanner database')


def curl_control(doc):
    require(not doc.get('ignoredMatches'), 'scanner ignored findings')
    return any(m['artifact']['name'] in ('curl', 'libcurl') and
               any(v['id'] == CONTROL_CVE for v in [m['vulnerability'], *m.get('relatedVulnerabilities', [])])
               for m in doc['matches'])


class Scanner:
    def __init__(self, arch, work, evidence):
        self.work = work
        allowed = {'PATH', 'HOME', 'LANG', 'LC_ALL', 'TMPDIR', 'SSL_CERT_FILE', 'SSL_CERT_DIR',
                   'HTTP_PROXY', 'HTTPS_PROXY', 'NO_PROXY', 'http_proxy', 'https_proxy', 'no_proxy',
                   'DOCKER_HOST', 'DOCKER_CONTEXT', 'DOCKER_CONFIG', 'DOCKER_TLS_VERIFY', 'DOCKER_CERT_PATH'}
        self.env = {k: v for k, v in os.environ.items() if k in allowed}
        self.env.update(GRYPE_DB_CACHE_DIR=str(work / 'db'), GRYPE_DB_VALIDATE_AGE='true',
                        GRYPE_DB_VALIDATE_BY_HASH_ON_START='true', GRYPE_DB_MAX_ALLOWED_BUILT_AGE='72h',
                        GRYPE_CHECK_FOR_APP_UPDATE='false', SYFT_CHECK_FOR_APP_UPDATE='false')
        self.config = work / 'scanner-config.json'
        self.config.write_text('{}\n')
        for name, (version, pins) in SCANNER_PINS.items():
            asset = f'{name}_{version}_linux_{arch}.tar.gz'
            archive = work / asset
            fetch(f'https://github.com/anchore/{name}/releases/download/v{version}/{asset}', archive, 128 * 2**20)
            require(file_hash(archive) == pins[arch], 'scanner archive checksum mismatch')
            with tarfile.open(archive, 'r:gz') as package:
                members = [m for m in package.getmembers() if m.name == name]
                require(len(members) == 1 and members[0].isfile() and 0 < members[0].size <= 256 * 2**20,
                        'invalid scanner executable member')
                binary = work / name
                with binary.open('xb') as output:
                    shutil.copyfileobj(package.extractfile(members[0]), output)
                binary.chmod(0o700)
            version_doc = self.report(name, ['version', '-o', 'json'], evidence / (name + '-version.json'))
            require(version_doc['version'] == version, 'scanner executable version mismatch')
        self.report('grype', ['db', 'update'], None, timeout=600)
        self.env['GRYPE_DB_AUTO_UPDATE'] = 'false'
        self.status = self.report('grype', ['db', 'status', '-o', 'json'], evidence / 'grype-db.json')
        check_db(self.status, datetime.datetime.now(datetime.timezone.utc))
        self.db = Path(self.status['path']).resolve()
        require(self.db.is_relative_to(work / 'db') and self.db.is_file(), 'unexpected database path')
        self.digest = file_hash(self.db)
        self.report('grype', ['db', 'providers', '-o', 'json'], evidence / 'grype-providers.json')
        (evidence / 'grype-db.sha256').write_text(self.digest + '\n')

    def report(self, name, args, output, timeout=300):
        data = run([str(self.work / name), '--config', str(self.config), *args],
                   capture=True, env=self.env, timeout=timeout)
        if output is None:
            return None
        require(0 < len(data) <= 64 * 2**20, 'oversize or empty scanner report')
        doc = json.loads(data)
        # Raw public diagnostic reports may contain tool configuration, but
        # must not include credential-bearing settings. No registry is used.
        def inspect(value):
            if isinstance(value, dict):
                for key, item in value.items():
                    require(key.lower() not in ('auth', 'authorization', 'username', 'password', 'token',
                                               'credentials', 'secret') or not item, 'credential-bearing scanner report')
                    inspect(item)
            elif isinstance(value, list):
                for item in value:
                    inspect(item)
        if isinstance(doc, dict):
            inspect(doc.get('descriptor', {}).get('configuration', {}))
        output.write_bytes(data)
        return doc

    def scan(self, image, inventory, target):
        control_rows = [line.split('\t') for line in inventory.splitlines() if line.startswith(('curl\t', 'libcurl\t'))]
        expected = '6.fc45' if target.name == 'baseline' else '13.fc45'
        require(len(control_rows) == 2 and all(row[1:4] == ['0', '8.21.0', expected] for row in control_rows),
                'known vulnerable/fixed curl control input changed')
        sbom_path = target / 'syft.json'
        doc = self.report('syft', ['scan', 'docker:' + image, '-o', 'syft-json'], sbom_path)
        check_sbom(doc, inventory)
        require(doc['descriptor']['version'] == SCANNER_PINS['syft'][0] and
                doc['source']['type'] == 'image' and doc['source']['metadata']['imageID'] == image,
                'SBOM source or version mismatch')
        result = self.report('grype', ['sbom:' + str(sbom_path), '-o', 'json'], target / 'grype.json')
        require(file_hash(self.db) == self.digest, 'scanner database changed during experiment')
        return curl_control(result)


def probe(arch, evidence, *, binutils_only=False, review_only=False):
    machine, pin, go_pin = PINS[arch]
    require(platform.machine() == machine, 'non-native runner')
    evidence.mkdir()
    start = time.monotonic()
    with tempfile.TemporaryDirectory(prefix='fedora-probe-') as name:
        work = Path(name)
        gnupg = work / 'gnupg'
        gnupg.mkdir(mode=0o700)
        fetch('https://fedoraproject.org/fedora.pgp', work / 'keys', 2**20)
        run(['gpg', '--batch', '--homedir', str(gnupg), '--import', str(work / 'keys')])
        key = work / 'key.asc'
        key.write_bytes(run(['gpg', '--batch', '--homedir', str(gnupg), '--armor', '--export', KEY], capture=True))
        ring = work / 'release.gpg'
        ring.write_bytes(run(['gpg', '--batch', '--homedir', str(gnupg), '--export', KEY], capture=True))
        require(key.stat().st_size > 0 and ring.stat().st_size > 0, 'missing pinned release key')
        prefix = RELEASE + machine + '/images/'
        checksum = f'Fedora-Container-45-1.4-{machine}-CHECKSUM'
        image = f'Fedora-Container-Base-Generic-Minimal-45-1.4.{machine}.oci.tar.xz'
        fetch(prefix + checksum, work / checksum, 2**20)
        status = run(['gpgv', '--keyring', str(ring), '--status-fd', '1', '--output', str(work / 'verified'),
                      str(work / checksum)], capture=True)
        require(any(line.startswith(b'[GNUPG:] VALIDSIG ') and KEY.encode() in line.split()
                    for line in status.splitlines()), 'signature does not match pinned key')
        signed_checksum((work / 'verified').read_bytes(), image, pin)
        fetch(prefix + image, work / image, 128 * 2**20)
        require(file_hash(work / image) == pin, 'signed image checksum mismatch')
        with lzma.open(work / image) as source, (work / 'image.tar').open('wb') as output:
            total = 0
            while chunk := source.read(1024 * 1024):
                total += len(chunk)
                require(total <= LIMIT, 'OCI transport archive too large')
                output.write(chunk)
        ident = archive_identity(work / 'image.tar', arch)
        if not (binutils_only or review_only):
            fetch(prefix + image, work / 'refetch.tar.xz', 128 * 2**20)
            require(file_hash(work / 'refetch.tar.xz') == pin, 'historical image refetch mismatch')
        (evidence / 'base.json').write_text(json.dumps({**ident, 'archive': image, 'archive_sha256': pin,
            'key_fingerprint': KEY, 'signed_checksum_sha256': file_hash(work / checksum),
            'historical_refetch': not (binutils_only or review_only), 'bytes': (work / image).stat().st_size}, indent=2) + '\n')
        run(['bash', 'tools/install-skopeo.sh'], timeout=300)
        # Skopeo's Docker daemon transport uses the exact verified config and
        # uncompressed layer identities; no registry retrieval is involved.
        tag = 'podcairn-fedora-probe:' + work.name.rsplit('-', 1)[-1].lower()
        require(subprocess.run(['docker', 'image', 'inspect', tag], stdout=subprocess.DEVNULL,
                               stderr=subprocess.DEVNULL).returncode != 0, 'temporary tag exists')
        try:
            run(['skopeo', 'copy', 'oci-archive:' + str(work / 'image.tar'), 'docker-daemon:' + tag], timeout=240)
            local = json.loads(run(['docker', 'image', 'inspect', tag], capture=True))[0]
            require(local['Id'] == ident['config'] and local['Os'] == 'linux' and local['Architecture'] == arch
                    and local['RootFS']['Layers'] == ident['diff_ids'], 'local image identity mismatch')
            if review_only:
                failures = []
                for component in REVIEW_SOURCE_PINS:
                    target = evidence / component
                    target.mkdir()
                    try:
                        replay_binutils(arch, ident['config'], key, work, target, component=component, review=True)
                    except (ValueError, OSError, subprocess.SubprocessError, tarfile.TarError) as exc:
                        failures.append(component + ': ' + type(exc).__name__)
                try:
                    binary_review(arch, ident['config'], key, work, evidence)
                except (ValueError, OSError, subprocess.SubprocessError, tarfile.TarError) as exc:
                    failures.append('binary-review: ' + type(exc).__name__)
                (evidence / 'review-status.json').write_text(json.dumps({'failures': failures, 'admission': 'not_qualified'}, indent=2) + '\n')
                require(not failures, 'incomplete targeted source review')
                return
            if binutils_only:
                replay_binutils(arch, ident['config'], key, work, evidence)
                return
            fetch(f'https://go.dev/dl/go1.27.5.linux-{arch}.tar.gz', work / 'go.tar.gz', 128 * 2**20)
            require(file_hash(work / 'go.tar.gz') == go_pin, 'Go SDK checksum mismatch')
            sdk = work / 'sdk'
            sdk.mkdir()
            run(['tar', '-xzf', str(work / 'go.tar.gz'), '-C', str(sdk)])
            failures = []
            scanner = None
            try:
                scanner = Scanner(arch, work, evidence)
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired, ValueError, OSError, KeyError) as exc:
                failures.append('scanner/setup: ' + type(exc).__name__)
                (evidence / 'scanner-failure.txt').write_text((str(exc) if type(exc) is ValueError else type(exc).__name__) + '\n')
            for role in ('native', 'go'):
                root = work / role
                root.mkdir()
                shutil.copyfile(key, root / 'key.asc')
                target = evidence / role
                target.mkdir()
                try:
                    for phase in ('fetch', 'install', 'recover'):
                        mark = time.monotonic()
                        cidfile = work / (role + '-' + phase + '.cid')
                        image_id = None
                        try:
                            auto_rm = [] if phase == 'install' and scanner else ['--rm']
                            run(['docker', 'run', *auto_rm, '-i', '--cidfile', str(cidfile), '--pull=never', '--platform=linux/' + arch,
                             '--security-opt=no-new-privileges', '--entrypoint=/bin/bash', '--network=' + ('none' if phase == 'install' else 'bridge'),
                             '--mount', f'type=bind,src={root},dst=/probe', '--mount', f'type=bind,src={sdk},dst=/sdk,readonly',
                             ident['config'], '-s', '--', phase, role, machine],
                                timeout=1200, data=RPM_PROBE.encode())
                            (target / (phase + '-seconds.txt')).write_text(f'{time.monotonic()-mark:.2f}\n')
                            if phase == 'recover' and role == 'native':
                                for component in ('glibc', 'binutils'):
                                    try:
                                        details = source_payload_evidence(root / (component + '-source.tar'), component)
                                        (target / (component + '-source-evidence.json')).write_text(json.dumps(details, indent=2) + '\n')
                                    except (ValueError, OSError, tarfile.TarError) as exc:
                                        failures.append(component + '/source-evidence: ' + type(exc).__name__)
                                        # Only emit fixed, program-generated validation reasons.
                                        allowed = {'unsafe source payload member', 'invalid source payload member',
                                                   'oversize source payload', 'invalid or ambiguous source spec',
                                                   'oversize nested source archive',
                                                   'invalid or ambiguous source file within archive',
                                                   'ambiguous selected source file across archives',
                                                   'source spec or candidate files missing', 'selected source files missing'}
                                        reason = str(exc) if type(exc) is ValueError and str(exc) in allowed else type(exc).__name__
                                        (target / (component + '-source-failure.txt')).write_text(reason + '\n')
                            if phase == 'install' and scanner:
                                try:
                                    cid = cidfile.read_text().strip()
                                    require(re.fullmatch(r'[a-f0-9]{64}', cid), 'invalid installed container ID')
                                    image_id = run(['docker', 'commit', cid], capture=True, timeout=120).decode().strip()
                                    require(re.fullmatch(r'sha256:[a-f0-9]{64}', image_id), 'invalid experimental image ID')
                                    (target / 'scanner-image.txt').write_text(image_id + '\n')
                                    require(not scanner.scan(image_id, (root / 'installed.tsv').read_text(), target),
                                            'known fixed curl advisory still matches')
                                    if role == 'native':
                                        baseline = evidence / 'baseline'
                                        baseline.mkdir()
                                        require(scanner.scan(ident['config'], (root / 'before.tsv').read_text(), baseline),
                                                'known vulnerable Fedora baseline was not detected')
                                    (target / 'scanner-control.txt').write_text('known fixed curl control passed\n')
                                except (subprocess.CalledProcessError, subprocess.TimeoutExpired, ValueError, OSError, KeyError) as exc:
                                    failures.append(role + '/scanner: ' + type(exc).__name__)
                                    (target / 'scanner-failure.txt').write_text((str(exc) if type(exc) is ValueError else type(exc).__name__) + '\n')
                        finally:
                            if cidfile.is_file():
                                cid = cidfile.read_text().strip()
                                require(re.fullmatch(r'[a-f0-9]{64}', cid), 'invalid owned container ID')
                                subprocess.run(['docker', 'rm', '-f', cid], stdout=subprocess.DEVNULL,
                                               stderr=subprocess.DEVNULL, timeout=30)
                            if image_id and re.fullmatch(r'sha256:[a-f0-9]{64}', image_id):
                                run(['docker', 'image', 'rm', image_id], timeout=120)
                except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
                    failure = f'{role}/{phase}: {type(exc).__name__}'
                    failures.append(failure)
                    (target / 'failure.txt').write_text(failure + '\n')
                    print(failure, file=sys.stderr, flush=True)
                finally:
                    # No binary RPMs, image layers, SDK bytes or raw system
                    # configuration leave the ephemeral runner.
                    for filename in ('before.tsv', 'downloaded.tsv', 'installed.tsv', 'files.tsv', 'versions.txt',
                                     'recovered.tsv', 'sources.tsv', 'sources-type.tsv', 'historical.tsv', 'historical-source.tsv', 'historical-source-type.tsv',
                                     'repo-trust.txt', 'metadata.sha256', 'recovery-metadata.sha256', 'source-plan.txt', 'actual-source-plan.txt',
                                     'glibc-source-files.tsv', 'binutils-source-files.tsv'):
                        item = root / filename
                        if item.is_file() and not item.is_symlink():
                            require(item.stat().st_size <= 32 * 2**20, 'oversize evidence')
                            shutil.copyfile(item, target / filename)
                    # Container-created files are owned by root on the runner.
                    run(['sudo', 'chown', '-hR', str(work.stat().st_uid), str(root)])
            require(not failures, '; '.join(failures))
        finally:
            result = subprocess.run(['docker', 'image', 'inspect', '--format', '{{.Id}}', tag],
                                    capture_output=True, text=True)
            if result.returncode == 0 and result.stdout.strip() == ident['config']:
                run(['docker', 'image', 'rm', tag])
    (evidence / 'elapsed-seconds.txt').write_text(f'{time.monotonic()-start:.2f}\n')


class Controls(unittest.TestCase):
    def test_source_payload_evidence(self):
        def make_tar(files):
            stream = io.BytesIO()
            with tarfile.open(fileobj=stream, mode='w') as archive:
                for name, data in files.items():
                    item = tarfile.TarInfo(name)
                    item.size = len(data)
                    archive.addfile(item, io.BytesIO(data))
            return stream.getvalue()
        source = make_tar({'glibc/localedata/charmaps/CP1255': b'<mb_cur_max> 3\n',
                           'glibc/localedata/charmaps/CP1258': b'<mb_cur_max> 3\n'})
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / 'source.tar'
            path.write_bytes(make_tar({'source.tar': source, 'test.patch': b'localedata/charmaps/CP1255'}))
            evidence = source_payload_evidence(path, 'glibc')
            self.assertEqual(evidence['source_files']['localedata/charmaps/CP1255']['mb_cur_max'], [3])
            self.assertEqual(evidence['patch_references'], [{'patch': 'test.patch', 'file': 'localedata/charmaps/CP1255'}])
            path.write_bytes(make_tar({'source.tar': source, '../escape': b'x'}))
            with self.assertRaises(ValueError):
                source_payload_evidence(path, 'glibc')
            path.write_bytes(make_tar({'source.tar': source, 'second.tar': source}))
            with self.assertRaisesRegex(ValueError, 'ambiguous selected source file across archives'):
                source_payload_evidence(path, 'glibc')
            path.write_bytes(make_tar({'source.tar': make_tar({'wrong': b'x'})}))
            with self.assertRaises(ValueError):
                source_payload_evidence(path, 'glibc')

    def test_binutils_archive_candidates(self):
        def make_tar(files):
            stream = io.BytesIO()
            with tarfile.open(fileobj=stream, mode='w') as archive:
                for name, data in files:
                    item = tarfile.TarInfo(name)
                    item.size = len(data)
                    archive.addfile(item, io.BytesIO(data))
            return stream.getvalue()
        targets = ('bfd/cache.c', 'ld/ldelf.c', 'bfd/elf-eh-frame.c')
        primary = [('primary/' + target, b'primary') for target in targets]
        secondary = [('secondary/' + target, b'secondary') for target in targets]
        spec = b'Source0: main.tar\nSource1: alternate.tar\n%prep\n%setup -q\n%build\n'
        files = [('main.tar', make_tar(primary)), ('alternate.tar', make_tar(secondary)), ('example.spec', spec)]
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / 'source.tar'
            path.write_bytes(make_tar(files))
            evidence = source_payload_evidence(path, 'binutils')
            self.assertEqual(evidence['selection'], 'unresolved')
            self.assertEqual(evidence['source_files'], {})
            self.assertEqual(evidence['spec']['sha256'], sha(spec))
            self.assertEqual([x['text'] for x in evidence['spec']['directives']], spec.decode().splitlines())
            for target in targets:
                self.assertEqual([(x['archive'], x['sha256']) for x in evidence['source_candidates'][target]],
                                 [('main.tar', sha(b'primary')), ('alternate.tar', sha(b'secondary'))])
            for invalid in (files[:-1], files + [('second.spec', spec)],
                            [('main.tar', make_tar(primary + primary[:1])), files[-1]],
                            [('main.tar', make_tar(primary[:-1])), files[-1]],
                            [('main.tar', make_tar(primary + [('../bad/bfd/cache.c', b'bad')])), files[-1]]):
                path.write_bytes(make_tar(invalid))
                with self.assertRaises(ValueError):
                    source_payload_evidence(path, 'binutils')

    def test_targeted_source_review(self):
        def make_tar(files):
            target = io.BytesIO()
            with tarfile.open(fileobj=target, mode='w') as archive:
                for name, raw in files.items():
                    item = tarfile.TarInfo(name)
                    item.size = len(raw)
                    archive.addfile(item, io.BytesIO(raw))
            return target.getvalue()
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / 'source.tar'
            spec = b'Source0: source.tar\nPatch0: sample.patch\n%prep\n%autosetup\n%build\nmake\n%install\n'
            payload = {f'glibc/{file}': b'synthetic' for file in REVIEW_FILES['glibc']}
            path.write_bytes(make_tar({'source.tar': make_tar(payload), 'glibc.spec': spec,
                                       'sample.patch': b'elf/ldd.bash.in'}))
            observed = source_payload_evidence(path, 'glibc', review=True)
            self.assertEqual(set(observed['source_files']), set(REVIEW_FILES['glibc']))
            self.assertEqual(observed['patch_references'], [{'patch': 'sample.patch', 'file': 'elf/ldd.bash.in'}])
            self.assertIn('not established', observed['preparation'])
            self.assertEqual(observed['spec']['sha256'], sha(spec))
            del payload['glibc/elf/ldd.bash.in']
            path.write_bytes(make_tar({'source.tar': make_tar(payload), 'glibc.spec': spec}))
            with self.assertRaisesRegex(ValueError, 'selected source files missing'):
                source_payload_evidence(path, 'glibc', review=True)

    def test_source_plan(self):
        helpers = RPM_PROBE.split('hash() {', 1)[1].split('keys=(', 1)[0]
        with tempfile.TemporaryDirectory() as name:
            path = Path(name)
            expected = path / 'expected'
            expected.write_text('a-1-2.fc45.src.rpm\nb-1-2.fc45.src.rpm\n')
            plan = path / 'plan'
            script = 'set -euo pipefail\nhash() {' + helpers + 'source_plan "$1" "$2"\n'
            valid = 'a-0:1-2.fc45.src 10\nb-1:1-2.fc45.src 20\n'
            for content, ok in ((valid, True), (valid.replace('\n', '', 1), False),
                                (valid + valid, False), (valid.splitlines()[0] + '\n', False),
                                (valid.replace(' 20', ' 2147483649'), False),
                                (valid.replace('b-1:', 'c-1:'), False)):
                plan.write_text(content)
                result = subprocess.run(['bash', '-c', script, 'test', str(plan), str(expected)],
                                        cwd=path, capture_output=True)
                self.assertEqual(result.returncode == 0, ok, content)

    def test_source_receipt(self):
        helpers = RPM_PROBE.split('hash() {', 1)[1].split('keys=(', 1)[0]
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / 'receipt.tsv'
            script = 'set -euo pipefail\nhash() {' + helpers + 'source_receipt "$1"\n'
            valid = 'glibc-2.44-3.fc45.src.rpm\t' + 'a' * 64 + '\t22336143\tglibc\t0\t2.44\t3.fc45\ti686\t(none)\n'
            for content, ok in ((valid, True), (valid.replace('i686', 'noarch'), True),
                                (valid.replace('.src.rpm', '.i686.rpm'), False),
                                (valid.replace('(none)', 'glibc-2.44-3.fc45.src.rpm'), False),
                                (valid.replace('2.44-3.fc45.src.rpm', '2.44-2.fc45.src.rpm'), False),
                                ('', False)):
                path.write_text(content)
                result = subprocess.run(['bash', '-c', script, 'test', str(path)], capture_output=True)
                self.assertEqual(result.returncode == 0, ok)
                if ok:
                    self.assertEqual(result.stdout, b'glibc-0:2.44-3.fc45.src 22336143\n')

    def test_scanner_inventory_and_freshness(self):
        pkg = {'name': 'curl', 'type': 'rpm', 'metadataType': 'rpm-db-entry',
               'metadata': {'name': 'curl', 'epoch': 0, 'version': '1', 'release': '2.fc45',
                            'architecture': 'aarch64', 'sourceRpm': 'curl-1-2.fc45.src.rpm'}}
        inventory = 'curl\t0\t1\t2.fc45\taarch64\tcurl-1-2.fc45.src.rpm\n'
        doc = {'distro': {'id': 'fedora', 'versionID': '45'}, 'artifacts': [pkg]}
        check_sbom(doc, inventory)
        for bad in ({**doc, 'artifacts': []}, {**doc, 'artifacts': [pkg, pkg]},
                    {**doc, 'distro': {'id': 'fedora', 'versionID': '44'}}):
            with self.assertRaises(ValueError):
                check_sbom(bad, inventory)
        now = datetime.datetime(2026, 1, 5, tzinfo=datetime.timezone.utc)
        status = {'valid': True, 'schemaVersion': 'v6.1.3', 'built': now.isoformat()}
        check_db(status, now)
        for bad in ({**status, 'valid': False}, {**status, 'schemaVersion': 'v5.0.0'},
                    {**status, 'built': '2026-01-01T00:00:00Z'}):
            with self.assertRaises(ValueError):
                check_db(bad, now)
        match = {'artifact': {'name': 'libcurl'}, 'vulnerability': {'id': CONTROL_CVE}}
        self.assertTrue(curl_control({'matches': [match]}))
        self.assertFalse(curl_control({'matches': []}))
        with self.assertRaises(ValueError):
            curl_control({'matches': [], 'ignoredMatches': [match]})

    def test_exact_inventory_comparison(self):
        helpers = RPM_PROBE.split('hash() {', 1)[1].split('keys=(', 1)[0]
        with tempfile.TemporaryDirectory() as name:
            left, right = Path(name) / 'left', Path(name) / 'right'
            left.write_bytes(b'pkg\t1\n')
            right.write_bytes(left.read_bytes())
            script = "set -euo pipefail\nhash() {" + helpers + 'same "$1" "$2"\n'
            def equal():
                return subprocess.run(['bash', '-c', script, 'test', str(left), str(right)],
                                      capture_output=True).returncode == 0
            self.assertTrue(equal())
            right.write_bytes(b'pkg\t1')
            self.assertFalse(equal())
            right.unlink()
            self.assertFalse(equal())

    def test_signed_checksum(self):
        pin = 'a' * 64
        line = f'SHA256 (base.tar.xz) = {pin}\n'.encode()
        signed_checksum(line, 'base.tar.xz', pin)
        for invalid in (line + line, line.replace(b'a' * 64, b'b' * 64), b''):
            with self.assertRaises(ValueError):
                signed_checksum(invalid, 'base.tar.xz', pin)

    def test_archive_identity(self):
        def encoded(obj):
            return json.dumps(obj).encode()
        def desc(data):
            return {'digest': 'sha256:' + sha(data), 'size': len(data)}
        layer = b'synthetic layer'
        config = encoded({'os': 'linux', 'architecture': 'amd64', 'rootfs': {'diff_ids': [desc(layer)['digest']]}})
        manifest = encoded({'schemaVersion': 2, 'config': desc(config), 'layers': [desc(layer)]})
        files = {'oci-layout': encoded({'imageLayoutVersion': '1.0.0'}),
                 'index.json': encoded({'schemaVersion': 2, 'manifests': [desc(manifest)]})}
        files.update({'blobs/sha256/' + sha(x): x for x in (layer, config, manifest)})
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / 'image.tar'
            def write(data):
                with tarfile.open(path, 'w') as archive:
                    for filename, content in data.items():
                        info = tarfile.TarInfo(filename)
                        info.size = len(content)
                        archive.addfile(info, io.BytesIO(content))
            write(files)
            self.assertEqual(archive_identity(path, 'amd64')['config'], desc(config)['digest'])
            with self.assertRaisesRegex(ValueError, 'wrong native'):
                archive_identity(path, 'arm64')
            write({**files, 'blobs/sha256/' + sha(layer): b'tampered'})
            with self.assertRaisesRegex(ValueError, 'OCI blob mismatch'):
                archive_identity(path, 'amd64')
            write({**files, '../escape': b'x'})
            with self.assertRaisesRegex(ValueError, 'unsafe OCI member'):
                archive_identity(path, 'amd64')


if __name__ == '__main__':
    if sys.argv[1:] == ['--self-test']:
        unittest.main(argv=[sys.argv[0]])
    else:
        args = sys.argv[1:]
        binutils_only = args[:1] == ['--binutils-replay']
        review_only = args[:1] == ['--review-source']
        if binutils_only or review_only:
            args = args[1:]
        require(len(args) == 2 and args[0] in PINS, 'usage: fedora-probe.py [--binutils-replay|--review-source] ARCH EVIDENCE')
        probe(args[0], Path(args[1]), binutils_only=binutils_only, review_only=review_only)
