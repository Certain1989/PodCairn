#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Offline native evidence controls, with synthetic OCI and advisory material."""
import contextlib
import copy
import datetime as dt
import importlib.util
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location('evidence', HERE / 'native-evidence.py')
e = importlib.util.module_from_spec(spec)
spec.loader.exec_module(e)
handoff_tests = e.load('test-native-handoff')


class Evidence(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.bundle = self.root / 'native-runtime-source.tar'
        with tarfile.open(self.bundle, 'w:') as tar:
            for origin in ('musl', 'gcc'):
                value = b'synthetic pinned recipe'
                member = tarfile.TarInfo(origin + '/APKBUILD')
                member.size = len(value)
                tar.addfile(member, io.BytesIO(value))
        self.scan = {'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
                     'alpine_source': e.security.SECDB, 'alpine_sha256': 'a' * 64, 'components': {}}
        for origin, (version, product, upstream) in e.security.identities().items():
            self.scan['components'][origin] = dict(version=version, cpe=f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*',
                upstream_matches=[], vendor_fixed_matches=[], upstream_fixed_matches=[], unresolved=[])
        self.rev = '1' * 40

    def test_exact_source_receipt_and_mismatch(self):
        e.write_json(self.root / 'native-advisories.json', self.scan)
        # Separate source-bundle tests exercise the real pinned inventory and
        # canonical tar validator. This fixture isolates record binding.
        with patch.object(e.source, 'check_bundle', return_value='b' * 64), patch.object(e.security, 'recipe_fixes', return_value=set()):
            e.record_source(self.root, self.rev, '123', '1')
            receipt = e.check_source(self.root, self.rev, '123', '1')
            self.assertEqual(receipt['runtime_source_sha256'], 'b' * 64)
            with self.assertRaisesRegex(ValueError, 'evidence mismatch'):
                e.check_source(self.root, self.rev, '123', '2')
            path = self.root / 'native-advisories.json'
            path.write_text(json.dumps(self.scan) + '\n')
            with self.assertRaisesRegex(ValueError, 'evidence mismatch'):
                e.check_source(self.root, self.rev, '123', '1')

    def test_advisory_version_and_unknown_component(self):
        with patch.object(e.security, 'recipe_fixes', return_value=set()):
            e.advisories(self.scan, self.bundle)
            item = copy.deepcopy(self.scan)
            item['components']['musl']['version'] = '0.0.0'
            with self.assertRaisesRegex(ValueError, 'version mismatch'):
                e.advisories(item, self.bundle)
            del item['components']['musl']
            with self.assertRaisesRegex(ValueError, 'components'):
                e.advisories(item, self.bundle)

    def test_unresolved_or_unaccounted_match(self):
        with patch.object(e.security, 'recipe_fixes', return_value=set()):
            row = self.scan['components']['ffmpeg']
            row['upstream_matches'] = ['CVE-2099-1234']
            with self.assertRaisesRegex(ValueError, 'unresolved'):
                e.advisories(self.scan, self.bundle)
            row['upstream_fixed_matches'] = row['upstream_matches']
            with self.assertRaisesRegex(ValueError, 'unreviewed'):
                e.advisories(self.scan, self.bundle)

    def test_freshness(self):
        for stamp in ('2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 'invalid'):
            self.scan['retrieved'] = stamp
            with self.assertRaises(ValueError):
                e.advisories(self.scan, self.bundle)

    def test_native_sbom_records_exact_binary_and_link_inputs(self):
        source = {'runtime_source_sha256': 'b' * 64, 'advisories_sha256': 'c' * 64}
        for arch in ('amd64', 'arm64'):
            receipt = dict(arch=arch, revision=self.rev, decoder_sha256='d' * 64, source_sha256='e' * 64)
            sbom = e.sbom(receipt, source)
            self.assertEqual(sbom['metadata']['component']['hashes'], [{'alg': 'SHA-256', 'content': 'd' * 64}])
            props = [p for c in sbom['components'] for p in c['properties'] if p['name'].startswith('podcairn:link-input:')]
            self.assertEqual(len(props), 12)
            for line in e.verify.native_input_rows(arch).decode().splitlines():
                target, digest, package, version, path = line.split()
                self.assertIn({'name': 'podcairn:link-input:' + path, 'value': package + '=' + version + ' sha256:' + digest}, props)
            self.assertEqual(len(sbom['dependencies']), 3)

    def test_platform_binding_and_substitution(self):
        f = handoff_tests.Handoff('test_merge_preserves_all_platform_bytes')
        self.addCleanup(f.doCleanups)
        with contextlib.redirect_stdout(io.StringIO()):
            f.setUp()
        source = {'runtime_source_sha256': 'b' * 64, 'advisories_sha256': 'c' * 64}
        with patch.object(e, 'handoff', handoff_tests.handoff), patch.object(e, 'ROOT', f.source), contextlib.redirect_stdout(io.StringIO()):
            # Native source recipe and synthetic fixture match; bind the actual
            # synthetic OCI platform bytes, not a stand-in digest.
            args = (f.native / 'amd64', source, 'amd64', handoff_tests.REV, '123', '1', handoff_tests.ORIGIN)
            # The handoff's check_source default is bound to the real checkout;
            # use its real verification with the synthetic source directory.
            original = e.handoff.check_source
            with patch.object(e.handoff, 'check_source', side_effect=lambda p,d,a: original(p,d,a,f.source)):
                record = e.platform_identity(*args)
                self.assertEqual(record['producer'], f.receipts['amd64'])
                self.assertEqual(record['platform']['decoder'], 'sha256:' + f.receipts['amd64']['decoder_sha256'])
                f.write_receipt('amd64', dict(f.receipts['amd64'], source_sha256='0'*64))
                with self.assertRaisesRegex(ValueError, 'source digest mismatch'):
                    e.platform_identity(*args)


if __name__ == '__main__':
    unittest.main()
