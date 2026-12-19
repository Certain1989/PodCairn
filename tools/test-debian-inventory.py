#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import importlib.util
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('debian_inventory', Path(__file__).with_name('debian-inventory.py'))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Inventory(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.base = 'base\tall\t1.0\tbase\t1.0\n'
        self.native = 'musl-dev:arm64\tarm64\t1.2.5-1+b1\tmusl\t1.2.5-1\n'
        self.binary = (f'Package: base\nArchitecture: all\nVersion: 1.0\nSize: 10\nSHA256: {"a"*64}\nFilename: pool/main/b/base/base.deb\n\n'
                       f'Package: musl-dev\nArchitecture: arm64\nVersion: 1.2.5-1+b1\nSource: musl (1.2.5-1)\nSize: 20\nSHA256: {"b"*64}\nFilename: pool/updates/main/m/musl/musl-dev.deb\n')
        self.source = (f'Package: base\nVersion: 1.0\nDirectory: pool/main/b/base\nChecksums-Sha256:\n {"c"*64} 11 base.dsc\n\n'
                       f'Package: musl\nVersion: 1.2.5-1\nDirectory: pool/updates/main/m/musl\nChecksums-Sha256:\n {"d"*64} 12 musl.dsc\n {"e"*64} 22 musl.orig.tar.gz\n')
        self.downloads = f'musl-dev\tarm64\t1.2.5-1+b1\t{"b"*64}\t20\n'
        self.fixture = {'before.tsv': self.base, 'installed.tsv': self.base+self.native,
                        'binary-index.txt': self.binary, 'source-index.txt': self.source, 'downloads.tsv': self.downloads}

    def check(self, **changes):
        for name, value in dict(self.fixture, **changes).items():
            (self.root / name).write_text(value)
        return m.inventory(self.root, 'arm64', 'native')

    def test_exact_package_and_source(self):
        result = self.check()
        self.assertEqual(len(result['packages']), 2)
        self.assertEqual(len(result['sources']), 2)
        self.assertEqual(result['packages'][1]['source_version'], '1.2.5-1')
        self.assertEqual(result['sources'][1]['files']['musl.orig.tar.gz']['sha256'], 'e'*64)

    def test_missing_or_changed_closure_refused(self):
        for changes in ({'downloads.tsv': ''}, {'downloads.tsv': self.downloads.replace('b'*64,'f'*64)},
                        {'downloads.tsv': self.downloads + self.downloads}, {'installed.tsv': self.native},
                        {'installed.tsv': self.base+self.native.replace('arm64','amd64')},
                        {'binary-index.txt': self.binary.split('\n\n')[0]},
                        {'source-index.txt': self.source.split('\n\n')[0]},
                        {'binary-index.txt': self.binary.replace('Source: musl (1.2.5-1)', 'Source: musl (1.2.5-2)')},
                        {'source-index.txt': self.source.replace('musl.dsc','../musl.dsc')}):
            with self.subTest(changes=list(changes)), self.assertRaises(ValueError):
                self.check(**changes)

    def test_identical_bytes_across_suites_not_ambiguous(self):
        duplicate = self.binary.split('\n\n')[1].replace('pool/updates/main/','pool/main/')
        result = self.check(**{'binary-index.txt': self.binary+'\n'+duplicate})
        self.assertEqual(len(result['packages'][1]['filenames']), 2)
        with self.assertRaises(ValueError):
            self.check(**{'binary-index.txt': self.binary+'\n'+duplicate.replace('b'*64,'f'*64)})


if __name__ == '__main__':
    unittest.main()
