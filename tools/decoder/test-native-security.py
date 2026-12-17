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
import tarfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('native_security', Path(__file__).with_name('native-security.py'))
security = importlib.util.module_from_spec(spec)
spec.loader.exec_module(security)


# Synthetic raw records are local fixtures only. Production source acquisition
# uses the real NVD/CNA/vendor clients and does not trust these identities.
def fixture_observations(security, components, matches):
    nvd = {origin: {ident: {'id': ident, 'vulnStatus': 'Analyzed',
        'descriptions': [{'lang': 'en', 'value': 'Synthetic advisory'}],
        'configurations': [], 'references': []} for ident in matches[origin]}
        for origin in components}
    cna = {ident: {'cveMetadata': {'cveId': ident, 'state': 'PUBLISHED', 'assignerShortName': 'fixture'},
        'containers': {'cna': {'descriptions': [{'lang': 'en', 'value': 'Synthetic reviewed record'}],
            'affected': [{'versions': [{'version': '0', 'status': 'affected'}]}],
            'references': [{'url': 'https://example.invalid/advisory'}]}}}
        for ident in security.FFMPEG_REVIEWED_RECORD_SHA256 if 'ffmpeg' in components}
    vendor = {'distroversion': 'v3.24', 'reponame': 'main', 'packages': [
        {'pkg': {'name': origin, 'secfixes': {components[origin][0]: ['CVE-2099-1234']}}}
        for origin in sorted(set(components) - {'ffmpeg'})]}
    pins = {ident: security.reviewed_record_identity(json.dumps(record), ident) for ident, record in cna.items()}
    return {'nvd': nvd, 'alpine': vendor, 'cna': cna}, pins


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

    def test_raw_scope_and_refresh_comparison(self):
        import copy
        import datetime as dt
        components = self.components
        matches = {'musl': ['CVE-2099-1234'], 'ffmpeg': list(security.FFMPEG_REVIEWED_RECORD_SHA256)}
        raw, pins = fixture_observations(security, components, matches)
        now = dt.datetime.now(dt.timezone.utc)
        previous = {'observations': raw, 'retrieved': (now - dt.timedelta(days=1)).isoformat().replace('+00:00', 'Z')}
        current = {'observations': copy.deepcopy(raw), 'retrieved': now.isoformat().replace('+00:00', 'Z')}
        with patch.object(security, 'FFMPEG_REVIEWED_RECORD_SHA256', pins):
            security.compare_observations(previous, current, now, components)
            # Irrelevant metadata does not change the scoped reviewed CNA identity.
            next(iter(current['observations']['cna'].values()))['cveMetadata']['dateUpdated'] = '2099-01-01'
            security.compare_observations(previous, current, now, components)
            for mutate in (
                lambda x: x['nvd']['musl']['CVE-2099-1234']['descriptions'][0].update(value='changed'),
                lambda x: x['nvd'].pop('musl'),
                lambda x: x['nvd']['musl'].clear(),
                lambda x: x['alpine']['packages'][0]['pkg']['secfixes'][components['musl'][0]].append('CVE-2099-1235'),
                lambda x: x['cna'].clear(),
                lambda x: next(iter(x['cna'].values()))['containers']['cna']['descriptions'][0].update(value='changed'),
            ):
                changed = copy.deepcopy(current)
                mutate(changed['observations'])
                with self.assertRaises((ValueError, KeyError)):
                    security.compare_observations(previous, changed, now, components)
            for days in (2, 8):
                changed = dict(current, retrieved=(now-dt.timedelta(days=days)).isoformat().replace('+00:00', 'Z'))
                with self.assertRaises(ValueError):
                    security.compare_observations(previous, changed, now, components)
            with self.assertRaises((ValueError, KeyError)):
                security.compare_observations({'retrieved': previous['retrieved']}, current, now, components)
            payload = copy.deepcopy(raw['alpine'])
            payload['packages'].append({'pkg': {'name': 'unrelated', 'secfixes': {'1': ['CVE-2099-1111']}}})
            def fetch(url):
                if url == security.SECDB:
                    return json.dumps(payload).encode()
                return json.dumps(raw['cna'][url.rsplit('/',1)[1][:-5]]).encode()
            def records(cpe):
                return list(raw['nvd']['musl' if 'musl' in cpe else 'ffmpeg'].values())
            with patch.object(security, 'identities', return_value=components):
                self.assertEqual(security.refresh(previous, records=records, fetch_bytes=fetch)['observations'], raw)

    def test_production_shape_query_retains_original_observations(self):
        components = self.components
        ids = list(security.FFMPEG_REVIEWED_RECORD_SHA256)
        raw, pins = fixture_observations(security, components, {'musl': ['CVE-2099-1234'], 'ffmpeg': ids})
        def fetch(url):
            return json.dumps(raw['alpine'] if url == security.SECDB else raw['cna'][url.rsplit('/',1)[1][:-5]]).encode()
        def records(cpe):
            return list(raw['nvd']['musl' if 'musl' in cpe else 'ffmpeg'].values())
        with patch.object(security.source, 'COMPONENTS', {'musl': self.component}), \
             patch.object(security, 'FFMPEG_REVIEWED_RECORD_SHA256', pins), contextlib.redirect_stdout(io.StringIO()):
            report = security.query(self.root, fetch_bytes=fetch, records=records, components=components,
                                    ffmpeg_review=lambda version, ids: set(security.FFMPEG_REVIEW['advisories']))
        self.assertEqual(report['observations'], raw)
        self.assertEqual(report['components']['musl']['vendor_fixed_matches'], ['CVE-2099-1234'])
        self.assertEqual(report['components']['ffmpeg']['reviewed_record_sha256'], pins)

    def test_exact_native_component_pin_inventory(self):
        self.assertEqual(set(security.identities()), {'ffmpeg', 'musl', 'gcc'})

    def test_public_diagnostic_is_bounded_and_withholds_urls(self):
        self.assertEqual(security.diagnostic_detail(ValueError('FFmpeg reviewed source hash mismatch')),
                         'FFmpeg reviewed source hash mismatch')
        self.assertEqual(security.diagnostic_detail(ValueError('https://host.invalid/private/path')),
                         'details withheld')
        self.assertEqual(security.diagnostic_detail(ValueError('x' * 161)), 'details withheld')
        self.assertEqual(security.diagnostic_detail(ValueError(
            'FFmpeg reviewed fix source mismatch: vf_hflip.c sha256=' + 'a' * 64)),
            'FFmpeg reviewed fix source mismatch: vf_hflip.c sha256=' + 'a' * 64)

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

    def test_reviewed_upstream_fix_bound_to_exact_source(self):
        value = b'synthetic corrected source'
        hflip = b'synthetic hflip source\n' + security.HFLIP_OLD_LINE
        fixed_hflip = hflip.replace(security.HFLIP_OLD_LINE, security.HFLIP_NEW_LINE)
        archive = self.root / 'source.tar.xz'
        with tarfile.open(archive, 'w:xz') as tar:
            for path, contents in (('libavformat/iamf_parse.c', value),
                                   ('libavfilter/vf_hflip.c', hflip)):
                member = tarfile.TarInfo('ffmpeg-9.1/' + path)
                member.size = len(contents)
                tar.addfile(member, io.BytesIO(contents))
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        review = dict(security.FFMPEG_REVIEW, source_sha256=digest,
                      fixed_source_sha256=hashlib.sha256(value).hexdigest(),
                      hflip_fixed_source_sha256=hashlib.sha256(fixed_hflip).hexdigest())
        ids = list(review['advisories']) + ['CVE-2099-1234']
        def download(url, dest, algorithm, expected, limit):
            dest.write_bytes(archive.read_bytes())
        with patch.object(security, 'FFMPEG_REVIEW', review), patch.object(security.verify, 'SOURCE', {'ffmpeg-9.1.tar.xz': digest}):
            self.assertEqual(security.ffmpeg_review_matches('9.1', ids, download), set(review['advisories']))
            self.assertEqual(security.ffmpeg_review_matches('9.2', ids, download), set())
            with patch.dict(review, {'patch_sha256': '0' * 64}):
                self.assertEqual(security.ffmpeg_review_matches('9.1', ids, download), set())
            with patch.dict(review, {'fixed_source_sha256': '0' * 64}):
                with self.assertRaisesRegex(ValueError, 'fix source mismatch'):
                    security.ffmpeg_review_matches('9.1', ids, download)
            with patch.dict(review, {'hflip_fixed_source_sha256': '0' * 64}):
                with self.assertRaisesRegex(ValueError, 'fix source mismatch: vf_hflip.c'):
                    security.ffmpeg_review_matches('9.1', ids, download)

    def test_reviewed_match_retained_in_report_new_match_blocks(self):
        ids = list(security.FFMPEG_REVIEW['advisories'])
        with patch.object(security.source, 'COMPONENTS', {'musl': self.component}), contextlib.redirect_stdout(io.StringIO()):
            result = security.query(self.root, nvd=lambda cpe: ids + ['CVE-2099-1234'] if 'ffmpeg' in cpe else [],
                fetch_bytes=lambda url: json.dumps(self.payload).encode(), components=self.components,
                ffmpeg_review=lambda version, matched: set(ids))['components']['ffmpeg']
        self.assertEqual(result['upstream_matches'], ids + ['CVE-2099-1234'])
        self.assertEqual(result['upstream_fixed_matches'], ids)
        self.assertEqual(result['unresolved'], ['CVE-2099-1234'])
        self.assertEqual(result['upstream_fix_evidence']['fix_commit'], security.FFMPEG_REVIEW['fix_commit'])

    def test_build_exclusion_stays_pending_and_unknown_match_stays_unresolved(self):
        excluded = sorted(security.FFMPEG_EXCLUSIONS)[0]
        unknown = 'CVE-2099-9876'
        ids = [excluded, unknown]
        with patch.object(security.source, 'COMPONENTS', {'musl': self.component}), \
             contextlib.redirect_stdout(io.StringIO()):
            result = security.query(self.root, nvd=lambda cpe: ids if 'ffmpeg' in cpe else [],
                fetch_bytes=lambda url: json.dumps(self.payload).encode(), components=self.components,
                ffmpeg_review=lambda version, matched: set())
        row = result['components']['ffmpeg']
        self.assertEqual(result['state'], 'pending')
        self.assertEqual(row['excluded_pending'], [excluded])
        self.assertEqual(row['unresolved'], [unknown])
        with patch.object(security.verify, 'sha', return_value='0' * 64), \
             patch.object(security.source, 'COMPONENTS', {'musl': self.component}), \
             contextlib.redirect_stdout(io.StringIO()):
            changed = security.query(self.root, nvd=lambda cpe: ids if 'ffmpeg' in cpe else [],
                fetch_bytes=lambda url: json.dumps(self.payload).encode(), components=self.components,
                ffmpeg_review=lambda version, matched: set())
        changed_row = changed['components']['ffmpeg']
        self.assertEqual(changed['state'], 'final')
        self.assertEqual(changed_row['excluded_pending'], [])
        self.assertEqual(changed_row['unresolved'], ids)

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

    def test_primary_record_identity_ignores_unrelated_metadata_but_binds_material(self):
        record = {
            'cveMetadata': {'cveId': 'CVE-2099-1234', 'state': 'PUBLISHED',
                            'assignerShortName': 'AISLE', 'dateUpdated': '2026-12-01T00:00:00Z'},
            'containers': {'cna': {
                'title': 'FFmpeg filter issue',
                'descriptions': [{'lang': 'en', 'value': 'Affected implementation in filter x.'}],
                'affected': [{'vendor': 'FFmpeg', 'product': 'FFmpeg', 'versions': [
                    {'version': '0', 'status': 'affected', 'versionType': 'custom', 'lessThanOrEqual': '9.1'}],
                    'defaultStatus': 'unaffected'}],
                'problemTypes': [{'descriptions': [{'lang': 'en', 'type': 'CWE', 'cweId': 'CWE-787'}]}],
                'references': [{'url': 'https://github.com/FFmpeg/FFmpeg/commit/' + 'a' * 40, 'tags': ['Patch']}],
                'metrics': [{'cvssV4_0': {'version': '4.0', 'baseScore': 7.3}}],
                'credits': [{'value': 'ignored credit'}]}}}
        raw = json.dumps(record).encode()
        identity = security.reviewed_record_identity(raw, 'CVE-2099-1234')
        churn = json.loads(raw)
        churn['cveMetadata']['dateUpdated'] = '2026-12-14T00:00:00Z'
        churn['containers']['cna']['credits'].append({'value': 'another ignored credit'})
        churn_raw = json.dumps(churn).encode()
        self.assertEqual(identity, security.reviewed_record_identity(churn_raw, 'CVE-2099-1234'))
        for change in (
            lambda c: c['containers']['cna']['descriptions'][0].update(value='Changed implementation'),
            lambda c: c['containers']['cna']['affected'][0]['versions'][0].update(lessThanOrEqual='9.2'),
            lambda c: c['containers']['cna']['affected'][0]['versions'][0].update(status='unaffected'),
            lambda c: c['containers']['cna']['references'].append({'url': 'https://example.invalid/fix'}),
            lambda c: c['containers']['cna']['problemTypes'][0]['descriptions'][0].update(cweId='CWE-20'),
            lambda c: c['containers']['cna']['metrics'][0]['cvssV4_0'].update(baseScore=1.0),
        ):
            changed = json.loads(raw)
            change(changed)
            with self.subTest(change=change):
                self.assertNotEqual(identity, security.reviewed_record_identity(
                    json.dumps(changed).encode(), 'CVE-2099-1234'))

    def test_reviewed_primary_record_change_requires_reassessment(self):
        ident = 'CVE-2099-1234'
        record = {'cveMetadata': {'cveId': ident, 'state': 'PUBLISHED', 'assignerShortName': 'AISLE'},
                  'containers': {'cna': {'descriptions': [{'lang': 'en', 'value': 'reviewed'}],
                      'affected': [{'versions': [{'version': '0', 'status': 'affected'}]}],
                      'references': [{'url': 'https://example.invalid/fix'}]}}}
        expected = security.reviewed_record_identity(json.dumps(record).encode(), ident)
        changed = json.loads(json.dumps(record))
        changed['containers']['cna']['descriptions'][0]['value'] = 'changed under same identifier'
        with patch.object(security, 'FFMPEG_REVIEWED_RECORD_SHA256', {ident: expected}):
            self.assertEqual(security.reviewed_record_identities(lambda _: json.dumps(record).encode()),
                             {ident: expected})
            with self.assertRaisesRegex(ValueError, 'independent reassessment'):
                security.reviewed_record_identities(lambda _: json.dumps(changed).encode())

    def test_reviewed_material_survives_actual_query_receipt_construction(self):
        ident = 'CVE-2099-1234'
        record = {'cveMetadata': {'cveId': ident, 'state': 'PUBLISHED', 'assignerShortName': 'AISLE'},
                  'containers': {'cna': {'descriptions': [{'lang': 'en', 'value': 'reviewed'}],
                      'affected': [{'versions': [{'version': '0', 'status': 'affected'}]}],
                      'references': [{'url': 'https://example.invalid/fix'}]}}}
        expected = security.reviewed_record_identity(json.dumps(record).encode(), ident)
        with patch.object(security, 'FFMPEG_REVIEWED_RECORD_SHA256', {ident: expected}), \
             patch.object(security.source, 'COMPONENTS', {'musl': self.component}), \
             contextlib.redirect_stdout(io.StringIO()):
            result = security.query(self.root,
                nvd=lambda _: [ident],
                fetch_bytes=lambda url: json.dumps(self.payload).encode(),
                components=self.components,
                ffmpeg_review=lambda _version, _matched: set(),
                reviewed_record_fetch=lambda _url: json.dumps(record).encode())
        row = result['components']['ffmpeg']
        self.assertEqual(row['reviewed_record_sha256'], {ident: expected})
        self.assertEqual(row['excluded_pending'], [])
        self.assertEqual(row['unresolved'], [ident])


if __name__ == '__main__':
    unittest.main()
