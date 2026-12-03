#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic native advisory controls; never query the network in unit tests."""
import contextlib
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('native_security', Path(__file__).with_name('native-security.py'))
security = importlib.util.module_from_spec(spec)
spec.loader.exec_module(security)


class NativeSecurity(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.recipe = (b'# secfixes:\n#   1.2.3-r2:\n#     - CVE-2099-1234\n\n'
                       + b'sha512sums="\n' + b'a' * 128 + b'  synthetic.tar.gz\n"\n')
        self.component = dict(recipe_sha256=hashlib.sha256(self.recipe).hexdigest(),
                              archive='synthetic.tar.gz', entries=1)
        (self.root / 'musl').mkdir()
        (self.root / 'musl/APKBUILD').write_bytes(self.recipe)
        self.components = {'musl': ('1.2.3-r2', 'musl-libc:musl', '1.2.3'),
                           'ffmpeg': ('9.1', 'ffmpeg:ffmpeg', '9.1')}
        self.payload = {'distroversion': 'v3.24', 'reponame': 'main', 'packages': [
            {'pkg': {'name': 'musl', 'secfixes': {'1.2.3-r2': ['CVE-2099-1234']}}}]}

    def query(self, nvd=lambda cpe: ['CVE-2099-1234'] if 'musl' in cpe else []):
        with patch.object(security.source, 'COMPONENTS', {'musl': self.component}), contextlib.redirect_stdout(io.StringIO()):
            return security.query(self.root, nvd=nvd, fetch_bytes=lambda url: json.dumps(self.payload).encode(), components=self.components)

    def test_exact_native_component_pin_inventory(self):
        self.assertEqual(set(security.identities()), {'ffmpeg', 'musl', 'gcc'})

    def test_verified_downstream_fix(self):
        result = self.query()['components']['musl']
        self.assertEqual(result['vendor_fixed_matches'], ['CVE-2099-1234'])
        self.assertEqual(result['unresolved'], [])

    def test_new_vendor_fix_not_in_pinned_recipe(self):
        self.payload['packages'][0]['pkg']['secfixes']['1.2.3-r3'] = ['CVE-2099-1235']
        self.assertEqual(self.query()['components']['musl']['unresolved'], ['CVE-2099-1235'])

    def test_upstream_only_match_not_suppressed(self):
        result = self.query(nvd=lambda _: ['CVE-2099-1234', 'CVE-2099-1236'])['components']
        self.assertEqual(result['musl']['unresolved'], ['CVE-2099-1236'])
        self.assertEqual(result['ffmpeg']['unresolved'], ['CVE-2099-1234', 'CVE-2099-1236'])

    def test_modified_recipe_rejected(self):
        (self.root / 'musl/APKBUILD').write_bytes(self.recipe + b'changed')
        with self.assertRaisesRegex(ValueError, 'recipe hash mismatch'):
            self.query()

    def test_missing_vendor_evidence_rejected(self):
        self.payload['packages'] = [{'pkg': {'name': 'other'}}]
        with self.assertRaisesRegex(ValueError, 'missing or ambiguous'):
            self.query()

    def test_wrong_branch_rejected(self):
        self.payload['distroversion'] = 'v3.23'
        with self.assertRaisesRegex(ValueError, 'incorrect Alpine'):
            self.query()

    def test_duplicate_upstream_ids_rejected(self):
        with self.assertRaisesRegex(ValueError, 'invalid native upstream'):
            self.query(nvd=lambda _: ['CVE-2099-1234'] * 2)


if __name__ == '__main__':
    unittest.main()
