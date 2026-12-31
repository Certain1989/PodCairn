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
        changed['glibc']['CVE-2000-0001']['releases']['trixie']['next_point_update'] = True
        self.assertEqual(assess(review, evidence, report, changed)['unresolved'], 1)
        changed = copy.deepcopy(tracker)
        changed['glibc']['CVE-2000-0001']['releases']['trixie']['nodsa_reason'] = 'ignored'
        self.assertEqual(assess(review, evidence, report, changed)['unresolved'], 2)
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
            self.assertEqual(review['architectures'][arch]['identity']['launcher_sha256'], launcher)
        linked = json.loads((root / 'tools/debian-linked-review.json').read_text())
        bound = [row['runtime_locale_launcher_sha256'] for row in linked['issues'] if 'runtime_locale_launcher_sha256' in row]
        self.assertTrue(bound)
        self.assertEqual(set(bound), {launcher})

    def test_exact_scopes_and_invalidation(self):
        ids = security['GLIBC_DISPUTES']
        tracker = {'glibc': {ident: issue('open', urgency='unimportant') for ident in ids}}
        version = security['GLIBC_DISPUTE_VERSION']
        groups = [{'source': 'glibc', 'version': version, 'id': ident,
                   'vendor': {'status': 'unresolved'}, 'findings': []} for ident in ids]
        link = dict.fromkeys(('link_sha256', 'layout_sha256', 'launcher_sha256'), 'b'*64)
        review = {'format': 3, 'source': 'glibc', 'version': version,
                  'reviewed_at': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
                  'advisories': {ident: {'record_sha256': security['advisory_fingerprint'](record), 'reason': 'synthetic'}
                                 for ident, record in tracker['glibc'].items()},
                  'architectures': {arch: {'identity': dict(link),
                                           'groups': {g['id']: security['dispute_group_digest'](g) for g in groups}}
                                    for arch in ('amd64', 'arm64')}}
        review['architectures']['arm64']['identity']['link_sha256'] = 'c'*64
        evaluate = security['review_glibc_disputes']
        self.assertEqual(len(evaluate(review, link, groups, tracker, 'amd64')), 4)
        for actual, arch in [(None, 'amd64'), (link, 'arm64'),
                             (dict(link, launcher_sha256='e'*64), 'amd64'),
                             (dict(link, layout_sha256='e'*64), 'amd64')]:
            self.assertEqual(evaluate(review, actual, groups, tracker, arch), [])
        changed = copy.deepcopy(tracker)
        changed['glibc']['CVE-2019-1010022']['description'] = 'changed'
        self.assertEqual(len(evaluate(review, link, groups, changed, 'amd64')), 3)
        # Other releases' repository versions move independently of this one.
        changed = copy.deepcopy(tracker)
        changed['glibc']['CVE-2019-1010022']['releases']['sid'] = {'status': 'open', 'repositories': {'sid': '9.99-1'}}
        changed['glibc']['CVE-2019-1010022']['releases'][security['SUITE']]['repositories'] = {'trixie': 'other'}
        self.assertEqual(len(evaluate(review, link, groups, changed, 'amd64')), 4)
        changed['glibc']['CVE-2019-1010022']['releases'][security['SUITE']]['urgency'] = 'high'
        self.assertEqual(len(evaluate(review, link, groups, changed, 'amd64')), 3)
        changed = copy.deepcopy(groups)
        changed[0]['vendor']['reason'] = 'vendor-open'
        self.assertEqual(len(evaluate(review, link, changed, tracker, 'amd64')), 3)
        changed[1]['version'] = '2.42'
        self.assertEqual(len(evaluate(review, link, changed, tracker, 'amd64')), 2)
        changed = copy.deepcopy(review)
        del changed['architectures']['amd64']['groups']['CVE-2019-1010023']
        with self.assertRaisesRegex(ValueError, 'disposition evidence'):
            evaluate(changed, link, groups, tracker, 'amd64')
        changed = copy.deepcopy(review)
        changed['format'] = 2
        with self.assertRaisesRegex(ValueError, 'disposition schema'):
            evaluate(changed, link, groups, tracker, 'amd64')
        self.assertEqual(len(groups), 4)


class RuntimeEvidence(unittest.TestCase):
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




if __name__ == '__main__':
    unittest.main()
