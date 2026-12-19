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
# uses the real NVD/CNA clients and does not trust these identities.
def fixture_observations(security, components, matches):
    nvd = {origin: {ident: {'id': ident, 'vulnStatus': 'Analyzed',
        'descriptions': [{'lang': 'en', 'value': 'Synthetic advisory'}],
        'configurations': [], 'references': []} for ident in matches[origin]}
        for origin in components}
    cna = {ident: {'cveMetadata': {'cveId': ident, 'state': 'PUBLISHED', 'assignerShortName': 'fixture'},
        'containers': {'cna': {'descriptions': [{'lang': 'en', 'value': 'Synthetic reviewed record'}],
            'affected': [{'versions': [{'version': '0', 'status': 'affected'}]}],
            'references': [{'url': 'https://example.invalid/advisory'}]}}}
        for ident in security.FFMPEG_REVIEWED_RECORD_SHA256}
    pins = {ident: security.reviewed_record_identity(json.dumps(record), ident) for ident, record in cna.items()}
    return {'nvd': nvd, 'cna': cna}, pins


class NativeSecurity(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.archive = self.root / 'ffmpeg-9.1.tar.xz'
        self.components = {'ffmpeg': ('9.1', 'ffmpeg:ffmpeg', '9.1')}

    def query(self, nvd=lambda cpe: [], **kwargs):
        kwargs.setdefault('ffmpeg_review', lambda version, ids, archive: set())
        kwargs.setdefault('components', self.components)
        with contextlib.redirect_stdout(io.StringIO()):
            return security.query(self.archive, nvd=nvd, **kwargs)

    def test_raw_scope_and_refresh_comparison(self):
        import copy
        import datetime as dt
        components = self.components
        matches = {'ffmpeg': list(security.FFMPEG_REVIEWED_RECORD_SHA256)}
        raw, pins = fixture_observations(security, components, matches)
        now = dt.datetime.now(dt.timezone.utc)
        previous = {'observations': raw, 'retrieved': (now - dt.timedelta(days=1)).isoformat().replace('+00:00', 'Z')}
        current = {'observations': copy.deepcopy(raw), 'retrieved': now.isoformat().replace('+00:00', 'Z')}
        with patch.object(security, 'FFMPEG_REVIEWED_RECORD_SHA256', pins):
            security.compare_observations(previous, current, now, components)
            # Metadata and wording do not change the reviewed CNA decision identity.
            next(iter(current['observations']['cna'].values()))['cveMetadata']['dateUpdated'] = '2099-01-01'
            next(iter(current['observations']['cna'].values()))['containers']['cna']['descriptions'][0].update(value='reworded')
            security.compare_observations(previous, current, now, components)
            for mutate in (
                lambda x: next(iter(x['nvd']['ffmpeg'].values()))['descriptions'][0].update(value='changed'),
                lambda x: x['nvd'].pop('ffmpeg'),
                lambda x: x['nvd']['ffmpeg'].clear(),
                lambda x: x.update(alpine={}),
                lambda x: x['cna'].clear(),
                lambda x: next(iter(x['cna'].values()))['containers']['cna']['affected'][0]['versions'][0].update(status='unaffected'),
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
            def fetch(url):
                return json.dumps(raw['cna'][url.rsplit('/',1)[1][:-5]]).encode()
            def records(cpe):
                return list(raw['nvd']['ffmpeg'].values())
            with patch.object(security, 'identities', return_value=components):
                self.assertEqual(security.refresh(previous, records=records, fetch_bytes=fetch)['observations'], raw)

    def test_production_shape_query_retains_original_observations(self):
        components = self.components
        ids = list(security.FFMPEG_REVIEWED_RECORD_SHA256)
        raw, pins = fixture_observations(security, components, {'ffmpeg': ids})
        def fetch(url):
            return json.dumps(raw['cna'][url.rsplit('/',1)[1][:-5]]).encode()
        def records(cpe):
            return list(raw['nvd']['ffmpeg'].values())
        with patch.object(security, 'FFMPEG_REVIEWED_RECORD_SHA256', pins), contextlib.redirect_stdout(io.StringIO()):
            report = security.query(self.archive, fetch_bytes=fetch, records=records, components=components,
                                    ffmpeg_review=lambda version, ids, archive: set(security.FFMPEG_REVIEW['advisories']))
        self.assertEqual(report['observations'], raw)
        self.assertEqual(set(report), {'state', 'retrieved', 'components', 'observations'})
        self.assertEqual(report['components']['ffmpeg']['reviewed_record_sha256'], pins)

    def test_exact_native_component_pin_inventory(self):
        self.assertEqual(security.identities(), {'ffmpeg': ('9.1', 'ffmpeg:ffmpeg', '9.1')})
        with self.assertRaisesRegex(ValueError, 'unexpected native advisory components'):
            self.query(components=dict(self.components, musl=('1', 'musl-libc:musl', '1')))

    def test_public_diagnostic_is_bounded_and_withholds_urls(self):
        self.assertEqual(security.diagnostic_detail(ValueError('FFmpeg reviewed source hash mismatch')),
                         'FFmpeg reviewed source hash mismatch')
        self.assertEqual(security.diagnostic_detail(ValueError('https://host.invalid/private/path')),
                         'details withheld')
        self.assertEqual(security.diagnostic_detail(ValueError('x' * 161)), 'details withheld')
        self.assertEqual(security.diagnostic_detail(ValueError(
            'FFmpeg reviewed fix source mismatch: vf_hflip.c sha256=' + 'a' * 64)),
            'FFmpeg reviewed fix source mismatch: vf_hflip.c sha256=' + 'a' * 64)

    def test_upstream_only_match_not_suppressed(self):
        result = self.query(nvd=lambda _: ['CVE-2099-1234', 'CVE-2099-1236'])['components']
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
        with patch.object(security, 'FFMPEG_REVIEW', review), patch.object(security.verify, 'SOURCE', {'ffmpeg-9.1.tar.xz': digest}):
            self.assertEqual(security.ffmpeg_review_matches('9.1', ids, archive), set(review['advisories']))
            self.assertEqual(security.ffmpeg_review_matches('9.2', ids, archive), set())
            with patch.dict(review, {'patch_sha256': '0' * 64}):
                self.assertEqual(security.ffmpeg_review_matches('9.1', ids, archive), set())
            with patch.dict(review, {'fixed_source_sha256': '0' * 64}):
                with self.assertRaisesRegex(ValueError, 'fix source mismatch'):
                    security.ffmpeg_review_matches('9.1', ids, archive)
            with patch.dict(review, {'hflip_fixed_source_sha256': '0' * 64}):
                with self.assertRaisesRegex(ValueError, 'fix source mismatch: vf_hflip.c'):
                    security.ffmpeg_review_matches('9.1', ids, archive)

    def test_reviewed_match_retained_in_report_new_match_blocks(self):
        ids = list(security.FFMPEG_REVIEW['advisories'])
        result = self.query(nvd=lambda cpe: ids + ['CVE-2099-1234'],
                            ffmpeg_review=lambda version, matched, archive: set(ids))['components']['ffmpeg']
        self.assertEqual(result['upstream_matches'], ids + ['CVE-2099-1234'])
        self.assertEqual(result['upstream_fixed_matches'], ids)
        self.assertEqual(result['unresolved'], ['CVE-2099-1234'])
        self.assertEqual(result['upstream_fix_evidence']['fix_commit'], security.FFMPEG_REVIEW['fix_commit'])

    def test_build_exclusion_stays_pending_and_unknown_match_stays_unresolved(self):
        excluded = sorted(security.FFMPEG_EXCLUSIONS)[0]
        unknown = 'CVE-2099-9876'
        ids = [excluded, unknown]
        result = self.query(nvd=lambda cpe: ids)
        row = result['components']['ffmpeg']
        self.assertEqual(result['state'], 'pending')
        self.assertEqual(row['excluded_pending'], [excluded])
        self.assertEqual(row['unresolved'], [unknown])
        with patch.object(security.verify, 'sha', return_value='0' * 64):
            changed = self.query(nvd=lambda cpe: ids)
        changed_row = changed['components']['ffmpeg']
        self.assertEqual(changed['state'], 'final')
        self.assertEqual(changed_row['excluded_pending'], [])
        self.assertEqual(changed_row['unresolved'], ids)

    def test_duplicate_upstream_ids_rejected(self):
        with self.assertRaisesRegex(ValueError, 'invalid native upstream'):
            self.query(nvd=lambda _: ['CVE-2099-1234'] * 2)

    def test_primary_record_identity_ignores_wording_but_binds_decision_fields(self):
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
        churn['containers']['cna']['title'] = 'Reworded title'
        churn['containers']['cna']['descriptions'][0]['value'] = 'Reworded description'
        churn['containers']['cna']['problemTypes'][0]['descriptions'][0]['cweId'] = 'CWE-20'
        churn['containers']['cna']['metrics'][0]['cvssV4_0']['baseScore'] = 1.0
        churn['containers']['cna']['references'][0]['tags'] = []
        churn['containers']['cna']['references'].append({'url': 'https://example.invalid/discussion'})
        churn_raw = json.dumps(churn).encode()
        self.assertEqual(identity, security.reviewed_record_identity(churn_raw, 'CVE-2099-1234'))
        for change in (
            lambda c: c['cveMetadata'].update(assignerShortName='other'),
            lambda c: c['containers']['cna']['affected'][0]['versions'][0].update(lessThanOrEqual='9.2'),
            lambda c: c['containers']['cna']['affected'][0]['versions'][0].update(status='unaffected'),
            lambda c: c['containers']['cna']['affected'][0].update(programFiles=['libavfilter/other.c']),
            lambda c: c['containers']['cna']['references'].append(
                {'url': 'https://github.com/FFmpeg/FFmpeg/commit/' + 'b' * 40}),
            lambda c: c['containers']['cna']['references'].append(
                {'url': 'https://github.com/FFmpeg/FFmpeg/blob/n9.1/libavfilter/other.c#L1'}),
            lambda c: c['containers']['cna'].update(references=[{'url': 'https://example.invalid/fix'}]),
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
        changed['containers']['cna']['affected'][0]['versions'][0]['status'] = 'unaffected'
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
        with patch.object(security, 'FFMPEG_REVIEWED_RECORD_SHA256', {ident: expected}):
            result = self.query(nvd=lambda _: [ident],
                                reviewed_record_fetch=lambda _url: json.dumps(record).encode())
        row = result['components']['ffmpeg']
        self.assertEqual(row['reviewed_record_sha256'], {ident: expected})
        self.assertEqual(row['excluded_pending'], [])
        self.assertEqual(row['unresolved'], [ident])


class RecordLocation(unittest.TestCase):
    def test_cvelist_shards_follow_the_sequence(self):
        url = security.cve_record_url
        base = 'https://raw.githubusercontent.com/CVEProject/cvelistV5/main/cves/'
        for ident, path in (('CVE-2026-151018', '2026/151xxx/CVE-2026-151018.json'),
                            ('CVE-2025-25468', '2025/25xxx/CVE-2025-25468.json'),
                            ('CVE-2027-0123', '2027/0xxx/CVE-2027-0123.json'),
                            ('CVE-2026-152000', '2026/152xxx/CVE-2026-152000.json'),
                            ('CVE-2028-1234567', '2028/1234xxx/CVE-2028-1234567.json')):
            self.assertEqual(url(ident), base + path)
        for ident in ('CVE-2026-12', 'cve-2026-151018', 'CVE-2026-151018/../x'):
            with self.assertRaises(ValueError):
                url(ident)


if __name__ == '__main__':
    unittest.main()
