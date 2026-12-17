#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Offline controls for authenticated, Docker-independent index acquisition."""
import copy
import json
from pathlib import Path
import runpy
import subprocess
import tempfile
import unittest
from unittest.mock import Mock

N = runpy.run_path(str(Path(__file__).with_name('debian-native-indexes.py')))
I = N['INPUT']
CONTEXT = {'revision': '1'*40, 'tree': '2'*40, 'run_id': '3', 'run_attempt': '1'}


class NativeIndexes(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.key = self.root / 'keyring'
        self.key.write_bytes(b'synthetic archive key')
        self.lock = self.root / 'inputs.json'
        self.spec = json.loads(N['LOCK'].read_text())
        self.spec['keyring']['sha256'] = I['sha'](self.key.read_bytes())
        self.payloads = {}
        for suite, release in self.spec['releases'].items():
            signed = ('synthetic signed '+suite).encode()
            self.payloads[release['url']] = signed
            release['sha256'] = I['sha'](signed)
            for path, identity in release['indexes'].items():
                data = (suite+' '+path).encode()
                self.payloads[release['url'].removesuffix('InRelease')+path] = data
                identity.update(bytes=len(data), sha256=I['sha'](data))
        self.lock.write_text(json.dumps(self.spec))
        self.get = Mock(side_effect=self.fetch)
        self.verify = Mock(side_effect=self.signature)
        self.output = self.root / 'output'

    def fetch(self, url, dest, limit, *, ca):
        self.assertEqual(ca, I['TRANSPORT_CA'])
        data = self.payloads[url]
        dest.write_bytes(data)
        return data

    def signature(self, signed, ring, home, suite, imported):
        self.assertEqual(ring.read_bytes(), self.key.read_bytes())
        self.assertEqual(signed.read_bytes(), self.payloads[self.spec['releases'][suite]['url']])
        self.assertEqual(home.stat().st_mode & 0o777, 0o700)
        self.assertEqual(imported, self.spec['imports'][I['SUITES'][suite]])
        return {k: self.spec['releases'][suite][k] for k in ('date','indexes')}

    def acquire(self, arch='amd64', context=CONTEXT):
        return N['acquire'](self.lock, self.key, arch, self.output, context,
                            fetch=self.get, verify=self.verify)

    def test_exact_existing_public_anchor(self):
        lock = json.loads(N['LOCK'].read_text())
        self.assertEqual(I['sha'](N['KEYRING'].read_bytes()), lock['keyring']['sha256'])

    def test_both_platforms_and_source_indexes(self):
        for arch in I['ARCHES']:
            with self.subTest(arch=arch):
                self.output = self.root / arch
                self.get.reset_mock(); self.verify.reset_mock()
                receipt = self.acquire(arch)
                self.assertEqual(receipt, json.loads((self.output/'receipt.json').read_text()))
                self.assertEqual(receipt['architectures'], [arch])
                self.assertEqual(receipt['admission'], 'not-qualified')
                self.assertEqual(receipt['execution'], 'not-run')
                self.assertEqual(self.get.call_count, 9)
                self.assertEqual(self.verify.call_count, 3)
                for suite, row in receipt['releases'].items():
                    for path, identity in row['indexes'].items():
                        self.assertTrue(path.startswith((f'main/binary-{arch}/','main/source/')))
                        self.assertEqual(I['sha']((self.output/suite/path).read_bytes()), identity['sha256'])

    def test_shared_source_indexes_are_downloaded_once(self):
        receipt = self.acquire('both')
        self.assertEqual(receipt['architectures'], list(I['ARCHES']))
        self.assertEqual(self.get.call_count, 12)
        self.assertEqual(self.verify.call_count, 3)
        for suite, row in receipt['releases'].items():
            self.assertEqual(len(row['indexes']), 3)
            for path, identity in row['indexes'].items():
                self.assertEqual(I['sha']((self.output/suite/path).read_bytes()), identity['sha256'])

    def test_keyring_mismatch_precedes_network(self):
        self.key.write_bytes(b'changed')
        with self.assertRaises(ValueError): self.acquire()
        self.get.assert_not_called(); self.verify.assert_not_called()
        self.assertFalse(self.output.exists())

    def test_invalid_context_precedes_network(self):
        with self.assertRaises(ValueError): self.acquire(context={**CONTEXT,'run_attempt':'0'})
        self.get.assert_not_called()

    def test_changed_release_refused_before_signature(self):
        self.payloads[self.spec['releases']['trixie']['url']] = b'changed signed bytes'
        with self.assertRaises(ValueError): self.acquire()
        self.assertEqual(self.get.call_count, 1)
        self.verify.assert_not_called(); self.assertFalse(self.output.exists())

    def test_invalid_signature_precedes_index_requests(self):
        self.verify.side_effect = subprocess.CalledProcessError(1,['gpgv'])
        with self.assertRaises(subprocess.CalledProcessError): self.acquire()
        self.assertEqual(self.get.call_count, 1); self.assertFalse(self.output.exists())

    def test_conflicting_signed_descriptor_refused(self):
        bad = copy.deepcopy(self.signature_fixture())
        bad['indexes']['main/binary-amd64/Packages.xz']['sha256'] = '0'*64
        self.verify.side_effect = None; self.verify.return_value = bad
        with self.assertRaises(ValueError): self.acquire()
        self.assertEqual(self.get.call_count, 1); self.assertFalse(self.output.exists())

    def signature_fixture(self):
        return {k: self.spec['releases']['trixie'][k] for k in ('date','indexes')}

    def test_changed_index_refused_without_receipt(self):
        url = self.spec['releases']['trixie']['url'].removesuffix('InRelease')+'main/binary-amd64/Packages.xz'
        self.payloads[url] = b'changed index'
        with self.assertRaises(ValueError): self.acquire()
        self.assertFalse(self.output.exists())

    def test_existing_output_never_overwritten(self):
        self.output.mkdir(); marker = self.output/'keep'; marker.write_bytes(b'keep')
        with self.assertRaises(FileExistsError): self.acquire()
        self.get.assert_not_called(); self.assertEqual(marker.read_bytes(),b'keep')


if __name__ == '__main__':
    unittest.main()
