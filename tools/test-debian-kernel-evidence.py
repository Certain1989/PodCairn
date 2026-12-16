#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic tests for the diagnostic-only kernel affected-file collector."""
import copy
import hashlib
import json
from pathlib import Path
import runpy
import subprocess
import tempfile
import unittest

kernel = runpy.run_path(str(Path(__file__).with_name('debian-kernel-evidence.py')))


def record(ident, paths):
    return {'dataType': 'CVE_RECORD', 'cveMetadata': {'cveId': ident, 'state': 'PUBLISHED',
            'assignerOrgId': kernel['CNA']}, 'containers': {'cna': {
            'providerMetadata': {'orgId': kernel['CNA']},
            'affected': [{'vendor': 'Linux', 'product': 'Linux', 'repo': kernel['REPO'],
                          'programFiles': paths}]}}}


class KernelEvidenceTests(unittest.TestCase):
    def test_only_cna_implementation_paths_are_review_candidates(self):
        ident = 'CVE-2000-0001'
        valid = record(ident, ['drivers/example.c', 'arch/example/entry.S'])
        paths = kernel['affected_files'](valid, ident)
        self.assertEqual(paths, ['arch/example/entry.S', 'drivers/example.c'])
        self.assertEqual(kernel['classify'](paths, 'Fixture'), 'kernel-implementation-candidate')
        for path in ('include/uapi/example.h', 'drivers/example.h', 'tools/example.c',
                     'arch/example/include/entry.S', 'scripts/example.c'):
            self.assertEqual(kernel['classify'](paths + [path], 'Fixture'), 'requires-individual-review')
        self.assertEqual(kernel['classify'](paths, 'Changes a UAPI definition'), 'requires-individual-review')
        self.assertEqual(kernel['classify']([], 'Fixture'), 'missing-or-ambiguous-affected-files')
        for path in ('../escape.c', '/absolute.c', 'drivers/../example.c', 'drivers/a//b.c'):
            self.assertEqual(kernel['affected_files'](record(ident, [path]), ident), [])
        for key, value in (('cveId', 'CVE-2000-0002'), ('state', 'REJECTED'), ('assignerOrgId', 'other')):
            changed = copy.deepcopy(valid)
            changed['cveMetadata'][key] = value
            self.assertEqual(kernel['affected_files'](changed, ident), [])
        changed = copy.deepcopy(valid)
        changed['containers']['cna']['affected'].append({'vendor': 'Other'})
        self.assertEqual(kernel['affected_files'](changed, ident), [])

    def test_source_only_selection_never_claims_installed_applicability(self):
        def issue(status, fixed=None):
            row = {'status': status, 'repositories': {'trixie': '2.0-1'}}
            if fixed is not None:
                row['fixed_version'] = fixed
            return {'releases': {'trixie': row}}
        tracker = {'linux': {'CVE-2000-0001': issue('open'),
                            'CVE-2000-0002': issue('resolved', '0'),
                            'CVE-2000-0003': issue('resolved', '1.0-1')}}
        self.assertEqual(kernel['source_groups'](tracker, '1.0-1'),
                         [{'source': 'linux', 'version': '1.0-1', 'id': ident}
                          for ident in ('CVE-2000-0001', 'CVE-2000-0002')])
        with self.assertRaises(ValueError):
            kernel['source_groups']({}, '1.0-1')

    def test_exact_batch_reads_missing_and_changed_records(self):
        with tempfile.TemporaryDirectory() as work:
            path = Path(work)
            def git(*args, input=None):
                return subprocess.check_output(['git', '-C', work, *args], input=input, timeout=10)
            git('init', '-q')
            files = {'CVE-2000-0001': record('CVE-2000-0001', ['drivers/example.c']),
                     'CVE-2000-0002': record('CVE-2000-0002', ['include/uapi/example.h'])}
            original = {}
            for ident, value in files.items():
                name = path / 'cve' / 'published' / '2000' / (ident + '.json')
                name.parent.mkdir(parents=True, exist_ok=True)
                original[ident] = json.dumps(value).encode()
                name.write_bytes(original[ident])
            git('add', '.')
            tree = git('write-tree').decode().strip()
            groups = [{'source': 'linux', 'version': '1.0-1', 'id': ident} for ident in
                      (*files, 'CVE-2000-0003', 'TEMP-0000000-AAAAAA')]
            tracker = {'linux': {ident: {'description': 'Fixture'} for ident in files}}
            rows, raw = kernel['collect_records'](git, tree, groups, tracker)
            self.assertEqual([x['candidate'] for x in rows], ['kernel-implementation-candidate',
                'requires-individual-review', 'missing-or-ambiguous-affected-files', 'missing-or-ambiguous-affected-files'])
            self.assertEqual({k: v.encode() for k, v in raw.items()}, original)
            self.assertEqual(rows[0]['record_sha256'], hashlib.sha256(original['CVE-2000-0001']).hexdigest())
            for damage in (lambda b: b[:-1], lambda b: b + b'x', lambda b: b'x' + b[1:]):
                def corrupt(*args, input=None):
                    result = git(*args, input=input)
                    return damage(result) if args[0] == 'cat-file' else result
                with self.assertRaises(ValueError):
                    kernel['collect_records'](corrupt, tree, groups, tracker)


if __name__ == '__main__':
    unittest.main()
