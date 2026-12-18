#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic tests of loaded image binding; no daemon is needed."""
import hashlib
import io
import json
from pathlib import Path
import runpy
import tarfile
import tempfile
import unittest

L = runpy.run_path(str(Path(__file__).with_name('loaded-image.py')))
CONFIG = {'os': 'linux', 'architecture': 'amd64', 'rootfs': {'type': 'layers', 'diff_ids': ['sha256:' + 'b' * 64]},
          'config': {'User': 'nobody', 'Entrypoint': ['/podcairn'], 'Labels': {'org.opencontainers.image.version': '1.1.0'}}}
RAW = json.dumps(CONFIG).encode()
DIGEST = 'sha256:' + hashlib.sha256(RAW).hexdigest()
IMAGE = {'Id': DIGEST, 'Os': 'linux', 'Architecture': 'amd64', 'RootFS': {'Layers': ['sha256:' + 'b' * 64]},
         'Config': {'User': 'nobody', 'Entrypoint': ['/podcairn'], 'Labels': {'org.opencontainers.image.version': '1.1.0'},
                    'Env': None}}


def archive(path, rows=None):
    with tarfile.open(path, 'w') as tar:
        for name, data in ((DIGEST[7:] + '.json', RAW),
                           ('manifest.json', json.dumps(rows or [{'Config': DIGEST[7:] + '.json', 'Layers': []}]).encode())):
            info = tarfile.TarInfo(name); info.size = len(data); tar.addfile(info, io.BytesIO(data))


class Loaded(unittest.TestCase):
    def test_archive_config_identity(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'image.tar'; archive(path)
            self.assertEqual(L['archive_config'](path), (DIGEST, CONFIG))
            bad = Path(temp) / 'two.tar'
            archive(bad, [{'Config': DIGEST[7:] + '.json'}, {'Config': DIGEST[7:] + '.json'}])
            with self.assertRaises(SystemExit):
                L['archive_config'](bad)

    def test_classic_store_requires_config_digest(self):
        self.assertEqual(L['bind'](IMAGE, DIGEST, CONFIG, 'amd64', 'classic'), DIGEST)
        with self.assertRaises(SystemExit):
            L['bind'](dict(IMAGE, Id='sha256:' + 'c' * 64), DIGEST, CONFIG, 'amd64', 'classic')

    def test_containerd_store_binds_content(self):
        manifest = dict(IMAGE, Id='sha256:' + 'c' * 64)
        self.assertEqual(L['bind'](manifest, DIGEST, CONFIG, 'amd64', 'containerd'), manifest['Id'])
        for variant in (dict(manifest, Architecture='arm64'), dict(manifest, RootFS={'Layers': []}),
                        dict(manifest, Config=dict(manifest['Config'], User='root')),
                        dict(manifest, Config=dict(manifest['Config'], Labels={})), dict(manifest, Id='latest')):
            with self.subTest(variant=variant), self.assertRaises(SystemExit):
                L['bind'](variant, DIGEST, CONFIG, 'amd64', 'containerd')
        with self.assertRaises(SystemExit):
            L['bind'](manifest, DIGEST, CONFIG, 'arm64', 'containerd')

    def test_store_classification(self):
        self.assertEqual(L['image_store']({'DriverStatus': [['driver-type', 'io.containerd.snapshotter.v1']]}), 'containerd')
        self.assertEqual(L['image_store']({'DriverStatus': None}), 'classic')


if __name__ == '__main__':
    unittest.main()
