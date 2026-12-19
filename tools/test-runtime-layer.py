#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic fixed runtime layer assembly, independent of native execution."""
import gzip
import hashlib
import io
import os
from pathlib import Path
import runpy
import struct
import tarfile
import tempfile
import unittest
from unittest.mock import patch

L = runpy.run_path(str(Path(__file__).with_name('runtime-layer.py')))
PIE = runpy.run_path(str(Path(__file__).with_name('test-debian-proof.py')))['elf']


def synthetic(machine):
    data = {name: b'synthetic fixture: ' + name.encode() for name in L['MODES']}
    data['podcairn'] = PIE(machine)
    data['podcairn-ffmpeg'] = PIE(machine)
    data['etc/passwd'] = b'nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n'
    data['licenses/ffmpeg/PodCairn-MIT'] = data['licenses/LICENSE']
    return data


def pins(data):
    return {name: 'sha256:' + hashlib.sha256(value).hexdigest() for name, value in data.items()}


def compressed(raw):
    with io.BytesIO() as b:
        with gzip.GzipFile(fileobj=b, filename='', mode='wb', mtime=0) as encoded:
            encoded.write(raw)
        return b.getvalue()


class RuntimeLayer(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name) / 'runtime'
        self.root.mkdir(mode=0o700)
        self.dest = Path(tmp.name) / 'output'
        self.dest.mkdir(mode=0o700)
        self.data = synthetic(62)
        for name in L['DIRS']:
            path = self.root / name
            path.mkdir(mode=0o755, parents=True, exist_ok=True)
            # Parents created implicitly by pathlib inherit the process umask;
            # synthetic fixtures must model the exact private runtime modes.
            path.chmod(0o755)
        for name, data in self.data.items():
            target = self.root / name
            target.write_bytes(data)
            target.chmod(L['MODES'][name])

    def assemble(self, arch='amd64', expected=None):
        root_fd = os.open(self.root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            out_fd = os.open(self.dest, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
            try:
                return L['assemble'](root_fd, out_fd, pins(self.data) if expected is None else expected, arch)
            finally:
                os.close(out_fd)
        finally:
            os.close(root_fd)

    def refuse(self, error=ValueError, **kwargs):
        with self.assertRaises(error):
            self.assemble(**kwargs)
        self.assertEqual(list(self.dest.iterdir()), [])

    def test_exact_repeatable_layer(self):
        first = self.assemble()
        path = self.dest / L['OUTPUT']
        content = path.read_bytes()
        self.assertEqual(first, {'digest': L['digest'](content), 'diff_id': L['digest'](gzip.decompress(content)), 'size': len(content)})
        self.assertEqual(path.stat().st_mode & 0o777, 0o400)
        self.assertEqual(path.stat().st_nlink, 1)
        # Independent inspection of both the canonical bytes and file payloads.
        with tarfile.open(fileobj=io.BytesIO(gzip.decompress(content)), mode='r:') as tar:
            self.assertEqual(tar.getnames(), L['NAMES'])
            self.assertEqual({m.name: tar.extractfile(m).read() for m in tar if m.isfile()}, self.data)
            self.assertTrue(all(m.uid == m.gid == m.mtime == 0 for m in tar.getmembers()))
        path.unlink()
        for p in self.root.rglob('*'):
            os.utime(p, (123456789, 123456789))
        self.assertEqual(first, self.assemble())
        self.assertEqual(content, path.read_bytes())

    def test_arm64_payload_and_digest(self):
        self.data = synthetic(183)
        for name in ('podcairn', 'podcairn-ffmpeg'):
            path = self.root / name
            path.chmod(0o755)
            path.write_bytes(self.data[name])
        result = self.assemble('arm64')
        with (self.dest / L['OUTPUT']).open('rb') as stream:
            self.assertEqual(L['verify_layer'](stream, pins(self.data), 'arm64', result['digest'], result['diff_id']), result)
            with self.assertRaises(ValueError):
                L['verify_layer'](stream, pins(self.data), 'amd64', result['digest'], result['diff_id'])

    def test_extra_and_missing_inventory(self):
        extra = self.root / 'extra'
        extra.touch()
        self.refuse()
        extra.unlink()
        (self.root / 'podcairn').unlink()
        self.refuse()

    def test_symbolic_link(self):
        path = self.root / 'podcairn'
        path.unlink()
        path.symlink_to(self.root / 'podcairn-ffmpeg')
        self.refuse()

    def test_hardlink(self):
        path = self.root / 'podcairn'
        path.unlink()
        os.link(self.root / 'podcairn-ffmpeg', path)
        self.refuse()

    def test_fifo(self):
        path = self.root / 'podcairn'
        path.unlink()
        os.mkfifo(path)
        self.refuse()

    def test_symlink_directory(self):
        root = self.root / 'etc'
        target = self.root.parent / 'other'
        root.rename(target)
        root.symlink_to(target, target_is_directory=True)
        self.refuse(OSError)

    def test_file_on_another_mount(self):
        # Containment is bound to the root's mount, not to st_dev, which
        # overlay filesystems report differently for directories and files.
        scope = L['write_tree'].__globals__
        real = scope['mount_id']
        def foreign(fd):
            value = real(fd)
            return value + 1 if not os.path.isdir('/proc/self/fd/' + str(fd)) else value
        with patch.dict(scope, mount_id=foreign):
            self.refuse()

    def test_directory_on_another_mount(self):
        scope = L['write_tree'].__globals__
        real = scope['mount_id']
        root = os.stat(self.root)
        def foreign(fd):
            info = os.fstat(fd)
            same = (info.st_dev, info.st_ino) == (root.st_dev, root.st_ino)
            return real(fd) if same or not os.path.isdir('/proc/self/fd/' + str(fd)) else real(fd) + 1
        with patch.dict(scope, mount_id=foreign):
            self.refuse()

    @unittest.skipUnless(os.geteuid() == 0 and os.path.exists('/bin/mount'), 'requires mount privileges')
    def test_bind_mounted_file(self):
        outside = self.root.parent / 'outside'
        outside.write_bytes(self.data['podcairn'])
        outside.chmod(0o755)
        target = self.root / 'podcairn'
        if os.system(f"mount --bind '{outside}' '{target}' 2>/dev/null") != 0:
            self.skipTest('bind mount unavailable')
        try:
            self.refuse()
        finally:
            os.system(f"umount '{target}'")

    def test_inappropriate_modes(self):
        path = self.root / 'podcairn'
        for mode in (0o4755, 0o775, 0o777, 0o644):
            path.chmod(mode)
            self.refuse()
        path.chmod(0o755)
        (self.root / 'etc').chmod(0o777)
        self.refuse()

    def test_no_clobber_regular_or_link(self):
        target = self.dest / L['OUTPUT']
        target.write_bytes(b'old')
        with self.assertRaises(FileExistsError):
            self.assemble()
        self.assertEqual(target.read_bytes(), b'old')
        self.assertEqual(list(self.dest.iterdir()), [target])
        target.unlink()
        outside = self.root.parent / 'outside'
        outside.write_bytes(b'preserve')
        target.symlink_to(outside)
        with self.assertRaises(FileExistsError):
            self.assemble()
        self.assertTrue(target.is_symlink())
        self.assertEqual(outside.read_bytes(), b'preserve')
        self.assertEqual(list(self.dest.iterdir()), [target])

    def test_private_output_only(self):
        self.dest.chmod(0o755)
        self.refuse()

    def test_pin_mismatch(self):
        (self.root / 'podcairn').write_bytes(b'wrong')
        self.refuse()

    def test_wrong_architecture_even_if_pinned(self):
        self.refuse(arch='arm64')

    def test_wrong_uid_even_if_pinned(self):
        self.data['etc/passwd'] = b'nobody:x:0:0:nobody:/nonexistent:/usr/sbin/nologin\n'
        (self.root / 'etc/passwd').write_bytes(self.data['etc/passwd'])
        self.refuse()

    def test_contract_cannot_extend_inventory(self):
        expected = pins(self.data)
        expected['extra'] = L['digest'](b'extra')
        self.refuse(expected=expected)

    def test_mutation_after_open(self):
        # Inject a pathname substitution immediately after the checked file
        # was opened. The bound descriptor may still refer to correct bytes;
        # replacement must nevertheless fail closed.
        original = L['HashReader'].read
        changed = False
        def mutate(reader, size):
            nonlocal changed
            data = original(reader, size)
            if not changed and reader.stream.name is not None:
                path = self.root / 'etc/passwd'
                moved = self.root / 'etc/old-passwd'
                path.rename(moved)
                path.write_bytes(self.data['etc/passwd'])
                moved.unlink()
                changed = True
            return data
        with patch.object(L['HashReader'], 'read', mutate):
            self.refuse()
        self.assertTrue(changed)

    def test_oversize_aggregate(self):
        # Exercise the actual bound, not an artificial small fixture limit.
        path = self.root / 'podcairn'
        with path.open('wb') as stream:
            stream.truncate(L['LIMIT'])
        self.refuse()

    def test_tampered_stream_rejected_even_with_recomputed_hash(self):
        result = self.assemble()
        original = (self.dest / L['OUTPUT']).read_bytes()
        raw = gzip.decompress(original)
        for invalid, diffid in ((original + original, result['diff_id']),
                                (original + b'\0', result['diff_id']),
                                (compressed(raw + bytes(tarfile.RECORDSIZE)), L['digest'](raw + bytes(tarfile.RECORDSIZE))),
                                (compressed(raw.replace(self.data['etc/passwd'], self.data['etc/passwd'].replace(b'65534', b'65533'))),
                                 L['digest'](raw.replace(self.data['etc/passwd'], self.data['etc/passwd'].replace(b'65534', b'65533'))))):
            with self.subTest(length=len(invalid)), self.assertRaises(ValueError):
                L['verify_layer'](io.BytesIO(invalid), pins(self.data), 'amd64', L['digest'](invalid), diffid)
        with self.assertRaises(ValueError):
            L['verify_layer'](io.BytesIO(original), pins(self.data), 'amd64', result['digest'], L['digest'](b'wrong'))

    def test_noncanonical_header_rejected_even_with_recomputed_hash(self):
        self.assemble()
        raw = bytearray(gzip.decompress((self.dest / L['OUTPUT']).read_bytes()))
        # First directory is root-owned. Change mtime and recompute the
        # standard checksum, then give verifier consistent digest identities.
        raw[136:148] = b'00000000001\0'
        raw[148:156] = b'        '
        raw[148:156] = ('%06o\0 ' % sum(raw[:512])).encode()
        invalid = compressed(raw)
        with self.assertRaises(ValueError):
            L['verify_layer'](io.BytesIO(invalid), pins(self.data), 'amd64', L['digest'](invalid), L['digest'](raw))


if __name__ == '__main__':
    unittest.main(verbosity=2)
