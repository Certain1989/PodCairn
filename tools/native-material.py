#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Assemble fixed native runtime and corresponding-source inputs for verification."""
import hashlib
import json
from pathlib import Path
import runpy
import shutil

HERE = Path(__file__).resolve().parent
REPO = HERE.parent
LAYER = runpy.run_path(str(HERE/'runtime-layer.py'))
PROOF = LAYER['PROOF']
PLAN = runpy.run_path(str(HERE/'normal-native-inputs.py'))
require = LAYER['require']
PASSWD = b'nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n'


def copy_regular(source, dest, mode, limit=64*1024*1024):
    info = source.lstat()
    require(source.is_file() and not source.is_symlink() and info.st_nlink == 1
            and 0 < info.st_size <= limit, 'invalid fixed native material file')
    with source.open('rb') as src, dest.open('xb') as out:
        shutil.copyfileobj(src, out, length=1024*1024)
    require(dest.stat().st_size == info.st_size, 'native material extent changed during copy')
    dest.chmod(mode)


def source_tree(compiled, plan, ffmpeg, debian, material, snapshot_files):
    closure = PLAN['native_closure'](plan)
    arch = closure['architecture']
    linked_path = compiled/'linked-inputs.tsv'
    linked = linked_path.read_text(encoding='ascii')
    linker_map = (compiled/'material/ffmpeg-link.map').read_text(encoding='ascii')
    sources = PROOF['linked_sources'](linked, closure, linker_map, arch)
    PROOF['verify_sources'](debian, closure, sources)
    material.mkdir(mode=0o755)
    try:
        for name, digest in PROOF['VERIFY']['SOURCE'].items():
            copy_regular(ffmpeg/name, material/name, 0o444)
            require(PROOF['VERIFY']['sha'](PROOF['regular'](material/name)) == digest,
                    'FFmpeg source differs from the verified lock')
        for name in ('binary-sha256', 'compiler-version', 'config.h', 'config_components.h',
                     'config.mak', 'configure-arguments', 'configure-summary', 'elf-inventory',
                     'ffmpeg-link.map', 'linker-version'):
            copy_regular(compiled/'material'/name, material/name, 0o444)
        copy_regular(REPO/'LICENSE', material/'LICENSE', 0o444)
        for group, names in (
            ('tools', ('debian-inputs.py', 'debian-inventory.py', 'debian-provision.sh',
                       'debian-link-inputs.sh', 'debian-source-material.sh')),
            ('tools/decoder', ('build.sh', 'ffmpeg.patch', 'sandbox.h', 'relink-glibc.sh', 'RECIPIENT-REBUILD.md')),
        ):
            target = material/group
            target.mkdir(mode=0o755, exist_ok=True)
            for name in names:
                copy_regular(REPO/group/name, target/name, 0o444)
        source = material/'debian'
        source.mkdir(mode=0o755)
        with (source/'package-closure.json').open('x', encoding='ascii') as out:
            json.dump(closure, out, sort_keys=True, indent=2)
            out.write('\n')
        copy_regular(linked_path, source/'linked-inputs.tsv', 0o444)
        copy_regular(HERE/'debian-inputs.json', source/'snapshot.json', 0o444)
        for name in ('snapshot.sources', 'inrelease.sha256', 'keyring.sha256'):
            copy_regular(snapshot_files/name, source/name, 0o444)
        for group, names in (
            ('package-notices', [name for name in PROOF['DEBIAN_NOTICES'] if name.endswith('.copyright')]),
            ('licenses', [name for name in PROOF['DEBIAN_NOTICES'] if not name.endswith('.copyright')]),
        ):
            target = source/group
            target.mkdir(mode=0o755)
            for name in names:
                copy_regular(compiled/'notices'/('debian-'+name), target/name, 0o444)
        target = source/'sources'
        target.mkdir(mode=0o755)
        for member in sorted(debian.iterdir()):
            copy_regular(member, target/member.name, 0o444, PROOF['SOURCE_FILE_LIMIT'])
        return closure
    except BaseException:
        shutil.rmtree(material)
        raise


def runtime_tree(compiled, root, arch):
    for name in ('podcairn-ffmpeg', 'sandbox-test', 'descriptor-test'):
        PROOF['static_pie'](PROOF['regular'](compiled/name), arch)
    PROOF['VERIFY']['static_elf'](PROOF['regular'](compiled/'podcairn'), arch)
    root.mkdir(mode=0o700)
    try:
        for directory in sorted(LAYER['DIRS']):
            (root/directory).mkdir(mode=0o755)
        with (root/'etc/passwd').open('xb') as out:
            out.write(PASSWD)
        (root/'etc/passwd').chmod(0o644)
        for name, source in (
            ('podcairn', compiled/'podcairn'),
            ('podcairn-ffmpeg', compiled/'podcairn-ffmpeg'),
            ('etc/ssl/certs/ca-certificates.crt', compiled/'ca-certificates.crt'),
            ('licenses/LICENSE', REPO/'LICENSE'),
            ('licenses/THIRD_PARTY_NOTICES.md', REPO/'THIRD_PARTY_NOTICES.md'),
        ):
            copy_regular(source, root/name, LAYER['MODES'][name])
        for name in PROOF['VERIFY']['NOTICES'] + tuple('debian-'+n for n in PROOF['DEBIAN_NOTICES']):
            target = 'licenses/ffmpeg/'+name
            copy_regular(compiled/'notices'/name, root/target, LAYER['MODES'][target])
        pins = {}
        for file in LAYER['MODES']:
            with (root/file).open('rb') as data:
                pins[file] = 'sha256:' + hashlib.file_digest(data, 'sha256').hexdigest()
        LAYER['input_contract'](pins, arch)
        return pins
    except BaseException:
        shutil.rmtree(root)
        raise
