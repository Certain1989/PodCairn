#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic static PIE and corresponding source refusal controls."""
import contextlib
import hashlib
import io
import json
import os
import shutil
from pathlib import Path
import runpy
import struct
import subprocess
import tempfile
import unittest

proof = runpy.run_path(str(Path(__file__).with_name('debian-proof.py')))


def elf(machine, stack=6, relro=1, load=5, tags=((0x6ffffffb, 0x08000001), (0, 0))):
    start = 64 + 56 * 4
    length = 16 * len(tags)
    data = bytearray(start + length)
    data[:7] = b'\x7fELF\x02\x01\x01'
    struct.pack_into('<HH', data, 16, 3, machine)
    struct.pack_into('<Q', data, 32, 64)
    struct.pack_into('<HH', data, 54, 56, 4)
    for i, header in enumerate(((1, load, 0, 0, 0, len(data), len(data), 4096),
                                (2, 6, start, start, start, length, length, 8),
                                (0x6474e551, stack, 0, 0, 0, 0, 0, 16),
                                (0x6474e552, 4, start, start, start, length, relro, 1))):
        struct.pack_into('<IIQQQQQQ', data, 64 + i * 56, *header)
    for i, tag in enumerate(tags):
        struct.pack_into('<qQ', data, start + 16 * i, *tag)
    return bytes(data)


class StaticPIE(unittest.TestCase):
    def test_native_static_pie(self):
        for arch, machine in (('amd64', 62), ('arm64', 183)):
            proof['static_pie'](elf(machine), arch)

    def test_refuse_wrong_arch_and_hardening_defects(self):
        for data in (elf(183), elf(62, stack=7), elf(62, relro=0), elf(62, load=7),
                     elf(62, load=4), elf(62, tags=((1, 1), (0x6ffffffb, 0x08000000), (0, 0)))):
            with self.subTest(data=data), self.assertRaises(ValueError):
                proof['static_pie'](data, 'amd64')


class RecipientRelink(unittest.TestCase):
    def test_native_kernel_headers_in_actual_rebuild_entrypoint(self):
        # Stub source extraction and stop at configure, but exercise the real
        # script, native package listing and GCC -nostdinc preprocessing.
        # This catches a wrong --with-headers path before native compilation.
        script = Path(__file__).with_name('decoder') / 'relink-glibc.sh'
        version = subprocess.check_output(['dpkg-query', '-W', '-f=${source:Version}', 'libc6-dev'], text=True)
        multiarch = subprocess.check_output(['gcc', '-print-multiarch'], text=True).strip()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            material = root / 'material'; (material / 'tools/decoder').mkdir(parents=True)
            (material / 'tools/decoder/build.sh').touch()
            sources = root / 'sources'; sources.mkdir()
            (sources / ('glibc_' + version.split(':')[-1] + '.dsc')).touch()
            bin_dir = root / 'bin'; bin_dir.mkdir()
            extract = bin_dir / 'dpkg-source'
            extract.write_text(r'''#!/bin/bash
set -eu
[[ $1 == -x && -f $2 ]]
mkdir -p "$3/csu"
touch "$3/csu/libc-start.c"
cat > "$3/configure" <<'CONFIGURE'
#!/bin/bash
set -euo pipefail
headers=''
for arg in "$@"; do
    case "$arg" in --with-headers=*) headers=${arg#*=};; esac
done
[[ $headers == */headers && -d $headers ]]
[[ $(realpath "$headers/asm") == "$(realpath /usr/include/$(gcc -print-multiarch)/asm)" ]]
[[ $(realpath "$headers/linux") == "$(realpath /usr/include/linux)" ]]
[[ $(realpath "$headers/asm-generic") == "$(realpath /usr/include/asm-generic)" ]]
[[ $(find "$headers" -mindepth 1 -maxdepth 1 -printf '%f\n' | sort) == $'asm\nasm-generic\nlinux' ]]
{
    printf '#include <linux/errno.h>\n#include <asm/unistd.h>\n'
    if [[ $(dpkg --print-architecture) == amd64 ]]; then printf '#include <asm/prctl.h>\n'; fi
} | gcc -nostdinc -isystem "$(gcc -print-file-name=include)" -isystem "$headers" -E -x c - >/dev/null
printf 'configure kernel headers verified\n'
exit 73
CONFIGURE
chmod +x "$3/configure"
''')
            extract.chmod(0o755)
            env = dict(os.environ, PATH=str(bin_dir) + os.pathsep + os.environ['PATH'])
            def run(output):
                return subprocess.run(['bash', str(script), str(material), str(sources), str(output)],
                                      env=env, text=True, capture_output=True, timeout=30)
            result = run(root / 'output')
            self.assertEqual(result.returncode, 73, result.stderr + result.stdout)
            self.assertIn('Verified native Linux UAPI header view for ' + multiarch, result.stdout)
            self.assertIn('configure kernel headers verified', result.stdout)
            # Refuse a compiler targeting the wrong native multiarch tuple
            # before source extraction or configuring glibc.
            gcc = bin_dir / 'gcc'
            wrong = 'aarch64-linux-gnu' if multiarch == 'x86_64-linux-gnu' else 'x86_64-linux-gnu'
            gcc.write_text('#!/bin/sh\nprintf "%s\\n" ' + wrong + '\n')
            gcc.chmod(0o755)
            result = run(root / 'wrong-output')
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('Unsupported native kernel header architecture', result.stderr)
            self.assertNotIn('configure kernel headers verified', result.stdout)

    def test_actual_evidence_contract(self):
        marker = b'podcairn_recipient_libc_rebuild_v1'
        original = elf(62)
        changed = bytearray(original + marker)
        # Put the marker in the actual file-backed LOAD segment.
        struct.pack_into('<QQ', changed, 64 + 32, len(changed), len(changed))
        archive = b'!<arch>\n' + marker
        path = '/tmp/fixture/replacement/libc.a'
        version = '2.41-12+deb13u6'
        closure = {'packages': [{'source': 'glibc', 'source_version': version}]}
        with tempfile.TemporaryDirectory() as tmp, contextlib.redirect_stdout(io.StringIO()):
            root = Path(tmp)
            (root/'podcairn-ffmpeg').write_bytes(original)
            replacement = root/'relink'; replacement.mkdir()
            files = {'podcairn-ffmpeg': changed, 'libc.a': archive,
                     'libc-path': path.encode(), 'libc-sha256': hashlib.sha256(archive).hexdigest().encode(),
                     'glibc-version': version.encode(), 'libc-start.c': marker,
                     'ffmpeg-link.map': ('LOAD '+path+'\n').encode()}
            for name, data in files.items():
                (replacement/name).write_bytes(data)
            proof['verify_relink'](root, closure, 'amd64')
            for name, data in (('podcairn-ffmpeg', original),
                               ('podcairn-ffmpeg', original + marker),
                               ('ffmpeg-link.map', ('LOAD '+path+'\nLOAD /usr/lib/libc.a\n').encode()),
                               ('ffmpeg-link.map', ('LOAD '+path+'\nLOAD libc.a\n').encode()),
                               ('libc.a', archive+b'changed'), ('libc-start.c', b'unchanged'),
                               ('glibc-version', b'2.42')):
                with self.subTest(name=name, data=data):
                    (replacement/name).write_bytes(data)
                    with self.assertRaises(ValueError):
                        proof['verify_relink'](root, closure, 'amd64')
                    (replacement/name).write_bytes(files[name])


class LinkedSources(unittest.TestCase):
    def setUp(self):
        self.inputs = [('libc.a', 'libc6-dev', 'glibc'), ('rcrt1.o', 'libc6-dev', 'glibc'),
                       ('libgcc.a', 'libgcc-14-dev', 'gcc-14')]
        self.rows = '\n'.join('\t'.join(('a'*64, '/usr/lib/'+name, pkg+':amd64', 'amd64', '1', source, '1'))
                              for name, pkg, source in self.inputs)
        self.map = '\n'.join('LOAD '+name for name in sorted(proof['VERIFY']['FFMPEG_ARCHIVES'])) + '\n' + '\n'.join(
            'LOAD /usr/lib/'+name for name, _, _ in self.inputs)
        self.closure = {'architecture': 'amd64', 'role': 'native', 'packages': [
            {'name': pkg, 'architecture': 'amd64', 'version': '1', 'source': src, 'source_version': '1'}
            for _, pkg, src in self.inputs]}

    def test_bound_linked_source_identities(self):
        self.assertEqual(proof['linked_sources'](self.rows, self.closure, self.map, 'amd64'), [('gcc-14', '1'), ('glibc', '1')])

    def test_refuse_changed_owner_and_incomplete_link_map(self):
        for rows, mapping in ((self.rows.replace('glibc\t1', 'glibc\t2'), self.map),
                              (self.rows.replace('libc6-dev:amd64', 'libc6-dev:arm64'), self.map),
                              (self.rows + '\n' + self.rows.splitlines()[0], self.map),
                              (self.rows, self.map+'\nLOAD /usr/lib/libextra.a'),
                              (self.rows, self.map.replace('/usr/lib/libc.a', '/usr/lib/other/libc.a')),
                              ('\n'.join(self.rows.splitlines()[1:]), self.map)):
            with self.subTest(rows=rows, mapping=mapping), self.assertRaises(ValueError):
                proof['linked_sources'](rows, self.closure, mapping, 'amd64')

    def test_source_bytes_bound_to_authenticated_inventory(self):
        linked = [('glibc', '1'), ('gcc-14', '1')]
        self.closure['sources'] = [{'name': name, 'version': version, 'files': {name+'.dsc': {
            'bytes': len(name), 'sha256': hashlib.sha256(name.encode()).hexdigest()}}} for name, version in linked]
        with tempfile.TemporaryDirectory() as tmp, contextlib.redirect_stdout(io.StringIO()):
            directory = Path(tmp)
            for name, _ in linked:
                (directory/(name+'.dsc')).write_text(name)
            proof['verify_sources'](directory, self.closure, linked)
            path = directory/'glibc.dsc'
            path.write_text('other')
            with self.assertRaisesRegex(ValueError, 'digest mismatch'):
                proof['verify_sources'](directory, self.closure, linked)
            path.unlink()
            with self.assertRaisesRegex(ValueError, 'incomplete'):
                proof['verify_sources'](directory, self.closure, linked)


    def test_recipient_material_matches_actual_build(self):
        linked = [('glibc', '1'), ('gcc-14', '1')]
        self.closure['sources'] = [{'name': name, 'version': version, 'files': {name+'.dsc': {
            'bytes': len(name), 'sha256': hashlib.sha256(name.encode()).hexdigest()}}} for name, version in linked]
        root = Path(__file__).resolve().parent
        with tempfile.TemporaryDirectory() as tmp, contextlib.redirect_stdout(io.StringIO()):
            material = Path(tmp)/'material'; material.mkdir()
            debian = material/'debian'; debian.mkdir()
            (debian/'package-closure.json').write_text(json.dumps(self.closure))
            (debian/'linked-inputs.tsv').write_text(self.rows)
            sources = debian/'sources'; sources.mkdir()
            for name, _ in linked:
                (sources/(name+'.dsc')).write_text(name)
            notices = debian/'package-notices'; notices.mkdir()
            for name in ('libc6-dev', 'libgcc-14-dev'):
                (notices/(name+'.copyright')).write_text('synthetic notice')
            licenses = debian/'licenses'; licenses.mkdir()
            for name in ('GPL-2', 'GPL-3', 'LGPL-2.1', 'LGPL-3'):
                (licenses/name).write_text('synthetic license text')
            shutil.copyfile(root/'debian-inputs.json', debian/'snapshot.json')
            generated = Path(tmp)/'inputs'
            runpy.run_path(str(root/'debian-inputs.py'))['materialize'](root/'debian-inputs.json', 'amd64', generated)
            for name in ('snapshot.sources', 'inrelease.sha256', 'keyring.sha256'):
                shutil.copyfile(generated/name, debian/name)
            (material/'tools/decoder').mkdir(parents=True)
            for name in ('debian-inputs.py', 'debian-inventory.py', 'debian-provision.sh',
                         'debian-link-inputs.sh', 'debian-source-material.sh'):
                shutil.copyfile(root/name, material/'tools'/name)
            for name in ('build.sh', 'ffmpeg.patch', 'sandbox.h', 'relink-glibc.sh', 'RECIPIENT-REBUILD.md'):
                shutil.copyfile(root/'decoder'/name, material/'tools/decoder'/name)
            shutil.copyfile(root.parent/'LICENSE', material/'LICENSE')
            def verify():
                proof['verify_recipient_material'](material, self.closure, self.rows, linked, 'amd64')
            verify()
            for path in (debian/'snapshot.sources', debian/'package-closure.json',
                         sources/'glibc.dsc', material/'tools/decoder/relink-glibc.sh'):
                data = path.read_bytes(); path.write_bytes(data+b'changed')
                with self.subTest(path=path), self.assertRaises(ValueError):
                    verify()
                path.write_bytes(data)
            (notices/'libc6-dev.copyright').unlink()
            with self.assertRaisesRegex(ValueError, 'notices'):
                verify()


if __name__ == '__main__':
    unittest.main()
