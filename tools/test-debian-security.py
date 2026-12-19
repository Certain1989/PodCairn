#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic vendor evidence, with the real dpkg version comparator."""
import copy
import hashlib
import datetime as dt
import io
import json
import tarfile
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch

security = runpy.run_path(str(Path(__file__).with_name('debian-security.py')))


def issue(status, fixed=None, *, version='2.41-12+deb13u6', **fields):
    row = {'status': status, 'repositories': {'trixie': version}, **fields}
    if fixed is not None:
        row['fixed_version'] = fixed
    return {'releases': {'trixie': row}}


class Assessment(unittest.TestCase):
    def test_exact_debian_versions_and_no_dsa(self):
        data = {'glibc': {
            'CVE-2000-0001': issue('resolved', '2.41-12+deb13u2'),
            'CVE-2000-0002': issue('resolved', '2.41-12+deb13u10'),
            'CVE-2000-0003': issue('open', nodsa='Minor issue', urgency='unimportant'),
            'CVE-2000-0004': issue('undetermined'),
            'CVE-2000-0005': issue('resolved', '0'),
            'CVE-2000-0006': issue('resolved', '0', version='2.41-12+deb13u7'),
            'CVE-2000-0007': {'releases': {'bookworm': {}}},
            'CVE-2000-0008': issue('unknown'),
        }}
        rows = security['assess_source'](data, 'glibc', '2.41-12+deb13u6')
        self.assertEqual([x['status'] for x in rows], ['vendor-fixed', 'unresolved', 'unresolved',
            'unresolved', 'vendor-not-affected', 'unresolved', 'unresolved', 'unresolved'])
        self.assertEqual(rows[1]['reason'], 'older-than-fix')
        self.assertEqual(rows[2]['nodsa'], 'Minor issue')
        self.assertEqual(rows[5]['reason'], 'historical-not-affected-unproven')
        self.assertTrue(security['version_at_least']('1:1.0-1', '9.9-9'))
        self.assertFalse(security['version_at_least']('1.0~rc1-1', '1.0-1'))

    def test_closure_and_linked_scope(self):
        pkgs = [{'name': p, 'architecture': 'amd64', 'version': v, 'source': s,
                 'source_version': v, 'sha256': 'a'*64, 'bytes': 1}
                for p, s, v in [('libc6-dev', 'glibc', '2.41-12+deb13u6'),
                                ('libgcc-14-dev', 'gcc-14', '14.2.0-19'),
                                ('make', 'make-dfsg', '4.4-1')]]
        closure = {'architecture': 'amd64', 'role': 'native', 'packages': pkgs,
                   'sources': [{'name': p['source'], 'version': p['source_version']} for p in pkgs]}
        raw = json.dumps(closure).encode()
        rows = '\n'.join('\t'.join(('b'*64, '/usr/lib/'+name, p['name']+':amd64', 'amd64',
                         p['version'], p['source'], p['source_version']))
                         for name, p in zip(('libc.a', 'libgcc.a'), pkgs))
        tracker = {'glibc': {'CVE-2000-0001': issue('open')},
                   'gcc-14': {'CVE-2000-0002': issue('resolved', '14.2.0-18', version='14.2.0-19')},
                   'make-dfsg': {'CVE-2000-0003': issue('open')}}
        record = {'synthetic': True}
        builder = security['assess'](raw, tracker, record, 'amd64', 'native')
        linked = security['assess'](raw, tracker, record, 'amd64', 'native', rows)
        self.assertEqual((builder['unresolved'], linked['unresolved']), (2, 1))
        self.assertEqual(linked['closure_sha256'], security['sha'](raw))
        self.assertEqual(linked['linked_inputs_sha256'], security['sha'](rows.encode()))
        for bad in (rows.replace('libc6-dev:amd64', 'libc6-dev:arm64'), rows.replace('2.41-12+deb13u6', '2.41-12+deb13u7'), rows.splitlines()[1]):
            with self.assertRaises(ValueError):
                security['assess'](raw, tracker, record, 'amd64', 'native', bad)
        with self.assertRaises(ValueError):
            security['assess'](raw, tracker, record, 'arm64', 'native')
        with self.assertRaises(ValueError):
            security['assess'](raw, {}, record, 'amd64', 'native', rows)

    def test_builder_union_retains_vendor_only_scanner_only_and_overlap(self):
        source, version = 'fixture', '1.0-1'
        tracker = {source: {'CVE-2000-0001': issue('open', version=version),
                            'CVE-2000-0002': issue('open', version=version),
                            'CVE-2000-0003': issue('resolved', version, version=version)}}
        advisory = {'components': [{'source': source, 'version': version,
                                    'issues': security['assess_source'](tracker, source, version)}],
                    'unresolved': 2}
        findings = [{'source': source, 'source_version': version, 'VulnerabilityID': ident,
                     'PkgName': pkg, 'type': 'debian', 'InstalledVersion': version}
                    for ident, pkg in [('CVE-2000-0001', 'one'), ('CVE-2000-0001', 'two'),
                                       ('CVE-2000-0003', 'one'), ('CVE-2000-0004', 'one')]]
        findings.append({'type': 'gobinary', 'PkgName': source, 'InstalledVersion': version,
                         'VulnerabilityID': 'CVE-2000-0001'})
        original = copy.deepcopy((advisory, findings))
        groups = security['builder_advisory_union'](advisory, findings)
        keyed = {(row['source'], row['id']): row for row in groups}
        self.assertEqual(len(groups), 5)
        self.assertEqual(sum(len(row['findings']) for row in groups), len(findings))
        self.assertEqual(len(keyed[(source, 'CVE-2000-0001')]['findings']), 2)
        self.assertEqual(keyed[(source, 'CVE-2000-0002')]['findings'], [])
        self.assertEqual(keyed[(source, 'CVE-2000-0003')]['vendor']['status'], 'vendor-fixed')
        self.assertIsNone(keyed[(source, 'CVE-2000-0004')]['vendor'])
        self.assertIsNone(keyed[('gobinary:' + source, 'CVE-2000-0001')]['vendor'])
        self.assertEqual((advisory, findings), original)
        with self.assertRaisesRegex(ValueError, 'inventory mismatch'):
            security['builder_advisory_union'](dict(advisory, unresolved=0), findings)

    def test_tracker_freshness_identity_and_shape(self):
        tracker = {'glibc': {'CVE-2000-0001': issue('open')}, 'gcc-14': {'CVE-2000-0002': issue('open')}}
        tracker.update({f'synthetic-{i}': {} for i in range(1000)})
        raw = json.dumps(tracker).encode()
        now = dt.datetime(2026, 1, 1, tzinfo=dt.timezone.utc)
        record = {'url': security['URL'], 'suite': 'trixie', 'sha256': security['sha'](raw),
                  'bytes': len(raw), 'retrieved': '2026-01-01T00:00:00Z'}
        with tempfile.TemporaryDirectory() as work:
            path = Path(work)
            (path/'debian-tracker.json').write_bytes(raw)
            receipt = path/'retrieval.json'; receipt.write_text(json.dumps(record))
            self.assertEqual(security['load_tracker'](path, now), (tracker, record))
            for change in ({'retrieved': '2025-12-24T00:00:00Z'}, {'retrieved': '2026-01-02T00:00:00Z'},
                           {'url': 'https://example.invalid/'}, {'bytes': 1}, {'sha256': '0'*64}):
                receipt.write_text(json.dumps(record | change))
                with self.assertRaises(ValueError):
                    security['load_tracker'](path, now)
            receipt.write_text(json.dumps(record))
            (path/'debian-tracker.json').write_bytes(raw+b' ')
            with self.assertRaises(ValueError):
                security['load_tracker'](path, now)
        with self.assertRaises(ValueError):
            security['decode'](b'{"a":1,"a":2}')
        with self.assertRaises(ValueError):
            security['validate_tracker']({'glibc': {}, 'gcc-14': {}})


class HistoricalVendorReview(unittest.TestCase):
    def fixture(self):
        source, version, ident = 'fixture', '1.0-1', 'CVE-2000-0001'
        package = {'name': source, 'architecture': 'all', 'version': version,
                   'source': source, 'source_version': version, 'sha256': 'a'*64, 'bytes': 1}
        closure = {'architecture': 'amd64', 'role': 'native', 'packages': [package],
                   'sources': [{'name': source, 'version': version, 'files': {
                       'fixture.dsc': {'sha256': 'b'*64, 'bytes': 1}}}]}
        old = {source: {ident: issue('resolved', '0', version=version)}}
        old[source][ident]['description'] = 'Synthetic affected implementation'
        receipt = {'url': security['URL'], 'suite': security['SUITE'], 'sha256': 'c'*64,
                   'bytes': 1, 'retrieved': '2026-01-01T00:00:00Z'}
        history = security['capture_vendor_history']([closure], old, receipt)
        tracker = copy.deepcopy(old)
        tracker[source][ident]['releases']['trixie']['repositories']['trixie'] = '1.0-2'
        current = dict(receipt, sha256='d'*64, retrieved='2026-01-02T00:00:00Z')
        return closure, history, tracker, current, source, version, ident

    def test_exact_historical_observation_and_unrelated_change(self):
        closure, history, tracker, current, source, version, ident = self.fixture()
        groups = lambda c, t, f=[]: security['builder_advisory_union'](
            security['assess'](json.dumps(c).encode(), t, current, c['architecture'], c['role']), f)
        review = lambda c, h, t, f=[]: security['review_vendor_history'](h, c, t, current, groups(c, t, f))
        original = copy.deepcopy((history, tracker))
        result = review(closure, history, tracker)
        self.assertEqual([(x['id'], x['status']) for x in result], [(ident, 'historical-vendor-not-affected')])
        self.assertEqual((history, tracker), original)
        # An unrelated installed source, role or repository refresh is not a
        # change to this exact historical binary/source identity.
        changed = copy.deepcopy(closure)
        changed['role'] = 'go'
        changed['packages'].append(dict(changed['packages'][0], name='other', source='other'))
        changed['sources'].append(dict(changed['sources'][0], name='other'))
        self.assertEqual(len(review(changed, history, tracker)), 1)
        refreshed = security['capture_vendor_history']([changed], tracker, current, history)
        self.assertEqual(refreshed, history)
        self.assertEqual(len(review(changed, refreshed, tracker)), 1)
        for update in ({'description': 'changed'}, {'debianbug': 123}):
            changed = copy.deepcopy(tracker); changed[source][ident].update(update)
            self.assertEqual(review(closure, history, changed), [])
        for change in ({'status': 'open'}, {'fixed_version': '1.0-2'}, {'urgency': 'high'}):
            changed = copy.deepcopy(tracker); changed[source][ident]['releases']['trixie'].update(change)
            self.assertEqual(review(closure, history, changed), [])
        changed = copy.deepcopy(closure); changed['packages'][0]['sha256'] = 'e'*64
        self.assertEqual(review(changed, history, tracker), [])
        changed = copy.deepcopy(closure); changed['sources'][0]['files']['fixture.dsc']['sha256'] = 'e'*64
        self.assertEqual(review(changed, history, tracker), [])
        finding = {'source': source, 'source_version': version, 'VulnerabilityID': ident,
                   'PkgName': source, 'InstalledVersion': version, 'type': 'debian'}
        self.assertEqual(review(closure, history, tracker, [finding]), [])
        changed = copy.deepcopy(tracker); changed[source]['CVE-2000-0002'] = copy.deepcopy(changed[source][ident])
        self.assertEqual([x['id'] for x in review(closure, history, changed)], [ident])
        changed = copy.deepcopy(history); changed['observations'][0]['tracker']['retrieved'] = '2026-01-03T00:00:00Z'
        with self.assertRaisesRegex(ValueError, 'historical tracker provenance'):
            review(closure, changed, tracker)
        changed = copy.deepcopy(history); changed['observations'][0]['repositories'] = {'trixie': '1.0-9'}
        with self.assertRaisesRegex(ValueError, 'historical source observation'):
            review(closure, changed, tracker)
        changed = copy.deepcopy(history); changed['observations'].append(copy.deepcopy(changed['observations'][0]))
        with self.assertRaisesRegex(ValueError, 'duplicate historical source observation'):
            review(closure, changed, tracker)



class BuilderLocaleReview(unittest.TestCase):
    def test_exact_builder_locale_metadata_absence(self):
        source, version, ident = 'glibc', '2.41-12+deb13u6', 'CVE-2026-146838'
        image = 'sha256:' + 'a'*64
        tracker = {source: {ident: issue('open', version=version)}}
        group = {'source': source, 'version': version, 'id': ident,
                 'vendor': {'reason': 'open'}, 'findings': [{'PkgName': 'libc6'}]}
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            for path in set(security['LOCALE_RECIPES']['native'] + security['LOCALE_RECIPES']['go']):
                file = root / path; file.parent.mkdir(parents=True, exist_ok=True); file.write_text('fixture')
            inputs = root / 'tools/debian-inputs.json'
            images = {name: {'platforms': {arch: 'sha256:' + marker*64 for arch in ('amd64', 'arm64')}}
                      for name, marker in (('docker.io/library/debian:trixie-slim', 'b'),
                                           ('docker.io/library/golang:1.27.5-trixie', 'c'))}
            inputs.write_text(json.dumps({'images': images}))
            def fixture(arch, role):
                package = {'name': 'libc6', 'architecture': arch, 'version': version,
                           'source': source, 'source_version': version, 'sha256': 'd'*64, 'bytes': 1}
                closure = {'architecture': arch, 'role': role, 'packages': [package],
                           'sources': [{'name': source, 'version': version, 'files': {
                               'fixture.dsc': {'sha256': 'e'*64, 'bytes': 1}}}]}
                raw = json.dumps(closure).encode()
                files = {'architecture': arch, 'role': role, 'image_id': image,
                         'closure_sha256': security['sha'](raw), 'package_declarations': [
                             {'name': 'libc6', 'architecture': arch, 'paths': ['/usr/lib/locale/C.utf8/LC_CTYPE'],
                              'list_sha256': 'f'*64}],
                         'locale_roots': list(security['builder_locale_roots'](arch)),
                         'locale_entries': {'usr/lib/locale': {'type': 'directory', 'mode': 493},
                                            'usr/lib/locale/C.utf8/LC_CTYPE': {'type': 'file', 'mode': 420,
                                                'bytes': 1, 'sha256': 'f'*64}}}
                return closure, files
            def actual(c, f):
                return security['builder_locale_identity'](f, json.dumps(c).encode(), c['architecture'],
                                                          c['role'], image, root, version)
            review = {'format': 1, 'source': source, 'version': version, 'id': ident,
                      'record_sha256': security['history_fingerprint'](tracker[source][ident]),
                      'affected': 'fixture generated metadata', 'reason': 'fixture reviewed absence',
                      'architectures': {a: {r: actual(*fixture(a, r)) for r in ('native', 'go')}
                                        for a in ('amd64', 'arm64')}}
            closure, files = fixture('amd64', 'native')
            verified = actual(closure, files)
            evaluate = lambda x, t=tracker, r=review, groups=[group]: security['review_builder_locale'](
                r, x, groups, t, 'amd64', 'native')
            self.assertEqual(len(evaluate(verified)), 1)
            self.assertEqual(evaluate(verified)[0]['status'], 'affected-locale-data-absent')
            self.assertEqual(evaluate(None), [])
            self.assertEqual(evaluate(actual(*fixture('arm64', 'native'))), [])
            self.assertEqual(evaluate(actual(*fixture('amd64', 'go'))), [])
            for path in ('usr/lib/locale/yi_US', 'usr/lib/locale/locale-archive', 'usr/share/i18n/charmaps/CP1255.gz'):
                changed = copy.deepcopy(files); changed['locale_entries'][path] = {'type': 'file'}
                self.assertFalse(actual(closure, changed)['affected_locale_data_absent'])
                self.assertEqual(evaluate(actual(closure, changed)), [])
            changed = copy.deepcopy(files); del changed['locale_entries']['usr/lib/locale/C.utf8/LC_CTYPE']
            self.assertEqual(evaluate(actual(closure, changed)), [])
            changed = copy.deepcopy(files); changed['image_id'] = 'sha256:' + '0'*64
            with self.assertRaisesRegex(ValueError, 'inventory identity mismatch'):
                actual(closure, changed)
            changed = copy.deepcopy(files); changed['package_declarations'] = []
            with self.assertRaisesRegex(ValueError, 'paths differ'):
                actual(closure, changed)
            changed = copy.deepcopy(closure); changed['packages'][0]['sha256'] = '0'*64
            material = dict(files, closure_sha256=security['sha'](json.dumps(changed).encode()))
            self.assertEqual(evaluate(actual(changed, material)), [])
            changed = copy.deepcopy(closure); changed['sources'][0]['files']['fixture.dsc']['sha256'] = '0'*64
            material = dict(files, closure_sha256=security['sha'](json.dumps(changed).encode()))
            self.assertEqual(evaluate(actual(changed, material)), [])
            changed = copy.deepcopy(tracker); changed[source][ident]['description'] = 'changed affected code'
            self.assertEqual(evaluate(verified, changed), [])
            self.assertEqual(evaluate(verified, {}), [])
            self.assertEqual(evaluate(verified, groups=[]), [])
            changed = dict(review, format=True)
            with self.assertRaisesRegex(ValueError, 'invalid builder locale review'):
                evaluate(verified, r=changed)
            inputs.write_text(json.dumps({'images': images, 'irrelevant': 'new snapshot'}))
            self.assertEqual(evaluate(actual(closure, files)), evaluate(verified))
            images['docker.io/library/debian:trixie-slim']['platforms']['amd64'] = 'sha256:' + '0'*64
            inputs.write_text(json.dumps({'images': images}))
            self.assertEqual(evaluate(actual(closure, files)), [])
            images['docker.io/library/debian:trixie-slim']['platforms']['amd64'] = 'sha256:' + 'b'*64
            inputs.write_text(json.dumps({'images': images}))
            (root / 'tools/debian-provision.sh').write_text('changed')
            self.assertEqual(evaluate(actual(closure, files)), [])


class LinkedReview(unittest.TestCase):
    def fixture(self):
        source, version, ident = 'glibc', '2.41-12+deb13u6', 'CVE-2000-0001'
        record = issue('open', nodsa='Minor issue', urgency='unimportant')
        record['description'] = 'Synthetic affected implementation'
        tracker = {source: {ident: record, 'CVE-2000-0002': issue('open')}}
        evidence = {key: 'a'*64 for key in ('decoder_sha256', 'source_files_sha256', *security['LINKED_MATERIAL'])}
        review = {'format': 1, 'architectures': {'amd64': dict(evidence),
                  'arm64': {key: 'b'*64 for key in evidence}}, 'issues': [{'source': source, 'version': version,
                  'id': ident, 'record_sha256': security['advisory_fingerprint'](record),
                  'affected': 'synthetic component', 'reason': 'synthetic exact build proof'}]}
        report = {'architecture': 'amd64', 'scope': 'linked-runtime', 'tracker': {'synthetic': True},
                  'linked_inputs_sha256': evidence['linked_inputs_sha256'], 'unresolved': 2,
                  'components': [{'source': source, 'version': version,
                                  'issues': security['assess_source'](tracker, source, version)}]}
        return review, evidence, report, tracker

    def test_exact_review_retains_all_unmatched_records(self):
        review, evidence, report, tracker = self.fixture()
        original = copy.deepcopy(report)
        assess = security['assess_linked_review']
        result = assess(review, evidence, report, tracker)
        self.assertEqual(result['unresolved'], 1)
        self.assertEqual([x['status'] for x in result['issues']], ['affected-code-absent', 'unresolved'])
        self.assertEqual(report, original)  # vendor status not rewritten
        for key in ('decoder_sha256', 'link_map_sha256', 'config_sha256', 'source_files_sha256',
                    'config_components_sha256', 'config_mak_sha256', 'recipe_sha256', 'patch_sha256'):
            with self.subTest(key=key):
                changed = dict(evidence, **{key: 'c'*64})
                self.assertEqual(assess(review, changed, report, tracker)['unresolved'], 2)
        changed = copy.deepcopy(tracker)
        changed['glibc']['CVE-2000-0001']['description'] += ' new scope'
        self.assertEqual(assess(review, evidence, report, changed)['unresolved'], 2)
        changed = copy.deepcopy(tracker)
        changed['glibc']['CVE-2000-0001']['releases']['trixie']['status'] = 'undetermined'
        self.assertEqual(assess(review, evidence, report, changed)['unresolved'], 2)
        changed = copy.deepcopy(report)
        changed['components'][0]['version'] = '2.41-12+deb13u7'
        self.assertEqual(assess(review, evidence, changed, tracker)['unresolved'], 2)
        changed = dict(report, architecture='arm64')
        self.assertEqual(assess(review, evidence, changed, tracker)['unresolved'], 2)
        with self.assertRaisesRegex(ValueError, 'actual native review identity'):
            assess(review, dict(evidence, linked_inputs_sha256='c'*64), report, tracker)
        review['issues'].append(dict(review['issues'][0]))
        with self.assertRaisesRegex(ValueError, 'duplicate linked review'):
            assess(review, evidence, report, tracker)

    def test_linked_locale_review_requires_actual_absence_and_exact_launcher(self):
        review, evidence, report, tracker = self.fixture()
        review['issues'][0]['runtime_locale_launcher_sha256'] = 'd'*64
        assess = security['assess_linked_review']
        for extra in (None, {'launcher_sha256': 'd'*64, 'locale_data_absent': False},
                      {'launcher_sha256': 'e'*64, 'locale_data_absent': True}):
            self.assertEqual(assess(review, evidence, report, tracker, extra)['unresolved'], 2)
        extra = {'launcher_sha256': 'd'*64, 'locale_data_absent': True}
        self.assertEqual(assess(review, evidence, report, tracker, extra)['unresolved'], 1)
        with tempfile.TemporaryDirectory() as work:
            launcher = Path(work)/'launcher.go'; launcher.write_bytes(b'fixture')
            inventory = {'entries': {'podcairn-ffmpeg': {'type': 'file'}}}
            self.assertTrue(security['runtime_locale_evidence'](inventory, launcher)['locale_data_absent'])
            for path in ('usr/lib/locale/locale-archive', 'lib', 'lib64', 'usr'):
                inventory['entries'][path] = {'type': 'symlink'}
                self.assertFalse(security['runtime_locale_evidence'](inventory, launcher)['locale_data_absent'])
                del inventory['entries'][path]

    def test_source_file_identity_binds_all_linked_sources(self):
        closure = {'sources': [{'name': 'glibc', 'version': '2.41', 'files': {'glibc.dsc': {'sha256': 'a'*64, 'bytes': 1}}},
                               {'name': 'gcc-14', 'version': '14.2', 'files': {'gcc.dsc': {'sha256': 'b'*64, 'bytes': 2}}},
                               {'name': 'fixture', 'version': '1', 'files': {'other': {'sha256': 'c'*64, 'bytes': 3}}}]}
        report = {'components': [{'source': 'glibc', 'version': '2.41'}, {'source': 'gcc-14', 'version': '14.2'}]}
        digest = security['linked_source_files_digest']
        original = digest(closure, report)
        changed = copy.deepcopy(closure); changed['sources'][2]['files']['other']['bytes'] = 10
        self.assertEqual(digest(changed, report), original)
        changed = copy.deepcopy(closure); changed['sources'][0]['files']['glibc.dsc']['sha256'] = 'd'*64
        self.assertNotEqual(digest(changed, report), original)
        with self.assertRaisesRegex(ValueError, 'missing linked source'):
            digest({'sources': closure['sources'][1:]}, report)


class GlibcDisputes(unittest.TestCase):
    def test_runtime_layout_ignores_contents_but_not_shape(self):
        entries = {'podcairn': {'type': 'file', 'mode': 0o755, 'bytes': 10, 'sha256': 'a'*64},
                   'podcairn-ffmpeg': {'type': 'file', 'mode': 0o555, 'bytes': 20, 'sha256': 'b'*64},
                   'etc': {'type': 'directory', 'mode': 0o755},
                   'etc/mtab': {'type': 'symlink', 'mode': 0o777, 'target': '/proc/mounts'}}
        layout = security['runtime_layout']
        base = layout({'entries': entries})
        rebuilt = copy.deepcopy(entries)
        rebuilt['podcairn'].update(bytes=11, sha256='c'*64)
        self.assertEqual(layout({'entries': rebuilt}), base)
        for change in ({'lib': {'type': 'directory', 'mode': 0o755}},
                       {'podcairn': dict(entries['podcairn'], mode=0o4755)},
                       {'etc/mtab': dict(entries['etc/mtab'], target='/elsewhere')}):
            self.assertNotEqual(layout({'entries': dict(entries, **change)}), base)

    def test_committed_records_use_current_launcher(self):
        root = Path(__file__).resolve().parents[1]
        launcher = hashlib.sha256((root / security['LAUNCHER']).read_bytes()).hexdigest()
        review = security['load_glibc_review']()
        for arch in ('amd64', 'arm64'):
            self.assertEqual(review['architectures'][arch]['linked']['identity']['launcher_sha256'], launcher)
        linked = json.loads((root / 'tools/debian-linked-review.json').read_text())
        bound = [row['runtime_locale_launcher_sha256'] for row in linked['issues'] if 'runtime_locale_launcher_sha256' in row]
        self.assertTrue(bound)
        self.assertEqual(set(bound), {launcher})

    def test_exact_scopes_and_invalidation(self):
        ids = security['GLIBC_DISPUTES']
        tracker = {'glibc': {ident: issue('open', urgency='unimportant') for ident in ids}}
        version = security['GLIBC_DISPUTE_VERSION']
        groups = [{'source': 'glibc', 'version': version, 'id': ident,
                   'vendor': {'status': 'unresolved'}, 'findings': [{'target': 'synthetic-tag', 'Status': 'affected'}]}
                  for ident in ids]
        identity = dict.fromkeys(('closure_sha256', 'files_sha256', 'construction_sha256', 'inputs_sha256'), 'a'*64)
        link = dict.fromkeys(('link_sha256', 'layout_sha256', 'launcher_sha256'), 'b'*64)
        review = {'format': 2, 'source': 'glibc', 'version': version,
                  'reviewed_at': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
                  'advisories': {ident: {'record_sha256': security['advisory_fingerprint'](record), 'reason': 'synthetic'}
                                 for ident, record in tracker['glibc'].items()}, 'architectures': {}}
        for arch in ('amd64', 'arm64'):
            review['architectures'][arch] = {scope: {'identity': dict(identity if scope != 'linked' else link),
                'groups': {g['id']: security['dispute_group_digest'](g) for g in groups
                           if g['id'] in security['dispute_ids'](scope)}} for scope in ('native', 'go', 'linked')}
        review['architectures']['arm64']['native']['identity']['files_sha256'] = 'c'*64
        evaluate = security['review_glibc_disputes']
        self.assertEqual(len(evaluate(review, identity, groups, tracker, 'amd64', 'native')), 3)
        self.assertEqual(len(evaluate(review, link, groups, tracker, 'amd64', 'linked')), 4)
        for actual, arch, role in [(None, 'amd64', 'go'), (identity, 'arm64', 'native'),
                (dict(link, launcher_sha256='e'*64), 'amd64', 'linked'),
                (dict(link, layout_sha256='e'*64), 'amd64', 'linked'),
                (dict(identity, closure_sha256='e'*64), 'amd64', 'go'),
                (dict(identity, construction_sha256='e'*64), 'amd64', 'native')]:
            self.assertEqual(evaluate(review, actual, groups, tracker, arch, role), [])
        changed = copy.deepcopy(tracker)
        changed['glibc']['CVE-2019-1010022']['description'] = 'changed'
        self.assertEqual(len(evaluate(review, identity, groups, changed, 'amd64', 'native')), 2)
        # Other releases' repository versions move independently of this one.
        changed = copy.deepcopy(tracker)
        changed['glibc']['CVE-2019-1010022']['releases']['sid'] = {'status': 'open', 'repositories': {'sid': '9.99-1'}}
        changed['glibc']['CVE-2019-1010022']['releases'][security['SUITE']]['repositories'] = {'trixie': 'other'}
        self.assertEqual(len(evaluate(review, identity, groups, changed, 'amd64', 'native')), 3)
        changed['glibc']['CVE-2019-1010022']['releases'][security['SUITE']]['urgency'] = 'high'
        self.assertEqual(len(evaluate(review, identity, groups, changed, 'amd64', 'native')), 2)
        changed = copy.deepcopy(groups)
        changed[0]['findings'][0]['target'] = 'another-temporary-tag'
        self.assertEqual(len(evaluate(review, identity, changed, tracker, 'amd64', 'native')), 3)
        changed[0]['findings'][0]['Status'] = 'unknown'
        self.assertEqual(len(evaluate(review, identity, changed, tracker, 'amd64', 'native')), 2)
        changed[1]['version'] = '2.42'
        self.assertEqual(len(evaluate(review, link, changed, tracker, 'amd64', 'linked')), 2)
        changed = copy.deepcopy(review)
        changed['architectures']['amd64']['go']['groups']['CVE-2019-1010023'] = 'a'*64
        with self.assertRaisesRegex(ValueError, 'disposition evidence'):
            evaluate(changed, identity, groups, tracker, 'amd64', 'go')
        self.assertEqual(len(groups), 4)


class ReviewEvidence(unittest.TestCase):
    def test_uapi_inventory_includes_files_links_and_missing_docs(self):
        image = 'sha256:' + 'a'*64
        with tempfile.TemporaryDirectory() as work:
            base = Path(work)
            header = base/'uapi.h'; header.write_bytes(b'header')
            link = base/'asm.h'; link.symlink_to(header.name)
            missing = '/usr/share/doc/podcairn-synthetic-linux-fixture/missing'
            identity = b'ii \tlinux-libc-dev\tall\t6.12.121-1\tlinux\t6.12.121-1\n'
            files = [str(base), str(header), str(link), missing]
            def collect(paths):
                with patch.object(security['subprocess'], 'check_output', side_effect=[identity, ('\n'.join(paths)+'\n').encode()]):
                    return security['collect_uapi'](image)
            result = collect(files)
            self.assertEqual(result['version'], '6.12.121-1')
            rows = {r['path']: r for r in result['entries']}
            self.assertEqual(rows[str(header)]['sha256'], security['sha'](b'header'))
            self.assertEqual(rows[str(link)]['target'], 'uapi.h')
            self.assertEqual(rows[missing]['type'], 'missing')
            for bad in (files+[str(header)], files+['/usr/include/../escape'], files+[str(base/'missing.h')]):
                with self.assertRaises(ValueError):
                    collect(bad)

    def test_builder_files_bound_to_closure_and_generated_locale_data(self):
        image = 'sha256:' + 'b'*64
        package = {'name': 'fixture', 'architecture': 'all', 'version': '1.0-1',
                   'source': 'fixture', 'source_version': '1.0-1', 'sha256': 'a'*64, 'bytes': 1}
        closure = json.dumps({'architecture': 'amd64', 'role': 'go', 'packages': [package],
                              'sources': [{'name': 'fixture', 'version': '1.0-1'}]}).encode()
        listing = ('var/lib/dpkg/info/fixture.list', b'/.\n/usr\n/usr/bin/fixture\n')
        def evidence(files):
            stream = io.BytesIO()
            with tarfile.open(fileobj=stream, mode='w') as archive:
                for name, data in files:
                    member = tarfile.TarInfo(name)
                    if isinstance(data, str):
                        member.type = tarfile.SYMTYPE; member.linkname = data
                        archive.addfile(member)
                    else:
                        member.size = len(data)
                        archive.addfile(member, io.BytesIO(data))
            stream.seek(0)
            return security['builder_files'](stream, closure, 'amd64', 'go', image)
        result = evidence([listing, ('usr/lib/locale/locale-archive', b'generated'),
                           ('usr/lib/x86_64-linux-gnu/gconv/fixture.so', b'conversion'),
                           ('lib', 'usr/lib'), ('unrelated', b'not evidence')])
        self.assertEqual(result['closure_sha256'], security['sha'](closure))
        self.assertEqual(result['image_id'], image)
        self.assertEqual(result['package_declarations'][0]['paths'], ['/.', '/usr', '/usr/bin/fixture'])
        self.assertEqual(result['locale_entries']['usr/lib/locale/locale-archive']['sha256'],
                         security['sha'](b'generated'))
        self.assertEqual(result['locale_entries']['lib']['target'], 'usr/lib')
        self.assertNotIn('unrelated', result['locale_entries'])
        for files in ([], [listing, listing], [listing, ('var/lib/dpkg/info/other.list', b'/.\n')],
                      [('var/lib/dpkg/info/fixture.list', b'/../escape\n')],
                      [listing, ('../escape', b'bad')]):
            with self.subTest(files=files), self.assertRaises(ValueError):
                evidence(files)

    def test_runtime_files_are_bound_to_actual_executables(self):
        image = 'sha256:' + 'a'*64
        with tempfile.TemporaryDirectory() as work:
            base = Path(work)
            application = base/'app'; application.write_bytes(b'application')
            decoder = base/'decoder'; decoder.write_bytes(b'decoder')
            archive = base/'image.tar'
            def write(extra=()):
                with tarfile.open(archive, 'w:') as tar:
                    for name, data in [('podcairn', application.read_bytes()), ('podcairn-ffmpeg', decoder.read_bytes()), *extra]:
                        member = tarfile.TarInfo(name); member.size = len(data)
                        tar.addfile(member, io.BytesIO(data))
            write()
            result = security['runtime_inventory'](archive, image, application, decoder)
            self.assertEqual(result['image_id'], image)
            self.assertEqual(result['entries']['podcairn-ffmpeg']['sha256'], security['sha'](b'decoder'))
            decoder.write_bytes(b'wrong decoder')
            with self.assertRaisesRegex(ValueError, 'differs from inspected executable'):
                security['runtime_inventory'](archive, image, application, decoder)
            for extra in ((('podcairn', b'duplicate'),), (('../escape', b'bad'),), (('/absolute', b'bad'),)):
                write(extra)
                with self.assertRaises(ValueError):
                    security['runtime_inventory'](archive, image, application, decoder)


class BuilderScan(unittest.TestCase):
    def fixture(self, role='native'):
        image = 'sha256:' + 'b'*64
        target = 'fixture:builder'
        packages = [{'name': 'libc6-dev', 'architecture': 'amd64', 'version': '2.41-12+deb13u6',
                     'source': 'glibc', 'source_version': '2.41-12+deb13u6', 'sha256': 'a'*64, 'bytes': 1},
                    {'name': 'libgcc-14-dev', 'architecture': 'amd64', 'version': '14.2.0-19',
                     'source': 'gcc-14', 'source_version': '14.2.0-19', 'sha256': 'a'*64, 'bytes': 1},
                    {'name': 'fixture', 'architecture': 'all', 'version': '1:2.0~rc1-3+b1',
                     'source': 'fixture', 'source_version': '1:2.0~rc1-3', 'sha256': 'a'*64, 'bytes': 1}]
        closure = {'architecture': 'amd64', 'role': role, 'packages': packages,
                   'sources': [{'name': x['source'], 'version': x['source_version'], 'files': {
                       x['source'] + '.dsc': {'sha256': 'c'*64, 'bytes': 1}}} for x in packages]}
        raw = json.dumps(closure).encode()
        rows = [{'Name': 'libc6-dev', 'Arch': 'amd64', 'Version': '2.41', 'Release': '12+deb13u6',
                 'SrcName': 'glibc', 'SrcVersion': '2.41', 'SrcRelease': '12+deb13u6'},
                {'Name': 'libgcc-14-dev', 'Arch': 'amd64', 'Version': '14.2.0', 'Release': '19',
                 'SrcName': 'gcc-14', 'SrcVersion': '14.2.0', 'SrcRelease': '19'},
                {'Name': 'fixture', 'Arch': 'all', 'Version': '2.0~rc1', 'Release': '3+b1', 'Epoch': 1,
                 'SrcName': 'fixture', 'SrcVersion': '2.0~rc1', 'SrcRelease': '3', 'SrcEpoch': 1}]
        for row in rows:
            row['ID'] = row['Name'] + '@' + security['scanner_version'](row)
            row['Identifier'] = {'UID': row['Name']}
        report = {'SchemaVersion': 2, 'ArtifactType': 'container_image', 'ArtifactName': target,
                  'Metadata': {'ImageID': image, 'OS': {'Family': 'debian', 'Name': '13.3'}},
                  'Results': [{'Class': 'os-pkgs', 'Type': 'debian', 'Target': 'fixture Debian', 'Packages': rows},
                              {'Class': 'lang-pkgs', 'Type': 'gobinary', 'Packages': []}]}
        sbom = {'bomFormat': 'CycloneDX', 'components': [
            {'name': 'libc6-dev', 'version': '2.41-12+deb13u6',
             'purl': 'pkg:deb/debian/libc6-dev@2.41-12%2Bdeb13u6?arch=amd64&distro=debian-13.3'},
            {'name': 'libgcc-14-dev', 'version': '14.2.0-19',
             'purl': 'pkg:deb/debian/libgcc-14-dev@14.2.0-19?arch=amd64&distro=debian-13.3'},
            {'name': 'fixture', 'version': '1:2.0~rc1-3+b1',
             'purl': 'pkg:deb/debian/fixture@2.0~rc1-3%2Bb1?arch=all&distro=debian-13.3&epoch=1'}]}
        linked = '\n'.join('\t'.join(('b'*64, '/usr/lib/'+name, p['name']+':amd64', 'amd64',
                             p['version'], p['source'], p['source_version']))
                            for name, p in zip(('libc.a', 'libgcc.a'), packages))
        return raw, report, sbom, target, image, linked

    def test_exact_epoch_architecture_source_and_complete_sbom(self):
        raw, report, sbom, target, image, _ = self.fixture()
        check = security['check_builder_scan']
        self.assertEqual(check(raw, report, sbom, 'amd64', 'native', target, image), [])
        for change in (lambda r: r['Metadata']['OS'].update(Family='alpine'),
                       lambda r: r['Metadata'].update(ImageID='sha256:'+'1'*64),
                       lambda r: r['Results'][0]['Packages'].pop(),
                       lambda r: r['Results'][0]['Packages'][2].update(Epoch=0),
                       lambda r: r['Results'][0]['Packages'][2].update(Arch='amd64'),
                       lambda r: r['Results'][0]['Packages'][2].update(SrcRelease='3+b1')):
            bad = copy.deepcopy(report); change(bad)
            with self.assertRaises(ValueError):
                check(raw, bad, sbom, 'amd64', 'native', target, image)
        for change in (lambda s: s['components'].pop(),
                       lambda s: s['components'][2].update(version='2.0~rc1-3+b1'),
                       lambda s: s['components'][2].update(purl=s['components'][2]['purl'].replace('arch=all', 'arch=amd64')),
                       lambda s: s['components'].append(s['components'][0])):
            bad = copy.deepcopy(sbom); change(bad)
            with self.assertRaises(ValueError):
                check(raw, report, bad, 'amd64', 'native', target, image)
        finding = self.finding()
        report['Results'][0]['Vulnerabilities'] = [finding]
        items = check(raw, report, sbom, 'amd64', 'native', target, image)
        self.assertEqual(len(items), 1)
        self.assertEqual((items[0]['source'], items[0]['source_version'], items[0]['architecture']),
                         ('fixture', '1:2.0~rc1-3', 'all'))
        for field, value in (('PkgID', 'unknown'), ('PkgIdentifier', {'UID': 'other'}),
                             ('InstalledVersion', '1:2.0~rc1-3'), ('PkgName', 'other'), ('Severity', 'NONE')):
            bad = copy.deepcopy(report)
            bad['Results'][0]['Vulnerabilities'][0][field] = value
            with self.subTest(field=field), self.assertRaises(ValueError):
                check(raw, bad, sbom, 'amd64', 'native', target, image)
        report['Results'][0]['Vulnerabilities'].append(finding)
        with self.assertRaisesRegex(ValueError, 'duplicate scanner finding'):
            check(raw, report, sbom, 'amd64', 'native', target, image)
        # Grouping is a review aid, never a suppression or a gate input.
        another = dict(items[0], PkgName='second', PkgID='second@1')
        groups = security['summarize_findings']([items[0], another])
        self.assertEqual(len(groups), 1)
        self.assertEqual(groups[0]['findings'], [items[0], another])

    @staticmethod
    def finding():
        return {'VulnerabilityID': 'CVE-2000-0003', 'PkgName': 'fixture',
                'PkgID': 'fixture@1:2.0~rc1-3+b1', 'PkgIdentifier': {'UID': 'fixture'},
                'InstalledVersion': '1:2.0~rc1-3+b1', 'Severity': 'LOW', 'Status': 'affected'}

    def test_gate_requires_exact_clean_scans_and_linked_review(self):
        with tempfile.TemporaryDirectory() as work, patch.dict(security['gate'].__globals__,
                {'VENDOR_HISTORY': Path(work)/'history.json'}):
            directory = Path(work)
            tracker_dir = directory/'tracker'; tracker_dir.mkdir()
            tracker = {'glibc': {'CVE-2000-0001': issue('resolved', '2.41-12+deb13u2')},
                       'gcc-14': {'CVE-2000-0002': issue('resolved', '14.2.0-18', version='14.2.0-19')}}
            tracker.update({f'synthetic-{i}': {} for i in range(1000)})
            def write_tracker():
                raw = json.dumps(tracker).encode()
                record = {'url': security['URL'], 'suite': 'trixie', 'sha256': security['sha'](raw),
                          'bytes': len(raw), 'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z')}
                (tracker_dir/'debian-tracker.json').write_bytes(raw)
                (tracker_dir/'retrieval.json').write_text(json.dumps(record))
                return record
            def evidence(record, finding=False):
                for role in ('native', 'go'):
                    (directory/f'{role}-advisory-union.json').unlink(missing_ok=True)
                    (directory/f'{role}-vendor-history-review.json').unlink(missing_ok=True)
                    raw, report, sbom, target, image, linked = self.fixture(role)
                    if finding and role == 'go':
                        item = self.finding()
                        if type(finding) is str:
                            item['VulnerabilityID'] = finding
                        report['Results'][0]['Vulnerabilities'] = [item]
                    findings = security['check_builder_scan'](raw, report, sbom, 'amd64', role, target, image)
                    report, sbom = json.dumps(report).encode(), json.dumps(sbom).encode()
                    (directory/f'{role}-closure.json').write_bytes(raw)
                    (directory/f'{role}-vulns.json').write_bytes(report)
                    (directory/f'{role}.cdx.json').write_bytes(sbom)
                    (directory/f'{role}-advisories.json').write_text(json.dumps(security['assess'](raw, tracker, record, 'amd64', role)))
                    (directory/f'{role}-scan.json').write_text(json.dumps({'architecture': 'amd64', 'role': role,
                        'image_id': image, 'closure_sha256': security['sha'](raw), 'report_sha256': security['sha'](report),
                        'sbom_sha256': security['sha'](sbom), 'findings': findings}))
                    if role == 'native':
                        (directory/'linked.tsv').write_text(linked)
                        (directory/'linked-advisories.json').write_text(json.dumps(security['assess'](raw, tracker, record, 'amd64', role, linked)))
            record = write_tracker(); evidence(record)
            gate = lambda: security['gate'](directory, tracker_dir, 'amd64', directory/'linked.tsv')
            gate()
            evidence(record, finding=True)
            with self.assertRaisesRegex(ValueError, 'security review'):
                gate()
            # A complete clean scanner report must not mask a vendor-only
            # unresolved advisory in a builder package outside linked libc/GCC.
            tracker['fixture'] = {'CVE-2000-0005': issue('open', version='1:2.0~rc1-3')}
            evidence(write_tracker())
            with self.assertRaisesRegex(ValueError, 'security review'):
                gate()
            for role in ('native', 'go'):
                union = json.loads((directory/f'{role}-advisory-union.json').read_text())
                self.assertEqual(len(union['groups']), 1)
                self.assertEqual(union['groups'][0]['id'], 'CVE-2000-0005')
                self.assertEqual(union['groups'][0]['findings'], [])
            tracker['fixture']['CVE-2000-0005'] = issue('resolved', '0', version='1:2.0~rc1-3')
            previous = write_tracker()
            history = security['capture_vendor_history']([json.loads(self.fixture(role)[0])
                for role in ('native', 'go')], tracker, previous)
            (directory/'history.json').write_text(json.dumps(history))
            tracker['fixture']['CVE-2000-0005']['releases']['trixie']['repositories']['trixie'] = '1:2.0~rc1-4'
            evidence(write_tracker())
            gate()
            for role in ('native', 'go'):
                union = json.loads((directory/f'{role}-advisory-union.json').read_text())
                matched = json.loads((directory/f'{role}-vendor-history-review.json').read_text())['matched']
                self.assertEqual(len(union['groups']), 1)
                self.assertEqual([x['id'] for x in matched], ['CVE-2000-0005'])
            evidence(write_tracker(), finding='CVE-2000-0005')
            with self.assertRaisesRegex(ValueError, 'security review'):
                gate()
            tracker['fixture']['CVE-2000-0005']['description'] = 'changed affected scope'
            evidence(write_tracker())
            with self.assertRaisesRegex(ValueError, 'security review'):
                gate()
            (directory/'history.json').unlink()
            del tracker['fixture']
            evidence(write_tracker())
            (directory/'go.cdx.json').write_text('{}')
            with self.assertRaisesRegex(ValueError, 'receipt mismatch'):
                gate()
            tracker['glibc']['CVE-2000-0001'] = issue('open', nodsa='Minor issue')
            evidence(write_tracker())
            with self.assertRaisesRegex(ValueError, 'security review'):
                gate()


if __name__ == '__main__':
    unittest.main()
