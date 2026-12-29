#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic source admission and anonymous-download controls."""
import datetime as dt
import importlib.util
import io
import json
from pathlib import Path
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
        self.common = dict(revision=self.revision, run='123', attempt='1', advisories_sha256='b'*64)
        (self.work / 'sboms').mkdir()
        for name in s.LIMITS:
            path = (self.runtime if name in s.native.SOURCE_FILES else self.sources) / name
            path.write_bytes(('synthetic source for ' + name).encode())
        for arch in s.native.handoff.ARCHES:
            package = self.sources / f'ffmpeg-{arch}-source.tar.gz'
            s.native.write_json(self.work / 'sboms' / f'{arch}-native-evidence.json', dict(
                format='fixed-native-v1', architecture=arch, revision=self.revision, run_id='123', run_attempt='1',
                decoder_sha256='sha256:'+'3'*64, ffmpeg_advisory_record=self.common,
                source_sha256='sha256:'+s.digest(package, s.DEBIAN_SOURCE['SOURCE_LIMIT'])['sha256']))
        self.bind()
        self.assets = {}
        self.release = dict(tag_name=self.tag, draft=False, prerelease=False, published_at='2026-01-01T00:00:00Z', assets=[])
        for name in (*s.LIMITS, s.BINDING):
            path = (self.runtime if name in s.native.SOURCE_FILES else self.sources) / name
            self.assets[name] = path.read_bytes()
            self.release['assets'].append(dict(name=name, state='uploaded', size=len(self.assets[name]),
                browser_download_url=f'https://github.com/{s.REPO}/releases/download/{self.tag}/{name}'))

    @staticmethod
    def detached(path, decoder, arch, archive):
        # Exact detached source archive verification is exercised by the Debian
        # proof suite. Here isolate source receipt / public transport binding.
        if decoder != '3'*64 or s.digest(path, s.DEBIAN_SOURCE['SOURCE_LIMIT'])['sha256'] != archive:
            raise ValueError('source archive differs from producer receipt')
        return archive, {}

    def bind(self):
        with patch.object(s.native, 'check_source', return_value=self.common), \
                patch.dict(s.DEBIAN_SOURCE, verify_detached_source=self.detached):
            s.bind(self.work, self.revision, '123', '1', 'sha256:'+'5'*64, '6'*64)

    def test_release_source_binding_rechecks_exact_candidate_and_bytes(self):
        check_source = patch.object(s.native, 'check_source', return_value=self.common)
        check_ffmpeg = patch.dict(s.DEBIAN_SOURCE, verify_detached_source=self.detached)
        with check_source, check_ffmpeg:
            s.verify_binding(self.work, self.revision, '123', '1', 'sha256:'+'5'*64, '6'*64)
            with self.assertRaisesRegex(s.SourceVerificationError, 'binding identity changed'):
                s.verify_binding(self.work, self.revision, '123', '2', 'sha256:'+'5'*64, '6'*64)

    def open(self, url):
        if url == f'https://api.github.com/repos/{s.REPO}/releases/tags/{self.tag}':
            return io.BytesIO(json.dumps(self.release).encode())
        self.assertTrue(url.startswith(f'https://github.com/{s.REPO}/releases/download/{self.tag}/'))
        return io.BytesIO(self.assets[url.rsplit('/', 1)[-1]])

    def test_source_retention_and_origin(self):
        now = dt.datetime.now(dt.timezone.utc)
        records = [dict(name=name, id=i+1, expired=False, digest='sha256:'+'1'*64,
                        expires_at=(now + dt.timedelta(days=10)).isoformat(),
                        workflow_run=dict(id=123, repository_id=1476064868, head_sha=self.revision))
                   for i, name in enumerate((f'native-source-{self.revision}-1', f'native-ffmpeg-source-amd64-{self.revision}-1',
                                f'native-ffmpeg-source-arm64-{self.revision}-1'))]
        payload = dict(total_count=len(records), artifacts=records)
        def check():
            s.check_ci_retention(payload, self.revision, '123', '1', ('amd64', 'arm64'), now)
        check()
        records[0]['expires_at'] = (now + dt.timedelta(days=7)).isoformat()
        with self.assertRaisesRegex(ValueError, 'expires before'):
            check()
        # The files of a pull request are kept for a shorter time.
        for days, enough in ((2, True), (1, False)):
            for item in records:
                item['expires_at'] = (now + dt.timedelta(days=days)).isoformat()
            short = lambda: s.check_ci_retention(payload, self.revision, '123', '1', ('amd64', 'arm64'), now,
                                                 retention=s.PULL_REQUEST_RETENTION)
            if enough:
                short()
            else:
                with self.assertRaisesRegex(ValueError, 'expires before'):
                    short()
        for item in records:
            item['expires_at'] = (now + dt.timedelta(days=10)).isoformat()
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

    def test_actual_recipient_expiry_and_exact_upload(self):
        now = dt.datetime(2026, 12, 16, tzinfo=dt.timezone.utc)
        origin = dict(id=123, repository_id=1476064868, head_sha=self.revision)
        def artifact(kind, i, expires):
            return dict(name=f'{kind}-{self.revision}-1', id=i, expired=False,
                        digest='sha256:'+'1'*64, expires_at=expires, workflow_run=origin.copy())
        # The previous 35-day native OCI retention can extend beyond the
        # earlier common source upload, despite identical retention settings.
        common = artifact('native-source', 1, '2027-01-20T00:07:20Z')
        ffmpeg = artifact('native-ffmpeg-source-amd64', 2, '2026-12-26T00:19:46Z')
        binary = artifact('native-oci-amd64', 3, '2027-01-20T00:19:55Z')
        records = [common, ffmpeg, binary]
        def check(values=records, recipient=('native-oci', '3')):
            s.check_ci_retention(dict(total_count=len(values), artifacts=values),
                                 self.revision, '123', '1', ('amd64',), now, recipient=recipient)
        with self.assertRaisesRegex(ValueError, 'expires before'):
            check()
        binary['expires_at'] = '2026-12-23T00:19:55Z'
        check()
        for changed in (dict(binary, expires_at='2026-12-25T23:30:00Z'),
                        dict(binary, expired=True), dict(binary, id=4),
                        dict(binary, workflow_run=dict(origin, id=124)),
                        dict(binary, name=binary['name'][:-1]+'2')):
            with self.assertRaises(ValueError):
                check([common, ffmpeg, changed])
        with self.assertRaises(s.SourceArtifactPending):
            check([common, ffmpeg])
        # Both source packages must outlive the combined candidate.
        arm = artifact('native-ffmpeg-source-arm64', 4, '2026-12-26T00:12:37Z')
        candidate = artifact('candidate-oci', 5, '2026-12-23T00:20:00Z')
        def combined(arm_source):
            values = [common, ffmpeg, arm_source, candidate]
            s.check_ci_retention(dict(total_count=len(values), artifacts=values), self.revision,
                                 '123', '1', ('amd64', 'arm64'), now, recipient=('candidate-oci', '5'))
        combined(arm)
        with self.assertRaisesRegex(ValueError, 'expires before'):
            combined(dict(arm, expires_at='2026-12-23T00:30:00Z'))

    def test_exact_public_source(self):
        s.public_sources(self.tag, self.work, self.open)

    def test_draft_or_prerelease_not_admitted(self):
        for key in ('draft', 'prerelease'):
            self.release[key] = True
            with self.assertRaisesRegex(ValueError, 'not public'):
                s.public_sources(self.tag, self.work, self.open)
            self.release[key] = False

    def test_prerelease_version_requires_github_prerelease(self):
        tag = 'v1.2.3-beta.1'
        self.release['tag_name'] = tag
        for asset in self.release['assets']:
            asset['browser_download_url'] = asset['browser_download_url'].replace(self.tag, tag)
        self.tag = tag
        with self.assertRaisesRegex(ValueError, 'not public'):
            s.public_sources(tag, self.work, self.open)
        self.release['prerelease'] = True
        s.public_sources(tag, self.work, self.open)
        for bad in ('v1.2.3-beta', 'v1.2.3-preview.1'):
            with self.subTest(tag=bad), self.assertRaisesRegex(ValueError, 'invalid release tag'):
                s.public_sources(bad, self.work, self.open)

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
        (self.runtime / 'native-advisories.json').write_bytes(b'changed')
        with self.assertRaisesRegex(ValueError, 'local bound source asset changed'):
            s.public_sources(self.tag, self.work, self.open)

    def test_ffmpeg_source_receipt_substitution(self):
        (self.sources / s.BINDING).unlink()
        (self.sources / 'ffmpeg-arm64-source.tar.gz').write_bytes(b'changed')
        with self.assertRaisesRegex(ValueError, 'differs from producer receipt'):
            self.bind()

    def test_other_candidate_native_evidence(self):
        path = self.work / 'sboms/amd64-native-evidence.json'
        original = s.native.read_json(path)
        for change in (dict(format='other'), dict(run_attempt='2'), dict(architecture='arm64'), dict(decoder_sha256='3'*64)):
            with self.subTest(change=change):
                path.unlink()
                s.native.write_json(path, dict(original, **change))
                (self.sources / s.BINDING).unlink(missing_ok=True)
                with self.assertRaisesRegex(ValueError, 'different candidate'):
                    self.bind()

    def test_inconsistent_ffmpeg_advisory_binding(self):
        path = self.work / 'sboms/arm64-native-evidence.json'
        record = s.native.read_json(path)
        record['ffmpeg_advisory_record']['attempt'] = '2'
        path.write_text(json.dumps(record))
        (self.sources / s.BINDING).unlink()
        with self.assertRaisesRegex(ValueError, 'does not match native platform'):
            self.bind()


if __name__ == '__main__':
    unittest.main()
