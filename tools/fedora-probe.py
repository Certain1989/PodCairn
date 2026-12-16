#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Experimental Fedora input acquisition, never application admission."""
import hashlib
import io
import json
import lzma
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


def run(args, *, timeout=120, data=None, capture=False):
    return subprocess.run(args, input=data, stdout=subprocess.PIPE if capture else None,
                          check=True, timeout=timeout).stdout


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
    dnf5 "${opts[@]}" --repo=fedora-source,updates-source repoquery --available --arch=src --queryformat '%{full_nevra} %{downloadsize}' "${sources[@]}" | sort -u > source-plan.txt
    awk 'NF != 2 || $2 !~ /^[0-9]+$/ {bad=1} {bytes += $2} END {exit (bad || NR == 0 || bytes > 2147483648)}' source-plan.txt
    dnf5 "${opts[@]}" --repo=fedora-source,updates-source download --destdir=/probe/sources --arch=src "${sources[@]}"
    check_rpms sources sources.tsv
    cut -f1 sources.tsv | sort > actual-sources.tsv
    cut -f6 installed.tsv | sort -u > expected-sources.tsv
    same actual-sources.tsv expected-sources.tsv
    mapfile -t historical < <(awk -F '\t' '$1 == "glibc" {print $1 "-" $2 ":" $3 "-" $4 "." $5}' before.tsv)
    ((${#historical[@]} == 1))
    dnf5 "${opts[@]}" --repo=fedora download --destdir=/probe/historical "${historical[@]}"
    check_rpms historical historical.tsv
    cut -f4- historical.tsv > historical-inventory.tsv
    awk -F '\t' '$1 == "glibc"' before.tsv > expected-historical.tsv
    same historical-inventory.tsv expected-historical.tsv
    historical_source=$(awk -F '\t' '$1 == "glibc" {print $6}' before.tsv)
    mkdir historical-source
    dnf5 "${opts[@]}" --repo=fedora-source download --destdir=/probe/historical-source --arch=src "${historical_source%.rpm}"
    check_rpms historical-source historical-source.tsv
    [[ $(cut -f1 historical-source.tsv) == "$historical_source" ]]
    find recovery-cache -type f -name repomd.xml -exec sha256sum {} + | sort > recovery-metadata.sha256
    [[ -s recovery-metadata.sha256 ]]
fi
'''


def probe(arch, evidence):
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
        fetch(prefix + image, work / 'refetch.tar.xz', 128 * 2**20)
        require(file_hash(work / 'refetch.tar.xz') == pin, 'historical image refetch mismatch')
        (evidence / 'base.json').write_text(json.dumps({**ident, 'archive': image, 'archive_sha256': pin,
            'key_fingerprint': KEY, 'signed_checksum_sha256': file_hash(work / checksum),
            'historical_refetch': True, 'bytes': (work / image).stat().st_size}, indent=2) + '\n')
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
            fetch(f'https://go.dev/dl/go1.27.5.linux-{arch}.tar.gz', work / 'go.tar.gz', 128 * 2**20)
            require(file_hash(work / 'go.tar.gz') == go_pin, 'Go SDK checksum mismatch')
            sdk = work / 'sdk'
            sdk.mkdir()
            run(['tar', '-xzf', str(work / 'go.tar.gz'), '-C', str(sdk)])
            failures = []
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
                        try:
                            run(['docker', 'run', '--rm', '-i', '--cidfile', str(cidfile), '--pull=never', '--platform=linux/' + arch,
                             '--security-opt=no-new-privileges', '--entrypoint=/bin/bash', '--network=' + ('none' if phase == 'install' else 'bridge'),
                             '--mount', f'type=bind,src={root},dst=/probe', '--mount', f'type=bind,src={sdk},dst=/sdk,readonly',
                             ident['config'], '-s', '--', phase, role, machine],
                                timeout=1200, data=RPM_PROBE.encode())
                        finally:
                            if cidfile.is_file():
                                cid = cidfile.read_text().strip()
                                require(re.fullmatch(r'[a-f0-9]{64}', cid), 'invalid owned container ID')
                                subprocess.run(['docker', 'rm', '-f', cid], stdout=subprocess.DEVNULL,
                                               stderr=subprocess.DEVNULL, timeout=30)
                        (target / (phase + '-seconds.txt')).write_text(f'{time.monotonic()-mark:.2f}\n')
                except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
                    failure = f'{role}/{phase}: {type(exc).__name__}'
                    failures.append(failure)
                    (target / 'failure.txt').write_text(failure + '\n')
                    print(failure, file=sys.stderr, flush=True)
                finally:
                    # No binary RPMs, image layers, SDK bytes or raw system
                    # configuration leave the ephemeral runner.
                    for filename in ('before.tsv', 'downloaded.tsv', 'installed.tsv', 'files.tsv', 'versions.txt',
                                     'recovered.tsv', 'sources.tsv', 'historical.tsv', 'historical-source.tsv',
                                     'repo-trust.txt', 'metadata.sha256', 'recovery-metadata.sha256', 'source-plan.txt'):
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
        require(len(sys.argv) == 3 and sys.argv[1] in PINS, 'usage: fedora-probe.py ARCH EVIDENCE')
        probe(sys.argv[1], Path(sys.argv[2]))
