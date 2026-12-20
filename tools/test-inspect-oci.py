#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Release inspector controls over a synthetic direct OCI candidate."""
import contextlib
import hashlib
import io
import json
from pathlib import Path
import runpy
import tarfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
FIXTURES = runpy.run_path(str(HERE / 'test-runtime-oci.py'))
R = FIXTURES['R']
L = R['LAYER']
OCI = R['OCI']


def digest(data):
    return 'sha256:' + hashlib.sha256(data).hexdigest()


class Inspector(unittest.TestCase):
    def setUp(self):
        self.fixture = FIXTURES['RuntimeOCI']('test_exact_repeatable_two_platforms')
        self.fixture.setUp()
        self.addCleanup(self.fixture.doCleanups)
        self.assembly = self.fixture.assembly
        self.receipt = self.fixture.assemble()
        self.archive = self.fixture.output
        self.source = self.fixture.root / 'checked-source'
        (self.source / 'pkg/podcairn').mkdir(parents=True)
        (self.source / 'pkg/podcairn/VERSION').write_text(self.assembly['version'] + '\n')
        sample = FIXTURES['FIXTURES']['synthetic'](62)
        for name in ('LICENSE', 'THIRD_PARTY_NOTICES.md'):
            (self.source / name).write_bytes(sample['licenses/' + name])
        notices = {name: digest(sample['licenses/ffmpeg/' + name])[7:] for name in OCI['NOTICE_HASHES']}
        debian = {name: digest(sample['licenses/ffmpeg/debian-' + name])[7:] for name in L['PROOF']['DEBIAN_NOTICES']}
        original = runpy.run_path
        def load(path):
            return R if Path(path).name == 'runtime-oci.py' else original(path)
        for patcher in (patch.object(runpy, 'run_path', load), patch.dict(L['PROOF']['DEBIAN_NOTICES'], debian),
                        patch.dict(OCI['NOTICE_HASHES'], notices)):
            patcher.start()
            self.addCleanup(patcher.stop)

    def inspect(self, **changes):
        args = dict(archive=self.archive, expected=self.receipt['index'], revision=self.assembly['revision'],
                    source=self.source, origin=self.assembly['origin'])
        args.update(changes)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            OCI['inspect'](args.pop('archive'), args.pop('expected'), args.pop('revision'), args.pop('source'), **args)
        return out.getvalue()

    def rewrite(self, change):
        with tarfile.open(self.archive) as tar:
            members = [(m, tar.extractfile(m).read() if m.isfile() else None) for m in tar]
        target = self.fixture.root / 'changed.oci.tar'
        with tarfile.open(target, 'x:', format=tarfile.USTAR_FORMAT) as tar:
            for member, data in change(members):
                tar.addfile(member, None if data is None else io.BytesIO(data))
        return target

    def test_candidate_evidence_lines(self):
        output = self.inspect()
        for arch, producer in self.fixture.producers.items():
            self.assertIn(f"{arch} build-root {producer['materials']['native_root']}", output)
            self.assertIn(f"{arch} native-source {producer['materials']['corresponding_source']}", output)
            self.assertIn(f"{arch} decoder {producer['files']['podcairn-ffmpeg']}", output)
        self.assertIn('verified image index ' + self.receipt['index'], output)

    def test_wrong_identity_refused(self):
        for change in (dict(revision='0' * 40), dict(origin='https://github.com/example/other'),
                       dict(expected=digest(b'other')), dict(origin='https://github.com/example/synthetic.git')):
            with self.subTest(change=change), self.assertRaises(ValueError):
                self.inspect(**change)
        for version in ('9.9.9', '9.9.9-beta.1', self.assembly['version'] + '-beta', self.assembly['version'] + '-preview.1'):
            (self.source / 'pkg/podcairn/VERSION').write_text(version + '\n')
            with self.subTest(version=version), self.assertRaises(ValueError):
                self.inspect()

    def test_changed_notice_refused(self):
        (self.source / 'LICENSE').write_text('changed')
        with self.assertRaisesRegex(ValueError, 'license differs'):
            self.inspect()

    def test_other_layout_annotations_refused(self):
        def annotate(members):
            for member, data in members:
                if member.name == 'index.json':
                    index = json.loads(data)
                    index['manifests'][0]['annotations']['org.opencontainers.image.created'] = '2026-01-01T00:00:00Z'
                    data = json.dumps(index).encode()
                    member.size = len(data)
                yield member, data
        with self.assertRaisesRegex(ValueError, 'unexpected layout annotations'):
            self.inspect(archive=self.rewrite(annotate))

    def test_duplicate_member_and_trailing_bytes_refused(self):
        def duplicate(members):
            members = list(members)
            yield from members
            yield next((m, d) for m, d in members if m.name == 'oci-layout')
        with self.assertRaises(ValueError):
            self.inspect(archive=self.rewrite(duplicate))
        trailing = self.fixture.root / 'trailing.oci.tar'
        trailing.write_bytes(self.archive.read_bytes() + b'synthetic')
        with self.assertRaises(ValueError):
            self.inspect(archive=trailing)

    def test_duplicate_json_refused(self):
        with self.assertRaises(ValueError):
            OCI['decode'](b'{"a":1,"a":2}')


if __name__ == '__main__':
    unittest.main()
