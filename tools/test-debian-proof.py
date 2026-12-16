#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic static PIE and corresponding source refusal controls."""
import contextlib
import hashlib
import io
from pathlib import Path
import runpy
import struct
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


if __name__ == '__main__':
    unittest.main()
