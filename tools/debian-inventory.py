#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind installed Debian package/source identities to APT-authenticated records."""
import argparse
import json
from pathlib import Path
import re

HEX = re.compile(r'[0-9a-f]{64}\Z')
NAME = re.compile(r'[a-z0-9][a-z0-9+.-]*\Z')
VERSION = re.compile(r'[0-9][0-9A-Za-z.+:~\-]*\Z')
LIMIT = 64 * 1024 * 1024


def require(ok, message):
    if not ok:
        raise ValueError(message)


def read(path):
    require(path.is_file() and not path.is_symlink() and path.stat().st_size <= LIMIT, 'invalid inventory evidence')
    return path.read_text(encoding='utf-8')


def records(text):
    # APT, not this parser, resolves dependencies and authenticates metadata.
    record = {}
    key = None
    for line in text.splitlines():
        if not line:
            if record:
                yield record
                record = {}
                key = None
        elif line.startswith((' ', '\t')):
            require(key is not None, 'orphan Debian control continuation')
            record[key] += '\n' + line.strip()
        else:
            key, sep, value = line.partition(':')
            require(sep and re.fullmatch(r'[A-Za-z0-9-]+', key) and key not in record, 'invalid Debian control record')
            record[key] = value.strip()
    if record:
        yield record


def installed(text, arch):
    result = {}
    for row in text.splitlines():
        parts = row.split('\t')
        require(len(parts) == 5, 'invalid installed package row')
        qualified, architecture, version, source, source_version = parts
        name, sep, suffix = qualified.partition(':')
        require(NAME.fullmatch(name) and (not sep or suffix == architecture) and architecture in (arch, 'all') and
                VERSION.fullmatch(version) and NAME.fullmatch(source) and VERSION.fullmatch(source_version),
                'invalid installed package identity')
        key = (name, architecture)
        require(key not in result, 'duplicate installed package')
        result[key] = (version, source, source_version)
    require(result, 'empty installed inventory')
    return result


def binary_records(text):
    result = {}
    for p in records(text):
        # dpkg status records do not carry archive checksums. They are never
        # sufficient provenance even if a package is present in the base image.
        if not p.get('Filename') or not p.get('SHA256'):
            continue
        key = (p['Package'], p['Architecture'], p['Version'])
        source = p.get('Source', p['Package'])
        match = re.fullmatch(r'([a-z0-9][a-z0-9+.-]*)(?: \(([^()]+)\))?', source)
        require(match and VERSION.fullmatch(match[2] or p['Version']), 'invalid binary source identity')
        require(HEX.fullmatch(p['SHA256']) and p['Size'].isdigit() and 0 < int(p['Size']) <= LIMIT * 16 and
                p['Filename'].startswith(('pool/main/', 'pool/updates/main/')) and '..' not in p['Filename'].split('/') and
                re.fullmatch(r'[A-Za-z0-9+._/~-]+', p['Filename']), 'invalid signed binary metadata')
        value = {'source': match[1], 'source_version': match[2] or p['Version'],
                 'sha256': p['SHA256'], 'bytes': int(p['Size'])}
        if key in result:
            previous = result[key]
            require({k: v for k, v in previous.items() if k != 'filenames'} == value, 'ambiguous signed package bytes')
            value['filenames'] = sorted(set(previous['filenames'] + [p['Filename']]))
        else:
            value['filenames'] = [p['Filename']]
        result[key] = value
    return result


def source_records(text):
    result = {}
    for p in records(text):
        key = (p['Package'], p['Version'])
        require(NAME.fullmatch(key[0]) and VERSION.fullmatch(key[1]) and
                p['Directory'].startswith(('pool/main/', 'pool/updates/main/')) and '..' not in p['Directory'].split('/') and
                re.fullmatch(r'[A-Za-z0-9+._/~-]+', p['Directory']), 'invalid signed source identity')
        files = {}
        for line in p['Checksums-Sha256'].splitlines():
            if not line:
                continue
            parts = line.split()
            require(len(parts) == 3, 'invalid signed source checksum')
            digest, size, name = parts
            require(HEX.fullmatch(digest) and size.isdigit() and 0 < int(size) <= LIMIT * 16 and
                    re.fullmatch(r'[A-Za-z0-9+._~-]+', name) and name not in ('.', '..') and name not in files,
                    'invalid signed source file')
            files[name] = {'sha256': digest, 'bytes': int(size)}
        require(files and sum(n.endswith('.dsc') for n in files) == 1, 'source descriptor missing')
        value = {'directories': [p['Directory']], 'files': files}
        if key in result:
            require(result[key]['files'] == files, 'ambiguous signed source bytes')
            value['directories'] = sorted(set(result[key]['directories'] + [p['Directory']]))
        result[key] = value
    return result


def inventory(directory, arch, role):
    require(arch in ('amd64', 'arm64') and role in ('native', 'go'), 'invalid builder identity')
    require(set(p.name for p in directory.iterdir()) == {'before.tsv', 'installed.tsv', 'downloads.tsv', 'binary-index.txt', 'source-index.txt'},
            'unexpected inventory evidence files')
    before = installed(read(directory / 'before.tsv'), arch)
    after = installed(read(directory / 'installed.tsv'), arch)
    require(set(before) <= set(after), 'preinstalled package removed')
    binaries = binary_records(read(directory / 'binary-index.txt'))
    sources = source_records(read(directory / 'source-index.txt'))
    downloads = {}
    for line in read(directory / 'downloads.tsv').splitlines():
        parts = line.split('\t')
        require(len(parts) == 5, 'invalid download row')
        name, architecture, version, digest, size = parts
        key = (name, architecture, version)
        require(key not in downloads and HEX.fullmatch(digest) and size.isdigit(), 'invalid download identity')
        downloads[key] = (digest, int(size))
    expected_downloads = {(*key, info[0]) for key, info in after.items() if key not in before or before[key] != info}
    # APT may download a package already installed at the same version; do not
    # admit foreign downloads or allow a changed installed package without bytes.
    require(expected_downloads <= set(downloads) <= {(*key, info[0]) for key, info in after.items()}, 'incomplete or unexpected downloaded closure')
    packages = []
    used_sources = {}
    for (name, architecture), (version, source, source_version) in sorted(after.items()):
        key = (name, architecture, version)
        require(key in binaries, 'installed package absent from signed snapshot: ' + name)
        p = binaries[key]
        require((source, source_version) == (p['source'], p['source_version']), 'installed source identity mismatch')
        require((source, source_version) in sources, 'installed source absent from signed snapshot: ' + source)
        if key in downloads:
            require(downloads[key] == (p['sha256'], p['bytes']), 'downloaded package digest/size mismatch: ' + name)
        used_sources[(source, source_version)] = sources[(source, source_version)]
        packages.append({'name': name, 'architecture': architecture, 'version': version, **p})
    return {'architecture': arch, 'role': role, 'packages': packages,
            'sources': [{'name': k[0], 'version': k[1], **v} for k, v in sorted(used_sources.items())]}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('directory', type=Path)
    parser.add_argument('architecture', choices=('amd64', 'arm64'))
    parser.add_argument('role', choices=('native', 'go'))
    parser.add_argument('output', type=Path)
    args = parser.parse_args()
    result = inventory(args.directory, args.architecture, args.role)
    with args.output.open('x') as out:
        json.dump(result, out, sort_keys=True, indent=2)
        out.write('\n')
