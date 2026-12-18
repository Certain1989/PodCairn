#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Check native static-PIE proof outputs before restricted local execution."""
import argparse
import hashlib
import json
from pathlib import Path
import posixpath
import re
import runpy
import struct
import shutil
import tempfile
import tarfile

ROOT = Path(__file__).resolve().parent
VERIFY = runpy.run_path(str(ROOT / 'decoder' / 'verify-artifacts.py'))
ARCHIVE = runpy.run_path(str(ROOT / 'decoder' / 'source-archive.py'))
OCI = runpy.run_path(str(ROOT / 'inspect-oci.py'))
# Measured GCC/glibc and FFmpeg source closure is approximately 125 MiB.
# No automatic budget growth; future material changes require review.
SOURCE_LIMIT = 256 * 1024 * 1024
SOURCE_FILE_LIMIT = 128 * 1024 * 1024
SOURCE_EXPANDED_LIMIT = 272 * 1024 * 1024
# Exact package notices and common licence texts from the frozen authenticated
# native closure. Both native architectures produced these identical bytes.
DEBIAN_NOTICES = {
    'libc6-dev.copyright': 'f5788886720a2605a946e81d571e6c8162b09f58d2e2ceb8d36e5768fccd850d',
    'libgcc-14-dev.copyright': '20390f8a6f3b1e4d7cb45dd8652dabb259bbef688cbad839bcdb0b9ba7252f79',
    'GPL-2': 'edaef632cbb643e4e7a221717a6c441a4c1a7c918e6e4d56debc3d8739b233f6',
    'GPL-3': '3972dc9744f6499f0f9b2dbf76696f2ae7ad8af9b23dde66d6af86c9dfb36986',
    'LGPL-2.1': '20e50fe7aae3e56378ebf0417d9de904f55a0e61e4df315333e632a4d3555d95',
    'LGPL-3': 'e3a994d82e644b03a792a930f574002658412f62407f5fee083f2555c5f23118',
}
require = VERIFY['require']
regular = VERIFY['regular']


def static_pie(data, arch):
    VERIFY['static_elf'](data, arch)
    require(struct.unpack_from('<H', data, 16)[0] == 3, 'expected static PIE')
    off = struct.unpack_from('<Q', data, 32)[0]
    size, count = struct.unpack_from('<HH', data, 54)
    headers = [struct.unpack_from('<IIQQQQQQ', data, off + size * i) for i in range(count)]
    stack = [h for h in headers if h[0] == 0x6474e551]
    relro = [h for h in headers if h[0] == 0x6474e552]
    require(len(stack) == 1 and stack[0][1] == 6, 'missing or executable stack')
    require(len(relro) == 1 and relro[0][6] > 0, 'missing RELRO')
    require(any(h[0] == 2 for h in headers) and any(h[0] == 1 and h[1] & 1 for h in headers),
            'missing PIE relocation table or executable load segment')
    require(not any(h[0] == 1 and h[1] & 3 == 3 for h in headers), 'writable executable load segment')


def linked_sources(rows, closure, linker_map, arch):
    require(closure['architecture'] == arch and closure['role'] == 'native', 'incorrect builder closure')
    packages = {(p['name'], p['architecture'], p['version'], p['source'], p['source_version'])
                for p in closure['packages']}
    names = set()
    sources = set()
    paths = set()
    for row in rows.splitlines():
        digest, path, package, architecture, version, source, source_version = row.split('\t')
        name = Path(path).name
        require(re.fullmatch(r'[0-9a-f]{64}', digest) and
                re.fullmatch(r'/usr/lib/[A-Za-z0-9_+./-]+\.(a|o)', path) and posixpath.normpath(path) == path and
                re.fullmatch(r'[A-Za-z0-9_+.-]+\.(a|o)', name) and name not in names and path not in paths,
                'invalid or duplicate linked file identity')
        package, sep, suffix = package.partition(':')
        require((not sep or suffix == architecture) and (package, architecture, version, source, source_version) in packages,
                'linked file owner not in authenticated closure')
        names.add(name)
        paths.add(path)
        sources.add((source, source_version))
    loaded_paths = set()
    for line in linker_map.splitlines():
        if line.startswith('LOAD '):
            if arch == 'arm64' and line == 'LOAD linker stubs':
                continue
            fields = line.split()
            require(len(fields) == 2, 'unexpected linker LOAD record')
            if fields[1].startswith('/'):
                path = posixpath.normpath(fields[1])
                if path.startswith('/lib/'):
                    path = '/usr' + path
                loaded_paths.add(path)
            else:
                require(re.fullmatch(r'[A-Za-z0-9_+./-]+\.(?:a|o)', fields[1]) and
                        '..' not in fields[1].split('/'), 'unexpected build-relative linker input')
    require(paths == loaded_paths, 'absolute linker paths differ from installed file inventory')
    observed = VERIFY['link_inventory'](linker_map)
    require('libc.a' in names and 'rcrt1.o' in names and 'libgcc.a' in names,
            'missing native static PIE inputs')
    require(observed['loaded-archives'] == VERIFY['FFMPEG_ARCHIVES'] | {n for n in names if n.endswith('.a')} and
            observed['startup-objects'] == {n for n in names if n.endswith('.o')} and
            observed['referenced-archives'] <= observed['loaded-archives'], 'linked file inventory differs from linker map')
    require({'glibc', 'gcc-14'} <= {name for name, _ in sources}, 'missing glibc or GCC source identity')
    return sorted(sources)


def directory_entries(directory):
    require(directory.is_dir() and not directory.is_symlink(), 'invalid material directory')
    return {p.name for p in directory.iterdir()}


def verify_sources(directory, closure, linked):
    expected = {}
    found = set()
    for source in closure['sources']:
        if (source['name'], source['version']) in linked:
            found.add((source['name'], source['version']))
            for name, metadata in source['files'].items():
                require(name not in expected or expected[name] == metadata, 'conflicting source file identity')
                expected[name] = metadata
    require(found == set(linked) and expected and directory_entries(directory) == set(expected), 'incomplete or unexpected corresponding source')
    for name, metadata in sorted(expected.items()):
        path = directory / name
        require(path.is_file() and not path.is_symlink() and path.stat().st_nlink == 1 and
                path.stat().st_size == metadata['bytes'], 'source file size or type mismatch')
        with path.open('rb') as data:
            require(hashlib.file_digest(data, 'sha256').hexdigest() == metadata['sha256'], 'source file digest mismatch')
        print('source-file:', name, metadata['sha256'])


def verify_relink(export, closure, arch):
    """Bind the actual modified libc and rebuilt ELF to the native proof."""
    replacement = export / 'relink'
    data = regular(replacement / 'podcairn-ffmpeg')
    original = regular(export / 'podcairn-ffmpeg')
    static_pie(data, arch)
    marker = b'podcairn_recipient_libc_rebuild_v1'
    offset = struct.unpack_from('<Q', data, 32)[0]
    size, count = struct.unpack_from('<HH', data, 54)
    headers = [struct.unpack_from('<IIQQQQQQ', data, offset + size * i) for i in range(count)]
    require(any(h[0] == 1 and h[1] & 4 and marker in data[h[2]:h[2] + h[5]] for h in headers) and
            marker not in original and data != original,
            'recipient decoder does not contain the modified libc marker')
    path = regular(replacement / 'libc-path').decode('ascii').strip()
    require(re.fullmatch(r'/[A-Za-z0-9_./+-]+/replacement/libc\.a', path) and
            posixpath.normpath(path) == path, 'invalid replacement libc path')
    mapping = regular(replacement / 'ffmpeg-link.map').decode('ascii')
    loaded = [line.split()[1] for line in mapping.splitlines()
              if re.fullmatch(r'LOAD (?:\S*/)?libc\.a', line)]
    require(loaded and set(loaded) == {path}, 'recipient link did not select only the replacement libc')
    version = regular(replacement / 'glibc-version').decode('ascii').strip()
    require(any(p['source'] == 'glibc' and p['source_version'] == version
                for p in closure['packages']), 'recipient glibc version differs from the native builder')
    digest = regular(replacement / 'libc-sha256').decode('ascii').strip()
    archive = regular(replacement / 'libc.a')
    require(archive.startswith(b'!<arch>\n') and marker in archive and VERIFY['sha'](archive) == digest,
            'replacement libc archive identity mismatch')
    require(marker in regular(replacement / 'libc-start.c'), 'modified source marker absent')
    print('recipient-libc:', version, digest)
    print('recipient-decoder:', VERIFY['sha'](data), 'bytes=' + str(len(data)))


def source_members(closure, rows, sources):
    expected = set(VERIFY['SOURCE']) | {'LICENSE', 'configure-arguments', 'configure-summary',
        'binary-sha256', 'config.h', 'config_components.h', 'ffmpeg-link.map', 'elf-inventory',
        'compiler-version', 'linker-version', 'config.mak', 'debian/package-closure.json',
        'debian/linked-inputs.tsv', 'debian/snapshot.json', 'debian/snapshot.sources',
        'debian/inrelease.sha256', 'debian/keyring.sha256'}
    expected |= {'tools/' + name for name in ('debian-inputs.py', 'debian-inventory.py',
        'debian-provision.sh', 'debian-link-inputs.sh', 'debian-source-material.sh')}
    expected |= {'tools/decoder/' + name for name in ('build.sh', 'ffmpeg.patch', 'sandbox.h',
        'relink-glibc.sh', 'RECIPIENT-REBUILD.md')}
    expected |= {'debian/package-notices/' + row.split('\t')[2].split(':')[0] + '.copyright'
                 for row in rows.splitlines()}
    expected |= {'debian/licenses/' + name for name in ('GPL-2', 'GPL-3', 'LGPL-2.1', 'LGPL-3')}
    limits = {name: VERIFY['MAX_FILE'] for name in expected}
    for component in closure['sources']:
        if (component['name'], component['version']) in sources:
            for name, metadata in component['files'].items():
                path = 'debian/sources/' + name
                require(path not in limits and ARCHIVE['valid_name'](path) and
                        '/' not in name and type(metadata['bytes']) is int and
                        0 < metadata['bytes'] <= SOURCE_FILE_LIMIT, 'invalid linked source member')
                limits[path] = metadata['bytes']
    return limits


def verify_recipient_material(material, closure, rows, sources, arch):
    debian = material / 'debian'
    require(directory_entries(debian) == {'package-closure.json', 'linked-inputs.tsv', 'package-notices',
            'licenses', 'snapshot.json', 'snapshot.sources', 'inrelease.sha256', 'keyring.sha256', 'sources'},
            'unexpected recipient material inventory')
    require(json.loads(regular(debian / 'package-closure.json')) == closure,
            'recipient package closure differs from actual native builder')
    require(regular(debian / 'linked-inputs.tsv').decode() == rows,
            'recipient linked-input inventory differs from actual map')
    expected_notices = {row.split('\t')[2].split(':')[0] + '.copyright' for row in rows.splitlines()}
    notices = debian / 'package-notices'
    require(directory_entries(notices) == expected_notices, 'missing or unexpected linked-package notices')
    for name in sorted(expected_notices):
        data = regular(notices / name)
        print('package-notice:', name, VERIFY['sha'](data))
    licenses = debian / 'licenses'
    require(directory_entries(licenses) == {'GPL-2', 'GPL-3', 'LGPL-2.1', 'LGPL-3'},
            'missing common license texts')
    for path in sorted(licenses.iterdir()):
        print('license-text:', path.name, VERIFY['sha'](regular(path)))
    require(regular(debian / 'snapshot.json') == regular(ROOT / 'debian-inputs.json'),
            'recipient frozen snapshot differs from checked source')
    with tempfile.TemporaryDirectory() as work:
        generated = Path(work) / 'inputs'
        materialize = runpy.run_path(str(ROOT / 'debian-inputs.py'))['materialize']
        materialize(ROOT / 'debian-inputs.json', arch, generated)
        for name in ('snapshot.sources', 'inrelease.sha256', 'keyring.sha256'):
            require(regular(debian / name) == regular(generated / name), 'recipient frozen input mismatch: ' + name)
    for name in ('debian-inputs.py', 'debian-inventory.py', 'debian-provision.sh',
                 'debian-link-inputs.sh', 'debian-source-material.sh'):
        require(regular(material / 'tools' / name) == regular(ROOT / name),
                'recipient acquisition recipe differs from checked source')
    for name in ('build.sh', 'ffmpeg.patch', 'sandbox.h', 'relink-glibc.sh', 'RECIPIENT-REBUILD.md'):
        require(regular(material / 'tools/decoder' / name) == regular(ROOT / 'decoder' / name),
                'recipient decoder recipe differs from checked source')
    require(regular(material / 'LICENSE') == regular(ROOT.parent / 'LICENSE'), 'recipient integration license mismatch')
    verify_sources(debian / 'sources', closure, sources)


def verify_material(material, closure, rows, arch, decoder_digest):
    expected_binary = decoder_digest + '  podcairn-ffmpeg\n'
    require(regular(material / 'binary-sha256').decode('ascii') == expected_binary, 'build material decoder digest mismatch')
    for name, digest in VERIFY['SOURCE'].items():
        require(VERIFY['sha'](regular(material / name)) == digest, 'build material source digest mismatch')
    arguments = regular(material / 'configure-arguments').decode('ascii').splitlines()
    require(all(flag in arguments for flag in ('--cc=cc', '--ld=cc', '--enable-pic', '--disable-iconv',
            '--extra-ldflags=-static-pie -Wl,-z,relro,-z,now,-Map=ffmpeg-link.map')), 'static PIE configuration not recorded')
    config = regular(material / 'config.h').decode('ascii')
    components = regular(material / 'config_components.h').decode('ascii')
    for flag in ('GPL', 'NONFREE', 'VERSION3', 'NETWORK', 'ICONV'):
        require(re.findall(rf'^#define CONFIG_{flag} (\d+)$', config, re.M) == ['0'], 'unexpected configuration: ' + flag)
    for kind, allowed in (('PROTOCOL', 'FD'), ('MUXER', 'NULL')):
        require(re.findall(rf'^#define CONFIG_([A-Z0-9_]+)_{kind} 1$', components, re.M) == [allowed],
                'unexpected decoder protocol or muxer')
    require('License: LGPL version 2.1 or later' in regular(material / 'configure-summary').decode().splitlines(),
            'unexpected decoder licence')
    linker_map = regular(material / 'ffmpeg-link.map').decode()
    sources = linked_sources(rows, closure, linker_map, arch)
    limits = source_members(closure, rows, sources)
    ARCHIVE['files'](material, limits)
    verify_recipient_material(material, closure, rows, sources, arch)
    return limits


def verify_detached_source(path, decoder_digest, arch, archive_digest, *, selected=None):
    """Verify source from a separately verified same-run producer receipt.

    Decode once under explicit byte bounds. Validate every raw tar header,
    derive the exact allowlist from the authenticated producer's source/linked
    inventory, and only then copy files into a fresh private staging tree.
    No unbounded archive extraction or reliance on a filename alone.
    """
    require(re.fullmatch(r'[a-f0-9]{64}', decoder_digest) and
            re.fullmatch(r'[a-f0-9]{64}', archive_digest) and arch in ('amd64', 'arm64'),
            'invalid source consumer identity')
    with ARCHIVE['decoded'](path, SOURCE_LIMIT, SOURCE_EXPANDED_LIMIT) as (digest, stream):
        require(digest == archive_digest, 'source archive differs from producer receipt')
        with tarfile.open(fileobj=stream, mode='r:') as tar:
            entries = {}
            for name, member in OCI['checked_members'](tar):
                require(member.isfile() and member.name == name and ARCHIVE['valid_name'](name) and
                        0 < member.size <= SOURCE_FILE_LIMIT, 'unexpected corresponding source member')
                OCI['member_metadata'](member, 0o644)
                entries[name] = member
            def metadata(name, limit):
                require(name in entries and entries[name].size <= limit, 'missing or oversized source metadata')
                with tar.extractfile(entries[name]) as data:
                    raw = data.read(limit + 1)
                require(len(raw) == entries[name].size, 'truncated source metadata')
                return raw
            closure = OCI['decode'](metadata('debian/package-closure.json', 4 * 1024 * 1024))
            rows = metadata('debian/linked-inputs.tsv', 1024 * 1024).decode('ascii')
            mapping = metadata('ffmpeg-link.map', VERIFY['MAX_FILE']).decode('ascii')
            sources = linked_sources(rows, closure, mapping, arch)
            limits = source_members(closure, rows, sources)
            require(set(entries) == set(limits) and all(entries[name].size <= cap for name, cap in limits.items()),
                    'detached source inventory differs from linked package closure')
            with tempfile.TemporaryDirectory(prefix='podcairn-source-readback-') as tmp:
                staged = Path(tmp)
                for name, member in sorted(entries.items()):
                    target = staged / name
                    target.parent.mkdir(parents=True, exist_ok=True)
                    with tar.extractfile(member) as data, target.open('xb') as out:
                        shutil.copyfileobj(data, out, 1024 * 1024)
                    require(target.stat().st_size == member.size, 'truncated corresponding source member')
                require(verify_material(staged, closure, rows, arch, decoder_digest) == limits,
                        'detached source material changed')
                verify_package_notices(staged)
                hashes = {}
                if selected is not None:
                    require(selected.keys() <= set(limits), 'unexpected extracted source metadata request')
                    for name, cap in selected.items():
                        require((staged/name).stat().st_size <= cap, 'oversize requested source metadata')
                        selected[name] = (staged/name).read_bytes()
                for name in sorted(limits):
                    with (staged / name).open('rb') as data:
                        hashes[name] = hashlib.file_digest(data, 'sha256').hexdigest()
    return digest, hashes


def verify_source_roundtrip(material, arch, decoder_digest, limits, output=None):
    # Exercise the detached source consumer intended for release readback,
    # without another compiler build or publishing a proof binary.
    with tempfile.TemporaryDirectory(prefix='podcairn-source-') as tmp:
        package = Path(tmp) / 'ffmpeg-source.tar.gz'
        ARCHIVE['pack'](material, package, limits, SOURCE_LIMIT, SOURCE_EXPANDED_LIMIT)
        with package.open('rb') as data:
            expected = hashlib.file_digest(data, 'sha256').hexdigest()
        digest, hashes = verify_detached_source(package, decoder_digest, arch, expected)
        require(set(hashes) == set(limits), 'corresponding source archive differs from producer inventory')
        for name in sorted(limits):
            with (material / name).open('rb') as original:
                require(hashlib.file_digest(original, 'sha256').hexdigest() == hashes[name],
                        'corresponding source archive changed member bytes')
        if output is not None:
            with output.open('xb') as retained:
                try:
                    with package.open('rb') as original:
                        shutil.copyfileobj(original, retained, 1024 * 1024)
                    retained.flush()
                    with output.open('rb') as check:
                        require(hashlib.file_digest(check, 'sha256').hexdigest() == digest,
                                'retained corresponding-source archive differs from verified archive')
                except BaseException:
                    output.unlink()
                    raise
        print('verified corresponding source archive:', digest, 'bytes=' + str(package.stat().st_size))


def verify_package_notices(material, *, pins=DEBIAN_NOTICES):
    for name, pin in sorted(pins.items()):
        directory = 'package-notices' if name.endswith('.copyright') else 'licenses'
        require(VERIFY['sha'](regular(material / 'debian' / directory / name)) == pin,
                'Debian corresponding-source notice mismatch')


def verify_notices(export, material, *, pins=DEBIAN_NOTICES):
    """The decoder's actual runtime notice files must match retained sources."""
    verify_package_notices(material, pins=pins)
    notice = export / 'notices'
    expected = set(VERIFY['NOTICES']) | {'debian-' + name for name in pins}
    require(directory_entries(notice) == expected, 'unexpected decoder runtime notice inventory')
    with tarfile.open(material / 'ffmpeg-9.1.tar.xz', 'r:xz') as source:
        for name in VERIFY['NOTICES'][:-1]:
            member = source.getmember('ffmpeg-9.1/' + name)
            require(member.isfile() and 0 < member.size <= VERIFY['MAX_FILE'], 'invalid upstream notice')
            with source.extractfile(member) as stream:
                require(stream.read() == regular(notice / name), 'FFmpeg runtime notice mismatch')
    require(regular(notice / 'PodCairn-MIT') == regular(material / 'LICENSE'), 'integration notice mismatch')
    for name, pin in sorted(pins.items()):
        directory = 'package-notices' if name.endswith('.copyright') else 'licenses'
        data = regular(material / 'debian' / directory / name)
        require(VERIFY['sha'](data) == pin and regular(notice / ('debian-' + name)) == data,
                'Debian runtime notice mismatch')


def verify(export, closure, arch, output=None):
    for name in ('podcairn-ffmpeg', 'sandbox-test', 'descriptor-test'):
        data = regular(export / name)
        static_pie(data, arch)
        print(name, 'sha256=' + VERIFY['sha'](data), 'bytes=' + str(len(data)))
    material = export / 'corresponding-source'
    digest = VERIFY['sha'](regular(export / 'podcairn-ffmpeg'))
    rows = regular(export / 'linked-inputs.tsv').decode()
    limits = verify_material(material, closure, rows, arch, digest)
    verify_notices(export, material)
    linker_map = regular(material / 'ffmpeg-link.map').decode()
    sources = linked_sources(rows, closure, linker_map, arch)
    for row in rows.splitlines():
        print('linked-file:', row)
    # References include discarded sections; do not treat them as a count of
    # retained objects. Report only public package/archive member names.
    members = sorted(set(re.findall(r'([A-Za-z0-9._+-]+\.a)\(([A-Za-z0-9._+-]+\.o)\)', linker_map)))
    print('archive-member-references:', len(members))
    for archive, member in members:
        if archive not in VERIFY['FFMPEG_ARCHIVES']:
            print('runtime-member-reference:', archive, member)
    for source, version in sources:
        print('linked source:', source, version)
    verify_source_roundtrip(material, arch, digest, limits, output)
    # The source-only archive is retained for review; do not admit this
    # proof binary or any service image to distribution.


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('export', type=Path)
    parser.add_argument('closure', type=Path)
    parser.add_argument('arch', choices=('amd64', 'arm64'))
    parser.add_argument('--require-relink', action='store_true')
    parser.add_argument('--source-archive', type=Path)
    args = parser.parse_args()
    closure = json.loads(args.closure.read_text())
    verify(args.export, closure, args.arch, args.source_archive)
    if args.require_relink:
        verify_relink(args.export, closure, args.arch)
