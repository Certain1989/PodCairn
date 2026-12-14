#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind native producer inputs to this workflow attempt; assemble without rebuilding."""
import argparse
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import tarfile
import zlib
import io

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]

def module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result

oci = module('oci', HERE.parent / 'inspect-oci.py')
verify = module('decoder_verify', HERE / 'verify-artifacts.py')
consumer = module('component_consumer', HERE / 'component-consumer.py')
ARCHES = ('amd64', 'arm64')
FIELDS = {'revision', 'run', 'attempt', 'arch', 'index', 'archive_sha256', 'decoder_sha256', 'builder_fingerprint', 'source_sha256'}
MAX_SOURCE = 32 * 1024 * 1024


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def file_bytes(path, limit):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and 0 < info.st_size <= limit,
            'missing, linked or oversized producer file')
    return path.read_bytes()


def hash_file(path, limit):
    return hashlib.sha256(file_bytes(path, limit)).hexdigest()


def canonical(value):
    return json.dumps(value, separators=(',', ':'), sort_keys=True).encode()


def context(revision, run, attempt):
    require(re.fullmatch(r'[a-f0-9]{40}', revision) and re.fullmatch(r'[1-9][0-9]{0,19}', run)
            and re.fullmatch(r'[1-9][0-9]{0,8}', attempt), 'invalid native producer identity')


def check_receipt(item, arch, revision, run, attempt):
    context(revision, run, attempt)
    require(arch in ARCHES and type(item) is dict and set(item) == FIELDS and
            (item['arch'], item['revision'], item['run'], item['attempt']) == (arch, revision, run, attempt),
            'native producer identity mismatch')
    for key in ('archive_sha256', 'decoder_sha256', 'builder_fingerprint', 'source_sha256'):
        require(isinstance(item[key], str) and re.fullmatch(r'[a-f0-9]{64}', item[key]), 'invalid producer digest')
    require(isinstance(item['index'], str) and re.fullmatch(r'sha256:[a-f0-9]{64}', item['index']), 'invalid producer index')
    return item


def receipt(directory, arch, revision, run, attempt):
    return check_receipt(oci.decode(file_bytes(directory / 'native.json', 4096)), arch, revision, run, attempt)


def source_package(export, dest):
    # Native export was verified before this function. Do not copy test binaries,
    # compiler logs, environment or worktree content into the source attachment.
    source = export / 'corresponding-source'
    with tarfile.open(dest, 'x:gz', format=tarfile.USTAR_FORMAT) as tar:
        for path in sorted(source.rglob('*')):
            if path.is_dir() and not path.is_symlink():
                continue
            data = file_bytes(path, verify.MAX_FILE)
            name = path.relative_to(source).as_posix()
            info = tarfile.TarInfo(name)
            info.mode = 0o644
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    require(dest.stat().st_size <= MAX_SOURCE, 'oversize decoder source package')


def check_source(path, decoder_digest, arch, source=ROOT, *, include_members=False, include_contents=False):
    # Validate the exact pinned source and recipe inside the package and bind it
    # to the binary. Never extract paths from a downloaded archive.
    raw = file_bytes(path, MAX_SOURCE)
    expected = set(verify.SOURCE) | {'LICENSE', 'configure-arguments', 'configure-summary',
        'binary-sha256', 'config.h', 'config_components.h', 'ffmpeg-link.map', 'elf-inventory',
        'compiler-version', 'linker-version', 'config.mak', 'installed-apks', 'native-inputs'}
    expected |= {'tools/decoder/' + name for name in verify.RECIPE}
    expected |= set(verify.BUILDER_RECIPE)
    files = {}
    total = 0
    decoder = zlib.decompressobj(wbits=31)
    decoded = decoder.decompress(raw, 64 * 1024 * 1024 + 1)
    require(decoder.eof and not decoder.unused_data and not decoder.unconsumed_tail
            and len(decoded) <= 64 * 1024 * 1024, 'invalid or oversized decoder source stream')
    with tarfile.open(fileobj=io.BytesIO(decoded), mode='r:') as tar:
        for name, member in oci.checked_members(tar):
            require(member.isfile() and member.name in expected and member.name not in files
                    and not member.pax_headers and not member.linkname and member.mode == 0o644
                    and 0 < member.size <= verify.MAX_FILE, 'unexpected decoder source member')
            total += member.size
            require(total <= 64 * 1024 * 1024, 'oversize expanded decoder source')
            oci.member_metadata(member, 0o644)
            files[name] = tar.extractfile(member).read()
    require(set(files) == expected, 'incomplete decoder source package')
    for name, pin in verify.SOURCE.items():
        require(hashlib.sha256(files[name]).hexdigest() == pin, 'decoder upstream source mismatch')
    for name in verify.RECIPE:
        key = 'tools/decoder/' + name
        require(files[key] == file_bytes(source / key, verify.MAX_FILE), 'decoder source recipe mismatch')
    for name in verify.BUILDER_RECIPE:
        require(files[name] == file_bytes(source / name, verify.MAX_FILE), 'decoder builder recipe mismatch')
    require(files['LICENSE'] == file_bytes(source / 'LICENSE', verify.MAX_FILE), 'source licence mismatch')
    require(files['binary-sha256'] == (decoder_digest + '  podcairn-ffmpeg\n').encode(), 'decoder source binary mismatch')
    verify.check_build_material({name: files[name] for name in
        ('config.h', 'config_components.h', 'configure-summary', 'installed-apks')}
        | {'apks.lock': files['tools/decoder/apks.lock']}, arch)
    verify.check_native_inputs(files['native-inputs'], files['ffmpeg-link.map'], arch, source)
    digest = hashlib.sha256(raw).hexdigest()
    if include_contents:
        return digest, files
    if include_members:
        return digest, {name: hashlib.sha256(data).hexdigest() for name, data in sorted(files.items())}
    return digest


def record(directory, export, arch, index, fingerprint, revision, run, attempt, origin, source=ROOT):
    context(revision, run, attempt)
    digest = verify.verify(export, arch, source)
    evidence = {}
    archive = directory / 'platform.oci.tar'
    oci.inspect(archive, index, revision, source, origin=origin, native=arch, evidence=evidence)
    require(evidence[arch]['decoder'] == 'sha256:' + digest, 'export does not match candidate decoder')
    package = directory / 'ffmpeg-source.tar.gz'
    source_package(export, package)
    item = check_receipt({'arch': arch, 'revision': revision, 'run': run, 'attempt': attempt,
        'index': index, 'archive_sha256': hash_file(archive, oci.LIMIT), 'decoder_sha256': digest,
        'builder_fingerprint': fingerprint, 'source_sha256': check_source(package, digest, arch, source)}, arch, revision, run, attempt)
    with (directory / 'native.json').open('xb') as f:
        f.write(canonical(item) + b'\n')
    print('Native artifact receipt binds image, decoder, source package and builder to this attempt')


def install_test(directory, dest, revision, run, attempt):
    require(directory.is_dir() and not directory.is_symlink(), 'invalid test decoder directory')
    item = receipt(directory, 'amd64', revision, run, attempt)
    require({p.name for p in directory.iterdir()} == {'native.json', 'podcairn-ffmpeg'}, 'unexpected test decoder files')
    data = file_bytes(directory / 'podcairn-ffmpeg', verify.MAX_FILE)
    verify.static_elf(data, 'amd64')
    require(hashlib.sha256(data).hexdigest() == item['decoder_sha256'], 'test decoder digest mismatch')
    # GitHub artifact ZIPs do not preserve executable modes. Install only the
    # verified bytes to a fresh runner-local file; never modify /podcairn-ffmpeg.
    with dest.open('xb') as f:
        f.write(data)
    dest.chmod(0o500)


def install_pinned_test(directory, dest, arch='amd64', lock=consumer.DEFAULT_LOCK):
    require(arch in ARCHES and directory.is_dir() and not directory.is_symlink(),
            'invalid admitted component test directory')
    manifest_path = directory / 'component.json'
    manifest_raw = file_bytes(manifest_path, 1024 * 1024)
    manifest = oci.decode(manifest_raw)
    pin = consumer.pin_for(lock, arch)
    require(hashlib.sha256(manifest_raw).hexdigest() == pin['manifest_sha256'],
            'test decoder component manifest differs from admitted pin')
    expected = manifest.get('files', {}).get('podcairn-ffmpeg') if type(manifest) is dict else None
    require(type(manifest) is dict and manifest.get('schema') == 'org.podcairn.decoder-component'
            and manifest.get('schema_version') == 2
            and manifest.get('component', {}).get('architecture') == arch
            and type(expected) is dict and set(expected) == {'sha256', 'size', 'mode'}
            and expected['mode'] == '0555', 'invalid admitted test component manifest')
    data = file_bytes(directory / 'podcairn-ffmpeg', verify.MAX_FILE)
    require(len(data) == expected['size'] and hashlib.sha256(data).hexdigest() == expected['sha256'],
            'test decoder bytes differ from admitted component manifest')
    verify.static_elf(data, arch)
    notices = manifest.get('notices')
    require(type(notices) is list and notices and notices == sorted(set(notices)),
            'invalid admitted component notice inventory')
    notice_root = directory / 'notices'
    actual_files = {p.relative_to(directory).as_posix() for p in directory.rglob('*') if p.is_file()}
    actual_notices = {name for name in actual_files if name.startswith('notices/')}
    require(actual_files == {'component.json', 'podcairn-ffmpeg'} | set(notices),
            'unexpected admitted component test files')
    require(notice_root.is_dir() and not notice_root.is_symlink() and actual_notices == set(notices),
            'test decoder component notices differ from manifest')
    for name in notices:
        path = directory / name
        row = manifest['files'].get(name)
        require(path.is_file() and not path.is_symlink() and type(row) is dict
                and hashlib.sha256(file_bytes(path, verify.MAX_FILE)).hexdigest() == row.get('sha256')
                and path.stat().st_size == row.get('size'),
                'admitted component notice bytes differ from manifest')
    require(not dest.exists() and not dest.is_symlink(), 'test decoder destination already exists')
    with dest.open('xb') as output:
        output.write(data)
    dest.chmod(0o500)


def merge(directories, output, revision, run, attempt, origin, source=ROOT):
    context(revision, run, attempt)
    blobs, descriptors, items = {}, [], {}
    created = []
    for arch in ARCHES:
        directory = directories / arch
        require(directory.is_dir() and not directory.is_symlink()
                and {p.name for p in directory.iterdir()} == {'native.json', 'platform.oci.tar', 'ffmpeg-source.tar.gz'},
                'unexpected native artifact inventory')
        item = receipt(directory, arch, revision, run, attempt)
        archive = directory / 'platform.oci.tar'
        require(hash_file(archive, oci.LIMIT) == item['archive_sha256'], 'native archive digest mismatch')
        require(check_source(directory / 'ffmpeg-source.tar.gz', item['decoder_sha256'], arch, source) == item['source_sha256'],
                'native source digest mismatch')
        evidence, layout = {}, {}
        oci.inspect(archive, item['index'], revision, source, origin=origin, native=arch, evidence=evidence, layout=layout)
        require(evidence[arch]['decoder'] == 'sha256:' + item['decoder_sha256'], 'native decoder receipt mismatch')
        descriptors.extend(layout['descriptors'])
        created.append(layout['outer']['annotations']['org.opencontainers.image.created'])
        # Only the outer index changes. Preserve all platform manifests,
        # attestations, configs and layers byte-for-byte, deduplicating blobs.
        for name, data in layout['entries'].items():
            if not name.startswith('blobs/') or name == 'blobs/sha256/' + item['index'][7:]:
                continue
            require(name not in blobs or blobs[name] == data, 'conflicting content-addressed blobs')
            blobs[name] = data
        items[arch] = item
    raw = canonical({'schemaVersion': 2, 'mediaType': oci.INDEX, 'manifests': descriptors})
    index = oci.digest(raw)
    blobs['blobs/sha256/' + index[7:]] = raw
    outer = {'mediaType': oci.INDEX, 'digest': index, 'size': len(raw), 'annotations': {
        'io.containerd.image.name': 'docker.io/library/podcairn:candidate',
        'org.opencontainers.image.created': max(created), 'org.opencontainers.image.ref.name': 'candidate'}}
    files = {'index.json': canonical({'schemaVersion': 2, 'mediaType': oci.INDEX, 'manifests': [outer]}),
             'oci-layout': canonical({'imageLayoutVersion': '1.0.0'}), **blobs}
    require(sum(len(data) for data in files.values()) + 1024 * (len(files) + 10) <= oci.LIMIT,
            'oversize merged OCI candidate')
    with tarfile.open(output, 'x:', format=tarfile.USTAR_FORMAT) as tar:
        for name, data in sorted(files.items()):
            info = tarfile.TarInfo(name)
            info.mode = 0o644 if name == 'index.json' else 0o444
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    evidence = {}
    oci.inspect(output, index, revision, source, origin=origin, evidence=evidence)
    for arch in ARCHES:
        require(evidence[arch]['decoder'] == 'sha256:' + items[arch]['decoder_sha256'], 'assembled decoder mismatch')
    return index, {arch: items[arch]['builder_fingerprint'] for arch in ARCHES}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=('record', 'install-test', 'install-pinned-test', 'merge'))
    parser.add_argument('directory', type=Path)
    parser.add_argument('output', type=Path)
    parser.add_argument('--arch', choices=ARCHES)
    parser.add_argument('--index')
    parser.add_argument('--fingerprint')
    args = parser.parse_args()
    revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=ROOT, text=True).strip()
    run, attempt = os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT']
    origin = subprocess.check_output(['git', 'remote', 'get-url', 'origin'], cwd=ROOT, text=True).strip().removesuffix('.git')
    if args.mode == 'record':
        record(args.directory, args.output, args.arch, args.index, args.fingerprint, revision, run, attempt, origin)
    elif args.mode == 'install-test':
        install_test(args.directory, args.output, revision, run, attempt)
    elif args.mode == 'install-pinned-test':
        install_pinned_test(args.directory, args.output)
    else:
        index, fingerprints = merge(args.directory, args.output, revision, run, attempt, origin)
        # Use fixed keys and validated values only, never raw build metadata.
        with open(os.environ['GITHUB_OUTPUT'], 'a', encoding='ascii') as f:
            f.write(f'index={index}\nbuilder-fingerprint={canonical(fingerprints).decode()}\n')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError, zlib.error, subprocess.SubprocessError) as error:
        raise SystemExit(f'native handoff verification failed ({type(error).__name__})') from None
