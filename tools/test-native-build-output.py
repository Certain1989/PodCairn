#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import hashlib
import io
from pathlib import Path
import runpy
import subprocess
import tarfile
import tempfile
import unittest

EXTRACT = runpy.run_path(str(Path(__file__).with_name('native-build-output.py')))['extract']
COMPILER = runpy.run_path(str(Path(__file__).with_name('native-compiler.py')))
EXPECTED = {'podcairn': (0o555, 32), 'source/config.h': (0o444, 64)}


def archive(change=None, *, omit=False, append=b''):
    data = io.BytesIO()
    with tarfile.open(fileobj=data, mode='w', format=tarfile.USTAR_FORMAT) as tar:
        for index, (name, (mode, _)) in enumerate(EXPECTED.items()):
            if index == 1 and omit:
                break
            record = tarfile.TarInfo(name)
            record.mode = mode
            record.uid = record.gid = 65534
            record.size = 3
            if change and index == 0:
                change(record)
            tar.addfile(record, io.BytesIO(b'abc'))
    return io.BytesIO(data.getvalue() + append)


class BuildOutput(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.dest = Path(temp.name) / 'outputs'

    def test_extract_exact_members(self):
        self.assertEqual(EXTRACT(archive(), self.dest, EXPECTED), {
            key: {'sha256': hashlib.sha256(b'abc').hexdigest(), 'bytes': 3} for key in EXPECTED
        })
        self.assertEqual((self.dest/'source/config.h').read_bytes(), b'abc')
        self.assertEqual((self.dest/'podcairn').stat().st_mode & 0o777, 0o555)

    def test_refuse_invalid_paths_links_modes_and_ownership(self):
        for field, value in (('name', '../outside'), ('name', '/root/file'), ('name', 'source/config.h'),
                             ('type', tarfile.SYMTYPE), ('type', tarfile.LNKTYPE),
                             ('type', tarfile.FIFOTYPE), ('mode', 0o4755), ('uid', 0)):
            with self.subTest(field=field, value=value), self.assertRaises((ValueError, tarfile.TarError)):
                EXTRACT(archive(lambda item: setattr(item, field, value)), self.dest, EXPECTED)
            self.assertFalse(self.dest.exists())

    def test_refuse_missing_truncated_or_trailing_data(self):
        for malformed in (archive(omit=True), io.BytesIO(archive().getvalue()[:512]), archive(append=b'bad')):
            with self.subTest(size=len(malformed.getvalue())), self.assertRaises(ValueError):
                EXTRACT(malformed, self.dest, EXPECTED)
            self.assertFalse(self.dest.exists())

    def test_compiler_descriptor_controls_consume_the_limit_argument(self):
        script = COMPILER['CONTROLS']
        start = script.index('[ "$(ulimit -c)" = 0 ]') + len('[ "$(ulimit -c)" = 0 ]')
        end = script.index('[ "$(ulimit -f)" = 262144 ]')
        control = script[start:end] + '\n[ "$1" = / ]'
        for profile, limit in COMPILER['OPEN_FILES'].items():
            for actual, success in ((limit, True), (384, False)):
                with self.subTest(profile=profile, limit=limit, actual=actual):
                    result = subprocess.run(['/bin/bash', '-ec', f'ulimit -n {actual}\n'+control,
                                             'compiler', str(limit), '/'], capture_output=True, timeout=5)
                    self.assertEqual(result.returncode == 0, success)

    def test_existing_destination_is_unchanged(self):
        self.dest.mkdir()
        (self.dest / 'keep').write_bytes(b'old')
        with self.assertRaises(FileExistsError):
            EXTRACT(archive(), self.dest, EXPECTED)
        self.assertEqual((self.dest / 'keep').read_bytes(), b'old')


if __name__ == '__main__':
    unittest.main()
