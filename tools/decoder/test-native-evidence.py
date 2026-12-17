#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Offline native evidence controls, with synthetic OCI and advisory material."""
import contextlib
import copy
import datetime as dt
import importlib.util
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location('evidence', HERE / 'native-evidence.py')
e = importlib.util.module_from_spec(spec)
spec.loader.exec_module(e)
handoff_tests = e.load('test-native-handoff')


class Evidence(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.bundle = self.root / 'native-runtime-source.tar'
        with tarfile.open(self.bundle, 'w:') as tar:
            for origin in ('musl', 'gcc'):
                value = b'synthetic pinned recipe'
                member = tarfile.TarInfo(origin + '/APKBUILD')
                member.size = len(value)
                tar.addfile(member, io.BytesIO(value))
        self.scan = {'state': 'pending', 'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
                     'alpine_source': e.security.SECDB, 'alpine_sha256': 'a' * 64, 'components': {}}
        for origin, (version, product, upstream) in e.security.identities().items():
            self.scan['components'][origin] = dict(version=version, cpe=f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*',
                upstream_matches=[], vendor_fixed_matches=[], upstream_fixed_matches=[], excluded_pending=[], unresolved=[])
        ffmpeg = self.scan['components']['ffmpeg']
        ffmpeg['upstream_matches'] = sorted(e.security.FFMPEG_REVIEWED_RECORD_SHA256)
        ffmpeg['upstream_fixed_matches'] = sorted(e.security.FFMPEG_REVIEW['advisories'])
        ffmpeg['excluded_pending'] = sorted(e.security.FFMPEG_EXCLUSIONS)
        ffmpeg['upstream_fix_evidence'] = {k: v for k, v in e.security.FFMPEG_REVIEW.items() if k != 'advisories'}
        ffmpeg['reviewed_record_sha256'] = e.security.FFMPEG_REVIEWED_RECORD_SHA256.copy()
        fixture = e.load('test-native-security')
        self.scan['observations'], pins = fixture.fixture_observations(e.security, e.security.identities(),
            {origin: row['upstream_matches'] for origin, row in self.scan['components'].items()})
        ffmpeg['reviewed_record_sha256'] = pins
        pin_patch = patch.object(e.security, 'FFMPEG_REVIEWED_RECORD_SHA256', pins)
        pin_patch.start()
        self.addCleanup(pin_patch.stop)
        self.known = {(version, 'CVE-2099-1234') for origin, (version, _, _) in e.security.identities().items() if origin != 'ffmpeg'}
        self.rev = '1' * 40

    def test_exact_source_receipt_and_mismatch(self):
        e.write_json(self.root / 'native-advisories.json', self.scan)
        # Separate source-bundle tests exercise the real pinned inventory and
        # canonical tar validator. This fixture isolates record binding.
        with patch.object(e.source, 'check_bundle', return_value='b' * 64), patch.object(e.security, 'recipe_fixes', return_value=self.known):
            e.record_source(self.root, self.rev, '123', '1')
            receipt = e.check_source(self.root, self.rev, '123', '1')
            self.assertEqual(receipt['runtime_source_sha256'], 'b' * 64)
            with self.assertRaisesRegex(ValueError, 'evidence mismatch'):
                e.check_source(self.root, self.rev, '123', '2')
            path = self.root / 'native-advisories.json'
            path.write_text(json.dumps(self.scan) + '\n')
            with self.assertRaisesRegex(ValueError, 'evidence mismatch'):
                e.check_source(self.root, self.rev, '123', '1')

    def test_advisory_version_and_unknown_component(self):
        with patch.object(e.security, 'recipe_fixes', return_value=self.known):
            e.advisories(self.scan, self.bundle)
            item = copy.deepcopy(self.scan)
            item['components']['musl']['version'] = '0.0.0'
            with self.assertRaisesRegex(ValueError, 'version mismatch'):
                e.advisories(item, self.bundle)
            del item['components']['musl']
            with self.assertRaisesRegex(ValueError, 'components'):
                e.advisories(item, self.bundle)

    def test_unresolved_or_unaccounted_match(self):
        with patch.object(e.security, 'recipe_fixes', return_value=self.known):
            row = self.scan['components']['ffmpeg']
            row['upstream_matches'] = ['CVE-2099-1234']
            with self.assertRaisesRegex(ValueError, 'unresolved or unaccounted|matches differ from raw'):
                e.advisories(self.scan, self.bundle)
            row['upstream_fixed_matches'] = row['upstream_matches']
            with self.assertRaisesRegex(ValueError, 'unresolved or unaccounted|matches differ from raw'):
                e.advisories(self.scan, self.bundle)

    def test_source_stage_pending_is_explicit_and_unknown_matches_stay_unresolved(self):
        row = self.scan['components']['ffmpeg']
        with patch.object(e.security, 'recipe_fixes', return_value=self.known):
            e.advisories(self.scan, self.bundle)
            row['unresolved'] = ['CVE-2099-1234']
            with self.assertRaisesRegex(ValueError, 'unresolved or unaccounted|matches differ from raw'):
                e.advisories(self.scan, self.bundle)
            row['unresolved'] = []
            self.scan['state'] = 'final'
            with self.assertRaisesRegex(ValueError, 'state does not match pending'):
                e.advisories(self.scan, self.bundle)

    def test_historical_source_receipt_keeps_original_schema_but_needs_current_material_match(self):
        prior = copy.deepcopy(self.scan)
        del prior['components']['ffmpeg']['reviewed_record_sha256']
        with patch.object(e.security, 'recipe_fixes', return_value=self.known):
            e.advisories(prior, self.bundle, require_fresh=False)
            with self.assertRaisesRegex(ValueError, 'lacks reviewed material identity'):
                e.advisories(prior, self.bundle, require_fresh=True)
        self.assertNotIn('reviewed_record_sha256', prior['components']['ffmpeg'])

    def test_current_receipt_requires_complete_raw_observations(self):
        with patch.object(e.security, 'recipe_fixes', return_value=self.known):
            historical = copy.deepcopy(self.scan)
            del historical['observations']
            e.advisories(historical, self.bundle, require_fresh=False)
            with self.assertRaisesRegex(ValueError, 'lacks raw observations'):
                e.advisories(historical, self.bundle)
            wrong = copy.deepcopy(self.scan)
            wrong['observations']['nvd']['ffmpeg'].clear()
            with self.assertRaisesRegex(ValueError, 'matches differ from raw'):
                e.advisories(wrong, self.bundle)

    def test_aged_historical_receipt_remains_usable_but_current_admission_expires(self):
        now = dt.datetime(2026, 12, 15, tzinfo=dt.timezone.utc)
        item = copy.deepcopy(self.scan)
        item['retrieved'] = (now - dt.timedelta(days=8)).isoformat().replace('+00:00', 'Z')
        with patch.object(e.security, 'recipe_fixes', return_value=self.known):
            e.advisories(item, self.bundle, require_fresh=False, now=now)
            with self.assertRaisesRegex(ValueError, 'stale or future'):
                e.advisories(item, self.bundle, require_fresh=True, now=now)

    def test_historical_receipts_reject_future_and_malformed_timestamps(self):
        for stamp in ('2026-12-15T00:00:01Z', 'not-a-timestamp'):
            item = copy.deepcopy(self.scan)
            item['retrieved'] = stamp
            with self.subTest(stamp=stamp), patch.object(e.security, 'recipe_fixes', return_value=self.known), \
                 self.assertRaisesRegex(ValueError, 'future|invalid native advisory timestamp'):
                e.advisories(item, self.bundle, require_fresh=False,
                             now=dt.datetime(2026, 12, 15, tzinfo=dt.timezone.utc))

    def test_build_exclusions_need_exact_architecture_evidence_and_positive_controls(self):
        ids = sorted(e.security.FFMPEG_EXCLUSIONS)
        row = self.scan['components']['ffmpeg']
        row['upstream_matches'] = sorted(e.security.FFMPEG_REVIEWED_RECORD_SHA256)
        row['excluded_pending'] = ids
        self.scan['state'] = 'pending'
        source_record = {'runtime_source_sha256': 'b' * 64, 'advisories_sha256': 'c' * 64}
        producer = {'source_sha256': 'd' * 64, 'decoder_sha256': 'e' * 64}
        symbols = sorted({symbol for _, names, _ in e.security.FFMPEG_EXCLUSIONS.values() for symbol in names})
        config = ''.join(f'#define CONFIG_{name}_FILTER 0\n' for name in symbols)
        config += '#define CONFIG_ARESAMPLE_FILTER 1\n#define CONFIG_HFLIP_FILTER 1\n'
        link_map = ('libavfilter/libavfilter.a(af_aresample.o)\n'
                    'libavfilter/libavfilter.a(vf_hflip.o)\n')
        files = {'config_components.h': config.encode(), 'ffmpeg-link.map': link_map.encode()}
        with patch.object(e, 'advisories'):
            evidence = e.final_advisories(self.scan, 'amd64', files, source_record, producer, self.root)
            self.assertEqual(evidence['state'], 'final')
            self.assertEqual([x['advisory'] for x in evidence['excluded']], ids)
            self.assertTrue(all(x['evidence']['architecture'] == 'amd64' for x in evidence['excluded']))
            enabled = dict(files, **{'config_components.h': config.replace(
                '#define CONFIG_DRAWTEXT_FILTER 0', '#define CONFIG_DRAWTEXT_FILTER 1').encode()})
            with self.assertRaisesRegex(ValueError, 'enabled'):
                e.final_advisories(self.scan, 'arm64', enabled, source_record, producer, self.root)
            for alias in ('ADRAWGRAPH', 'THISTOGRAM'):
                with self.subTest(alias=alias):
                    enabled_alias = dict(files, **{'config_components.h': config.replace(
                        f'#define CONFIG_{alias}_FILTER 0', f'#define CONFIG_{alias}_FILTER 1').encode()})
                    with self.assertRaisesRegex(ValueError, 'enabled'):
                        e.final_advisories(self.scan, 'amd64', enabled_alias, source_record, producer, self.root)
            linked = dict(files, **{'ffmpeg-link.map': (link_map +
                'libavfilter/libavfilter.a(textutils.o)\n').encode()})
            with self.assertRaisesRegex(ValueError, 'affected object is present'):
                e.final_advisories(self.scan, 'amd64', linked, source_record, producer, self.root)
            missing_control = dict(files, **{'ffmpeg-link.map':
                'libavfilter/libavfilter.a(vf_hflip.o)\n'.encode()})
            with self.assertRaisesRegex(ValueError, 'positive-control'):
                e.final_advisories(self.scan, 'amd64', missing_control, source_record, producer, self.root)

    def test_freshness(self):
        for stamp in ('2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 'invalid'):
            self.scan['retrieved'] = stamp
            with self.assertRaises(ValueError):
                e.advisories(self.scan, self.bundle)

    def test_native_sbom_records_exact_binary_and_link_inputs(self):
        source = {'runtime_source_sha256': 'b' * 64, 'advisories_sha256': 'c' * 64}
        for arch in ('amd64', 'arm64'):
            receipt = dict(arch=arch, revision=self.rev, decoder_sha256='d' * 64, source_sha256='e' * 64)
            sbom = e.sbom(receipt, source)
            self.assertEqual(sbom['metadata']['component']['hashes'], [{'alg': 'SHA-256', 'content': 'd' * 64}])
            props = [p for c in sbom['components'] for p in c['properties'] if p['name'].startswith('podcairn:link-input:')]
            self.assertEqual(len(props), 12)
            for line in e.verify.native_input_rows(arch).decode().splitlines():
                target, digest, package, version, path = line.split()
                self.assertIn({'name': 'podcairn:link-input:' + path, 'value': package + '=' + version + ' sha256:' + digest}, props)
            self.assertEqual(len(sbom['dependencies']), 3)

    def test_platform_binding_and_substitution(self):
        f = handoff_tests.Handoff('test_merge_preserves_all_platform_bytes')
        self.addCleanup(f.doCleanups)
        with contextlib.redirect_stdout(io.StringIO()):
            f.setUp()
        source = {'revision': handoff_tests.REV, 'run': '123', 'attempt': '1',
            'runtime_source_sha256': 'b' * 64, 'advisories_sha256': 'c' * 64}
        (f.source / 'native-advisories.json').write_text('{}')
        with patch.object(e, 'handoff', handoff_tests.handoff), patch.object(e, 'ROOT', f.source), contextlib.redirect_stdout(io.StringIO()):
            # Native source recipe and synthetic fixture match; bind the actual
            # synthetic OCI platform bytes, not a stand-in digest.
            args = (f.native / 'amd64', source, 'amd64', handoff_tests.REV, '123', '1', handoff_tests.ORIGIN)
            # The handoff's check_source default is bound to the real checkout;
            # use its real verification with the synthetic source directory.
            original = e.handoff.check_source
            def check_source(path, digest, arch, source=e.ROOT, **kwargs):
                return original(path, digest, arch, f.source, **kwargs)
            with patch.object(e.handoff, 'check_source', side_effect=check_source):
                final = {'state': 'final', 'architecture': 'amd64', 'advisories_sha256': 'c' * 64,
                    'upstream_matches': [], 'reviewed_upstream_fixes': [], 'excluded': [], 'unresolved': [],
                    'reviewed_record_sha256': e.security.FFMPEG_REVIEWED_RECORD_SHA256.copy()}
                with patch.object(e, 'final_advisories', return_value=final):
                    record = e.platform_identity(*args, source_dir=f.source)
                self.assertEqual(record['producer'], f.receipts['amd64'])
                self.assertEqual(record['platform']['decoder'], 'sha256:' + f.receipts['amd64']['decoder_sha256'])
                identity = {'architecture': 'amd64', 'revision': handoff_tests.REV,
                    'run_id': '123', 'run_attempt': '1',
                    'decoder_sha256': f.receipts['amd64']['decoder_sha256'],
                    'native_builder': f.receipts['amd64']['builder_fingerprint'],
                    'manifest': record['platform']['manifest'], 'runtime_config': record['platform']['config']}
                e.check_platform_record(record, identity)
                pending = copy.deepcopy(record)
                pending['advisory_dispositions']['state'] = 'pending'
                with self.assertRaisesRegex(ValueError, 'incomplete or pending'):
                    e.check_platform_record(pending, identity)
                incomplete = copy.deepcopy(record)
                incomplete['advisory_dispositions']['upstream_matches'] = ['CVE-2026-151018']
                with self.assertRaisesRegex(ValueError, 'missing a final disposition'):
                    e.check_platform_record(incomplete, identity)
                source_package = f.native / 'amd64/ffmpeg-source.tar.gz'
                source_files = {'config_components.h': b'', 'ffmpeg-link.map': b''}
                with patch.object(e.handoff, 'check_source', return_value=(
                        f.receipts['amd64']['source_sha256'], source_files)), \
                     patch.object(e, 'final_advisories', return_value=final):
                    e.check_platform_record(record, identity, source_package=source_package,
                        runtime_source_dir=f.source)
                with patch.object(e.handoff, 'check_source', return_value=('0' * 64, source_files)):
                    with self.assertRaisesRegex(ValueError, 'source package digest mismatch'):
                        e.check_platform_record(record, identity, source_package=source_package,
                            runtime_source_dir=f.source)
                f.write_receipt('amd64', dict(f.receipts['amd64'], source_sha256='0'*64))
                with self.assertRaisesRegex(ValueError, 'source digest mismatch'):
                    e.platform_identity(*args, source_dir=f.source)


if __name__ == '__main__':
    unittest.main()
