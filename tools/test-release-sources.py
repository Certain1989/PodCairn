#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic source admission and anonymous-download controls."""
import datetime as dt
import hashlib
import importlib.util
import importlib.machinery
import io
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location('release_sources', HERE / 'release-sources.py')
s = importlib.util.module_from_spec(spec)
spec.loader.exec_module(s)


class SourceRelease(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.work = Path(tmp.name)
        self.sources = self.work / 'sources'
        self.runtime = self.sources / 'runtime'
        self.runtime.mkdir(parents=True)
        self.tag = 'v1.2.3'
        self.revision = '1' * 40
        self.common = dict(revision=self.revision, run='123', attempt='1', runtime_source_sha256='a'*64, advisories_sha256='b'*64)
        (self.work / 'sboms').mkdir()
        for name in s.LIMITS:
            path = (self.runtime if name in s.native.SOURCE_FILES else self.sources) / name
            path.write_bytes(('synthetic source for ' + name).encode())
        for arch in s.native.handoff.ARCHES:
            package = self.sources / f'ffmpeg-{arch}-source.tar.gz'
            producer = dict(arch=arch, revision=self.revision, run='123', attempt='1', index='sha256:'+'1'*64,
                            archive_sha256='2'*64, decoder_sha256='3'*64, builder_fingerprint='4'*64,
                            source_sha256=s.digest(package, s.native.handoff.MAX_SOURCE)['sha256'])
            s.native.write_json(self.work / 'sboms' / f'{arch}-native-evidence.json', dict(producer=producer, runtime_source=self.common))
        self.bind()
        self.assets = {}
        self.release = dict(tag_name=self.tag, draft=False, prerelease=False, published_at='2026-01-01T00:00:00Z', assets=[])
        for name in (*s.LIMITS, s.BINDING):
            path = (self.runtime if name in s.native.SOURCE_FILES else self.sources) / name
            self.assets[name] = path.read_bytes()
            self.release['assets'].append(dict(name=name, state='uploaded', size=len(self.assets[name]),
                browser_download_url=f'https://github.com/{s.REPO}/releases/download/{self.tag}/{name}'))

    def bind(self):
        # Exact source archive verification is exercised by native source and
        # handoff suites. Here isolate source receipt / public transport binding.
        with patch.object(s.native, 'check_source', return_value=self.common), patch.object(s.native.handoff, 'check_source', side_effect=lambda path, digest, arch: s.digest(path, s.native.handoff.MAX_SOURCE)['sha256']):
            s.bind(self.work, self.revision, '123', '1', 'sha256:'+'5'*64, '6'*64)

    def test_monthly_reconstruction_freshness(self):
        now = dt.datetime(2026, 12, 13, 12, tzinfo=dt.timezone.utc)
        stamp = lambda days: (now - dt.timedelta(days=days)).isoformat().replace('+00:00', 'Z')
        s.require_current_reconstruction(stamp(31), now)
        for value in (stamp(32), stamp(-1), 'invalid'):
            with self.assertRaises(ValueError):
                s.require_current_reconstruction(value, now)

    def test_unrelated_advisory_snapshot_update_preserves_findings_but_relevant_change_does_not(self):
        records = s.native.security.FFMPEG_REVIEWED_RECORD_SHA256.copy()
        ffmpeg = {'upstream_matches': sorted(records), 'reviewed_record_sha256': records,
                  'upstream_fixed_matches': ['CVE-2026-151033'], 'excluded_pending': sorted(
                      set(records) - {'CVE-2025-25468', 'CVE-2025-25469', 'CVE-2026-151033'}),
                  'unresolved': []}
        prior = {'state': 'pending', 'retrieved': '2026-12-01T10:00:00Z', 'alpine_source': 'synthetic',
                 'alpine_sha256': 'a' * 64, 'components': {'ffmpeg': ffmpeg}}
        refreshed = dict(prior, retrieved='2026-12-13T10:00:00Z', alpine_sha256='b' * 64)
        self.assertEqual(s.relevant_advisory_identity(prior), s.relevant_advisory_identity(refreshed))
        changed = json.loads(json.dumps(refreshed))
        changed['components']['ffmpeg']['reviewed_record_sha256']['CVE-2026-151019'] = '0' * 64
        with self.assertRaisesRegex(s.SourceVerificationError, 'differs from approved records'):
            s.relevant_advisory_identity(changed)
        pending = json.loads(json.dumps(refreshed))
        pending['state'] = 'final'
        self.assertNotEqual(s.relevant_advisory_identity(prior), s.relevant_advisory_identity(pending))

    def test_admitted_component_source_binding_accepts_prior_native_receipt(self):
        components = self.work / 'components'
        components.mkdir()
        expected = {}
        (self.runtime / 'native-runtime-source.tar').write_bytes(b'current runtime source')
        prior_source_record = dict(self.common, revision='2' * 40, run='456', attempt='2',
                                   runtime_source_sha256=hashlib.sha256(b'current runtime source').hexdigest(),
                                   advisories_sha256='c' * 64)
        records = s.native.security.FFMPEG_REVIEWED_RECORD_SHA256.copy()
        ffmpeg = {'upstream_matches': sorted(records), 'reviewed_record_sha256': records,
                  'upstream_fixed_matches': ['CVE-2026-151033'], 'excluded_pending': sorted(
                      set(records) - {'CVE-2025-25468', 'CVE-2025-25469', 'CVE-2026-151033'}),
                  'unresolved': []}
        current_advisories = {'state': 'pending', 'retrieved': '2026-12-13T10:00:00Z', 'alpine_source': 'synthetic',
                              'alpine_sha256': 'd' * 64, 'components': {'ffmpeg': ffmpeg}}
        legacy_ffmpeg = {key: value for key, value in ffmpeg.items() if key != 'reviewed_record_sha256'}
        component_advisories = {'state': 'pending', 'retrieved': '2026-12-01T10:00:00Z',
                                'alpine_source': 'synthetic', 'alpine_sha256': 'e' * 64,
                                'components': {'ffmpeg': legacy_ffmpeg}}
        for arch in s.native.handoff.ARCHES:
            package = components / arch
            (package / 'qualification').mkdir(parents=True)
            (package / 'corresponding-source/runtime').mkdir(parents=True)
            source_package = package / 'ffmpeg-source.tar.gz'
            source_package.write_bytes(('ffmpeg ' + arch).encode())
            source_package.chmod(0o444)
            runtime = package / 'corresponding-source/runtime/native-runtime-source.tar'
            runtime.write_bytes(b'current runtime source')
            (package / 'corresponding-source/runtime/native-source-record.json').write_text(json.dumps(prior_source_record) + '\n')
            (package / 'corresponding-source/runtime/native-advisories.json').write_text(json.dumps(component_advisories) + '\n')
            manifest = package / 'component.json'
            manifest.write_bytes(b'{"synthetic":true}\n')
            producer = {'revision': '2' * 40, 'run': '456', 'attempt': '2', 'builder_fingerprint': '4' * 64,
                        'index': 'sha256:' + '7' * 64}
            (package / 'qualification/native.json').write_text('{}\n')
            manifest_hash = hashlib.sha256(manifest.read_bytes()).hexdigest()
            expected[arch] = (package, manifest_hash, producer)
        recipe = {'synthetic-recipe': 'a' * 64}
        policy = {'synthetic-policy': 'b' * 64}
        identities = s.native.handoff.consumer.load_component_module().identity_digests(recipe, policy)
        verified = {arch: {"source": {"source_package_sha256": hashlib.sha256((package / 'ffmpeg-source.tar.gz').read_bytes()).hexdigest()},
                           "qualification": {"runtime_source_sha256": hashlib.sha256((package / 'corresponding-source/runtime/native-runtime-source.tar').read_bytes()).hexdigest(),
                                            "revision": '2' * 40, "run": '456', "attempt": '2'},
                           "executable": {"sha256": '3' * 64}, "recipe": recipe,
                           "qualification_policy": policy}
                    for arch, (package, _, _) in expected.items()}
        fake_component = SimpleNamespace(verify_package=lambda package, arch, **_kw: verified[arch],
                                          identity_digests=s.native.handoff.consumer.load_component_module().identity_digests)
        class FakeLoader:
            def create_module(self, spec):
                return None
            def exec_module(self, module):
                module.__dict__.update(fake_component.__dict__)
        fake_spec = importlib.machinery.ModuleSpec('synthetic_component', FakeLoader())
        original_spec = s.importlib.util.spec_from_file_location
        s.importlib.util.spec_from_file_location = lambda *_args, **_kwargs: fake_spec
        try:
            (self.sources / s.BINDING).unlink()
            for arch in s.native.handoff.ARCHES:
                (self.sources / f'ffmpeg-{arch}-source.tar.gz').unlink()
            self.common['runtime_source_sha256'] = hashlib.sha256(b'current runtime source').hexdigest()
            def bind_admitted():
                with patch.object(s.native.handoff.consumer, 'pin_for',
                                  side_effect=lambda _lock, arch: {'manifest_sha256': expected[arch][1], **identities}), \
                     patch.object(s.native, 'read_json',
                                  side_effect=lambda path: (expected['amd64'][2] if 'amd64' in str(path) else expected['arm64'][2])
                                  if str(path).endswith('qualification/native.json') else
                                  prior_source_record if str(path).endswith('native-source-record.json') else
                                  component_advisories if '/corresponding-source/' in str(path) else current_advisories), \
                     patch.object(s.native.handoff, 'check_source',
                                  side_effect=lambda path, _decoder, _arch: hashlib.sha256(path.read_bytes()).hexdigest()), \
                     patch.object(s.native, 'check_source',
                                  side_effect=lambda path, revision, run, attempt, **_kw:
                                  prior_source_record if '/corresponding-source/' in str(path) else dict(self.common)), \
                     patch.object(s, 'digest', side_effect=lambda path, cap: {'size': path.stat().st_size, 'sha256': hashlib.sha256(path.read_bytes()).hexdigest()}):
                    s.bind_admitted(self.work, components, self.revision, '123', '1', 'sha256:'+'5'*64, '6'*64)

            bind_admitted()
            for arch in s.native.handoff.ARCHES:
                destination = self.sources / f'ffmpeg-{arch}-source.tar.gz'
                self.assertEqual(destination.read_bytes(), (expected[arch][0] / 'ffmpeg-source.tar.gz').read_bytes())
            binding = json.loads((self.sources / s.BINDING).read_text())
            self.assertEqual(binding['decoder_sha256'], {'amd64': 'sha256:'+'3'*64, 'arm64': 'sha256:'+'3'*64})
            self.assertEqual(binding['component_qualification']['amd64']['run'], '456')
            (self.sources / s.BINDING).unlink()
            bind_admitted()  # Exact existing outputs are verified and retained.
            (self.sources / 'ffmpeg-amd64-source.tar.gz').write_bytes(b'mismatched pre-existing source')
            (self.sources / s.BINDING).unlink()
            with self.assertRaisesRegex(s.SourceVerificationError, 'existing component source destination differs'):
                bind_admitted()
        finally:
            s.importlib.util.spec_from_file_location = original_spec

    def test_component_source_staging_is_no_clobber_and_verifies_existing_file(self):
        source = self.work / 'immutable-source.tar.gz'
        source.write_bytes(b'verified source bytes')
        source.chmod(0o444)
        destination = self.sources / 'staged-source.tar.gz'
        s.stage_component_source(source, destination, 1024)
        self.assertEqual(destination.read_bytes(), source.read_bytes())
        s.stage_component_source(source, destination, 1024)
        self.assertNotEqual(destination.stat().st_mode & 0o222, 0)
        destination.write_bytes(b'wrong source')
        with self.assertRaisesRegex(s.SourceVerificationError, 'differs from admitted package'):
            s.stage_component_source(source, destination, 1024)
        destination.unlink()
        destination.symlink_to(source)
        with self.assertRaisesRegex(s.SourceVerificationError, 'not a regular file'):
            s.stage_component_source(source, destination, 1024)

    def open(self, url):
        if url == f'https://api.github.com/repos/{s.REPO}/releases/tags/{self.tag}':
            return io.BytesIO(json.dumps(self.release).encode())
        self.assertTrue(url.startswith(f'https://github.com/{s.REPO}/releases/download/{self.tag}/'))
        return io.BytesIO(self.assets[url.rsplit('/', 1)[-1]])

    def test_source_retention_and_origin(self):
        now = dt.datetime.now(dt.timezone.utc)
        records = [dict(name=name, expired=False, digest='sha256:'+'1'*64,
                        expires_at=(now + dt.timedelta(days=10)).isoformat(),
                        workflow_run=dict(id=123, repository_id=1476064868, head_sha=self.revision))
                   for name in (f'native-source-{self.revision}-1', f'native-ffmpeg-source-amd64-{self.revision}-1',
                                f'native-ffmpeg-source-arm64-{self.revision}-1')]
        payload = dict(total_count=len(records), artifacts=records)
        def check():
            s.check_ci_retention(payload, self.revision, '123', '1', ('amd64', 'arm64'), now)
        check()
        records[0]['expires_at'] = (now + dt.timedelta(days=7)).isoformat()
        with self.assertRaisesRegex(ValueError, 'expires before'):
            check()
        records[0]['expires_at'] = (now + dt.timedelta(days=10)).isoformat()
        records[1]['workflow_run']['id'] = 124
        with self.assertRaisesRegex(ValueError, 'identity'):
            check()
        records[1]['workflow_run']['id'] = 123
        records.pop()
        with self.assertRaisesRegex(ValueError, 'incomplete'):
            check()
        payload['total_count'] = len(records)
        with self.assertRaisesRegex(ValueError, 'missing'):
            check()

    def test_source_visibility_retry_and_exact_upload(self):
        now = dt.datetime.now(dt.timezone.utc)
        records = [dict(name=name, id=i+1, expired=False, digest='sha256:'+'1'*64,
                        expires_at=(now + dt.timedelta(days=10)).isoformat(),
                        workflow_run=dict(id=123, repository_id=1476064868, head_sha=self.revision))
                   for i, name in enumerate((f'native-source-{self.revision}-1',
                                             f'native-ffmpeg-source-arm64-{self.revision}-1'))]
        ready = dict(total_count=2, artifacts=records)
        pending = dict(total_count=1, artifacts=records[:1])
        delays = []

        def run(fetch):
            s.await_ci_retention(fetch, self.revision, '123', '1', ('arm64',), '2', delays.append)

        # A concurrent producer can change the total before its record is
        # visible. Require eventual coherent inventory, even when both
        # expected records are already present.
        incomplete = dict(ready, total_count=3)
        results = iter([pending, incomplete, ready])
        run(lambda: next(results))
        self.assertEqual(delays, [5, 5])
        delays.clear()
        with self.assertRaisesRegex(s.SourceArtifactPending, 'incomplete'):
            run(lambda: incomplete)
        self.assertEqual(delays, [5]*5)
        delays.clear()
        with self.assertRaises(s.SourceArtifactPending):
            run(lambda: pending)
        self.assertEqual(delays, [5]*5)
        delays.clear()
        for value in (dict(ready, artifacts=[records[0], dict(records[1], id=3)]),
                      dict(ready, artifacts=[records[0], dict(records[1], expired=True)]),
                      dict(ready, artifacts=[records[0], dict(records[1], digest=None)]),
                      dict(ready, artifacts=[records[0], dict(records[1], expires_at=(now + dt.timedelta(days=7)).isoformat())]),
                      dict(total_count=1, artifacts=[dict(records[1], id=3)]),
                      dict(incomplete, artifacts=[records[0], dict(records[1], id=3)]),
                      dict(ready, total_count=101),
                      dict(ready, total_count='2'),
                      dict(total_count=3, artifacts=records+[records[1]]),
                      dict(ready, artifacts=[records[0], dict(records[1], workflow_run=dict(records[1]['workflow_run'], id=124))])):
            with self.assertRaises(ValueError) as failure:
                run(lambda: value)
            self.assertNotIsInstance(failure.exception, s.SourceArtifactPending)
            self.assertEqual(delays, [])

    def test_exact_public_source(self):
        s.public_sources(self.tag, self.work, self.open)

    def test_draft_or_prerelease_not_admitted(self):
        for key in ('draft', 'prerelease'):
            self.release[key] = True
            with self.assertRaisesRegex(ValueError, 'not public'):
                s.public_sources(self.tag, self.work, self.open)
            self.release[key] = False

    def test_wrong_public_asset_bytes(self):
        name = 'ffmpeg-amd64-source.tar.gz'
        self.assets[name] = b'X' * len(self.assets[name])
        with self.assertRaisesRegex(ValueError, 'checksum mismatch'):
            s.public_sources(self.tag, self.work, self.open)

    def test_missing_or_unexpected_url(self):
        first = self.release['assets'][0]
        first['browser_download_url'] = 'https://example.invalid/synthetic'
        with self.assertRaisesRegex(ValueError, 'incorrect public source'):
            s.public_sources(self.tag, self.work, self.open)
        self.release['assets'].pop(0)
        with self.assertRaisesRegex(ValueError, 'incorrect public source'):
            s.public_sources(self.tag, self.work, self.open)

    def test_local_source_substitution(self):
        (self.runtime / 'native-runtime-source.tar').write_bytes(b'changed')
        with self.assertRaisesRegex(ValueError, 'local bound source asset changed'):
            s.public_sources(self.tag, self.work, self.open)

    def test_ffmpeg_source_receipt_substitution(self):
        (self.sources / s.BINDING).unlink()
        (self.sources / 'ffmpeg-arm64-source.tar.gz').write_bytes(b'changed')
        with self.assertRaisesRegex(ValueError, 'differs from native producer'):
            self.bind()

    def test_inconsistent_runtime_source_binding(self):
        path = self.work / 'sboms/arm64-native-evidence.json'
        record = s.native.read_json(path)
        record['runtime_source']['attempt'] = '2'
        path.write_text(json.dumps(record))
        (self.sources / s.BINDING).unlink()
        with self.assertRaisesRegex(ValueError, 'does not match native platform'):
            self.bind()


if __name__ == '__main__':
    unittest.main()
