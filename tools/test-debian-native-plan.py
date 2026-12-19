#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic negative and identity controls for the offline APT plan."""
import json
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch
import subprocess
import lzma

P = runpy.run_path(str(Path(__file__).with_name('debian-native-plan.py')))
SPEC = json.loads(P['N']['LOCK'].read_text())
PREFIX = P['prefix_for'](SPEC,'debian')
FILE = 'pool/main/f/fixture/fixture_1.0-1_amd64.deb'
LINE = f"'https://snapshot.debian.org{PREFIX}{FILE}' fixture_1.0-1_amd64.deb 100 "
BINARY = f'''Package: fixture
Version: 1.0-1
Architecture: amd64
Source: fixture-source (1.0-2)
Filename: {FILE}
Size: 100
SHA256: {'a'*64}

'''
SOURCE = f'''Package: fixture-source
Version: 1.0-2
Directory: pool/main/f/fixture-source
Checksums-Sha256:
 {'b'*64} 20 fixture-source_1.0-2.dsc
 {'c'*64} 30 fixture-source_1.0.orig.tar.gz

'''


class Plan(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.binary = self.root/'Packages'
        self.source = self.root/'Sources'
        self.binary.write_text(BINARY)
        self.source.write_text(SOURCE)

    def bind(self,line=LINE,arch='amd64',requested=('fixture',)):
        return P['bind_binaries'](P['parse_plan'](line,SPEC),SPEC,{'trixie':self.binary},arch,requested)

    def test_exact_package_and_source(self):
        packages = self.bind()
        self.assertEqual(packages[0]['sha256'],'a'*64)
        self.assertEqual(packages[0]['source_version'],'1.0-2')
        sources = P['bind_sources'](packages,{'trixie':self.source},SPEC)
        self.assertEqual(sources[0]['files']['fixture-source_1.0-2.dsc']['sha256'],'b'*64)
        self.assertEqual(packages[0]['archive_path'],PREFIX+FILE)
        self.assertEqual(sources[0]['archive_paths'],[PREFIX+'pool/main/f/fixture-source'])

    def test_url_encoding_not_identity(self):
        self.assertEqual(P['parse_plan'](LINE.replace('fixture_1.0-1_amd64.deb\'','fixture_1.0%2d1_amd64.deb\''),SPEC),
                         P['parse_plan'](LINE,SPEC))

    def test_foreign_origins_and_paths(self):
        for bad in (LINE.replace('https:','http:'),LINE.replace('snapshot.debian.org','example.invalid'),
                    LINE.replace(PREFIX,'/archive/debian/20200101T000000Z/'),LINE.replace('/fixture/','/../'),
                    LINE.replace('/fixture/','/%2e%2e/'),LINE.replace('.deb\'','.deb?extra\''),
                    LINE.replace('/pool/main/','/pool/contrib/')):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                P['parse_plan'](bad,SPEC)

    def test_duplicate_empty_bad_size(self):
        for bad in ('',LINE+'\n'+LINE,LINE.replace(' 100 ',' 0 '),LINE.replace(' 100 ',' 1073741825 '),
                    'unexpected APT output'):
            with self.subTest(bad=bad),self.assertRaises(ValueError):
                P['parse_plan'](bad,SPEC)

    def test_unsigned_selection_and_size(self):
        for bad in (LINE.replace('1.0-1','1.0-2'),LINE.replace(' 100 ',' 99 ')):
            with self.subTest(bad=bad),self.assertRaises(ValueError): self.bind(bad)

    def test_wrong_architecture_and_missing_root(self):
        with self.assertRaises(ValueError): self.bind(arch='arm64')
        with self.assertRaises(ValueError): self.bind(requested=('fixture','other'))

    def test_conflicting_package_bytes(self):
        self.binary.write_text(BINARY+BINARY.replace('a'*64,'d'*64))
        with self.assertRaises(ValueError): self.bind()

    def test_missing_and_conflicting_source(self):
        packages = self.bind()
        self.source.write_text(SOURCE.replace('1.0-2','1.0-3'))
        with self.assertRaises(ValueError): P['bind_sources'](packages,{'trixie':self.source},SPEC)
        self.source.write_text(SOURCE+SOURCE.replace('b'*64,'d'*64))
        with self.assertRaises(ValueError): P['bind_sources'](packages,{'trixie':self.source},SPEC)

    def test_source_duplicates_identical_allowed(self):
        self.source.write_text(SOURCE+SOURCE)
        self.assertEqual(len(P['bind_sources'](self.bind(),{'trixie':self.source},SPEC)),1)

    def test_decompression_and_input_limits(self):
        compressed = self.root/'metadata.xz'; compressed.write_bytes(lzma.compress(BINARY.encode()))
        out = self.root/'decoded'
        P['decompress'](compressed,out)
        self.assertEqual(out.read_text(),BINARY)
        with self.assertRaises(ValueError): P['checked'](out,1)
        with self.assertRaises(ValueError): P['checked'](out,10000,'0'*64)
        link = self.root/'link'; link.symlink_to(out)
        with self.assertRaises(ValueError): P['checked'](link,10000)
        with self.assertRaises(FileExistsError): P['decompress'](compressed,out)

    def test_print_only_invocation(self):
        config = self.root/'apt.conf'; config.touch()
        with patch.object(P['subprocess'],'run',return_value=subprocess.CompletedProcess([],0,LINE.encode(),b'')) as run:
            self.assertEqual(len(P['resolve'](config,['fixture'],SPEC,{'trixie':self.binary},'amd64')),1)
            argv = run.call_args.args[0]
            self.assertIn('--print-uris',argv); self.assertIn('--download-only',argv)
            self.assertIn('--no-remove',argv); self.assertNotIn('update',argv)
            self.assertEqual(run.call_args.kwargs['env'],{'PATH':'/usr/bin:/bin','LC_ALL':'C','APT_CONFIG':str(config)})

    def test_failed_solver_refused(self):
        with patch.object(P['subprocess'],'run',return_value=subprocess.CompletedProcess([],100,LINE.encode(),b'failed')):
            with self.assertRaises(ValueError): P['resolve'](self.root/'apt.conf',['fixture'],SPEC,{'trixie':self.binary},'amd64')

    def test_duplicate_receipt_rejected(self):
        with self.assertRaises(ValueError): json.loads('{"x":1,"x":1}',object_pairs_hook=P['unique'])


if __name__ == '__main__':
    unittest.main()
