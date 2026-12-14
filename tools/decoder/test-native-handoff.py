#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic native artifact assembly and identity controls; no real OCI build."""
import contextlib
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import shutil
import struct
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


handoff = load('native_handoff', HERE / 'native-handoff.py')
fixtures = load('oci_fixtures', HERE.parent / 'test-inspect-oci.py')
link_fixtures = load('native_fixtures', HERE / 'test-native-artifacts.py')
REV, ORIGIN = fixtures.REV, fixtures.ORIGIN


class Handoff(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.source = self.root / 'source'
        self.source.mkdir()
        for name in ('LICENSE', 'THIRD_PARTY_NOTICES.md'):
            (self.source / name).write_bytes(b'synthetic licence or notice')
        for name in handoff.verify.BUILDER_RECIPE:
            target = self.source / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(handoff.verify.ROOT / name, target)
        (self.source / 'pkg/podcairn').mkdir(parents=True)
        (self.source / 'pkg/podcairn/VERSION').write_text('1.2.3\n')
        (self.source / 'tools/decoder').mkdir(parents=True)
        for name in handoff.verify.RECIPE:
            if name in ('apks.lock', 'native-inputs.lock'):
                shutil.copyfile(HERE / name, self.source / 'tools/decoder' / name)
            else:
                (self.source / 'tools/decoder' / name).write_bytes(b'synthetic build recipe')
        for key in ('CA', 'PASSWD', 'NOTICE_HASHES'):
            p = patch.object(handoff.oci, key, getattr(fixtures.oci, key))
            p.start()
            self.addCleanup(p.stop)
        p = patch.object(handoff.verify, 'SOURCE', {name: handoff.verify.sha(b'synthetic upstream') for name in handoff.verify.SOURCE})
        p.start()
        self.addCleanup(p.stop)
        self.native = self.root / 'native'
        self.native.mkdir()
        self.receipts = {}
        for arch in handoff.ARCHES:
            directory = self.native / arch
            directory.mkdir()
            index = fixtures.archive(directory / 'platform.oci.tar', self.source, platforms=(arch,))
            evidence = {}
            handoff.oci.inspect(directory / 'platform.oci.tar', index, REV, self.source,
                                origin=ORIGIN, native=arch, evidence=evidence)
            digest = evidence[arch]['decoder'][7:]
            self.export_source(directory, digest)
            item = dict(arch=arch, revision=REV, run='123', attempt='1', index=index,
                        archive_sha256=handoff.hash_file(directory / 'platform.oci.tar', handoff.oci.LIMIT),
                        decoder_sha256=digest, builder_fingerprint=('a' if arch == 'amd64' else 'b') * 64,
                        source_sha256=handoff.hash_file(directory / 'ffmpeg-source.tar.gz', handoff.MAX_SOURCE))
            self.receipts[arch] = item
            self.write_receipt(arch, item)

    def export_source(self, directory, digest):
        export = self.root / ('export-' + directory.name)
        material = export / 'corresponding-source'
        (material / 'tools/decoder').mkdir(parents=True)
        for name in handoff.verify.SOURCE:
            (material / name).write_bytes(b'synthetic upstream')
        for name in handoff.verify.RECIPE:
            shutil.copyfile(self.source / 'tools/decoder' / name, material / 'tools/decoder' / name)
        for name in handoff.verify.BUILDER_RECIPE:
            target = material / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(self.source / name, target)
        shutil.copyfile(self.source / 'LICENSE', material / 'LICENSE')
        for name in ('configure-arguments', 'configure-summary', 'config.h', 'config_components.h', 'ffmpeg-link.map',
                     'elf-inventory', 'compiler-version', 'linker-version', 'config.mak', 'installed-apks'):
            (material / name).write_bytes(b'synthetic build evidence')
        (material / 'config.h').write_text(''.join(
            f'#define CONFIG_{flag} 0\n' for flag in ('GPL', 'NONFREE', 'VERSION3', 'NETWORK')))
        (material / 'config_components.h').write_text(
            '#define CONFIG_FD_PROTOCOL 1\n#define CONFIG_NULL_MUXER 1\n')
        (material / 'configure-summary').write_text('License: LGPL version 2.1 or later\n')
        target = handoff.verify.ARCHES[directory.name][1]
        apk_rows = [line.split() for line in (self.source / 'tools/decoder/apks.lock').read_text().splitlines()]
        (material / 'installed-apks').write_text(''.join(
            f'{name}={version}\n' for platform, _, name, version in apk_rows if platform == target))
        (material / 'binary-sha256').write_text(digest + '  podcairn-ffmpeg\n')
        (material / 'native-inputs').write_bytes(handoff.verify.native_input_rows(directory.name, self.source))
        (material / 'ffmpeg-link.map').write_bytes(link_fixtures.fixture_link_map(directory.name, self.source))
        handoff.source_package(export, directory / 'ffmpeg-source.tar.gz')

    def write_receipt(self, arch, item):
        (self.native / arch / 'native.json').write_text(json.dumps(item))

    def merge(self):
        return handoff.merge(self.native, self.root / 'combined.tar', REV, '123', '1', ORIGIN, self.source)

    def test_merge_preserves_all_platform_bytes(self):
        index, fingerprints = self.merge()
        self.assertEqual(fingerprints, {'amd64': 'a' * 64, 'arm64': 'b' * 64})
        actual = handoff.oci.inspect(self.root / 'combined.tar', index, REV, self.source, origin=ORIGIN)
        for arch in handoff.ARCHES:
            old = handoff.oci.inspect(self.native / arch / 'platform.oci.tar', self.receipts[arch]['index'], REV,
                                      self.source, origin=ORIGIN, native=arch)
            self.assertEqual(actual[arch], old[arch])

    def test_wrong_attempt(self):
        self.write_receipt('arm64', dict(self.receipts['arm64'], attempt='2'))
        with self.assertRaisesRegex(ValueError, 'identity mismatch'):
            self.merge()

    def test_substituted_decoder_receipt(self):
        self.write_receipt('arm64', dict(self.receipts['arm64'], decoder_sha256='0' * 64))
        with self.assertRaisesRegex(ValueError, 'source binary mismatch'):
            self.merge()

    def test_changed_archive(self):
        with (self.native / 'amd64/platform.oci.tar').open('ab') as f:
            f.write(b'changed')
        with self.assertRaisesRegex(ValueError, 'archive digest mismatch'):
            self.merge()

    def test_corresponding_source_requires_apk_fetch_helper_bytes(self):
        self.assertIn('fetch-apk.sh', handoff.verify.RECIPE)
        source = self.native / 'amd64/ffmpeg-source.tar.gz'
        missing = self.root / 'missing-fetch-apk.tar.gz'
        with handoff.tarfile.open(source, 'r:gz') as original, \
             handoff.tarfile.open(missing, 'w:gz', format=handoff.tarfile.USTAR_FORMAT) as rewritten:
            for member in original:
                if member.name == 'tools/decoder/fetch-apk.sh':
                    continue
                rewritten.addfile(member, io.BytesIO(original.extractfile(member).read()))
        with self.assertRaisesRegex(ValueError, 'incomplete decoder source package'):
            handoff.check_source(missing, self.receipts['amd64']['decoder_sha256'], 'amd64', self.source)

    def test_corresponding_source_requires_both_docker_build_canaries(self):
        for required in ('sandbox-test.c', 'descriptor-test.c'):
            self.assertIn(required, handoff.verify.RECIPE)
            source = self.native / 'amd64/ffmpeg-source.tar.gz'
            missing = self.root / ('missing-' + required + '.tar.gz')
            with handoff.tarfile.open(source, 'r:gz') as original, \
                 handoff.tarfile.open(missing, 'w:gz', format=handoff.tarfile.USTAR_FORMAT) as rewritten:
                for member in original:
                    if member.name == 'tools/decoder/' + required:
                        continue
                    rewritten.addfile(member, io.BytesIO(original.extractfile(member).read()))
            with self.subTest(required=required), self.assertRaisesRegex(ValueError, 'incomplete decoder source package'):
                handoff.check_source(missing, self.receipts['amd64']['decoder_sha256'], 'amd64', self.source)

    def test_corresponding_source_rechecks_build_material_semantics(self):
        source = self.native / 'amd64/ffmpeg-source.tar.gz'
        bad_material = {
            'config.h': lambda data: data.replace(b'CONFIG_NETWORK 0', b'CONFIG_NETWORK 1'),
            'config_components.h': lambda data: data.replace(b'CONFIG_FD_PROTOCOL 1', b'CONFIG_TCP_PROTOCOL 1'),
            'configure-summary': lambda _data: b'License: GPL version 3\n',
            'installed-apks': lambda data: b'\n'.join(
                line for line in data.splitlines() if not line.startswith(b'musl=')) + b'\n',
        }
        for material_name, mutate in bad_material.items():
            rewritten_source = self.root / ('invalid-' + material_name.replace('.', '-') + '.tar.gz')
            with handoff.tarfile.open(source, 'r:gz') as original, \
                 handoff.tarfile.open(rewritten_source, 'w:gz', format=handoff.tarfile.USTAR_FORMAT) as rewritten:
                for member in original:
                    data = original.extractfile(member).read()
                    if member.name == material_name:
                        data = mutate(data)
                    elif member.name == 'tools/decoder/' + material_name:
                        # The pinned recipe remains authentic; only generated build evidence changes.
                        pass
                    member.size = len(data)
                    rewritten.addfile(member, io.BytesIO(data))
            with self.subTest(material=material_name), self.assertRaises(ValueError):
                handoff.check_source(rewritten_source, self.receipts['amd64']['decoder_sha256'],
                                     'amd64', self.source)

    def test_extra_file(self):
        (self.native / 'arm64/extra').write_text('synthetic')
        with self.assertRaisesRegex(ValueError, 'inventory'):
            self.merge()

    def test_changed_source(self):
        path = self.native / 'amd64/ffmpeg-source.tar.gz'
        with path.open('ab') as f:
            f.write(b'concealed data')
        # Even if the producer receipt is changed, reject the concealed suffix.
        self.write_receipt('amd64', dict(self.receipts['amd64'], source_sha256=handoff.hash_file(path, handoff.MAX_SOURCE)))
        with self.assertRaisesRegex(ValueError, 'source stream'):
            self.merge()

    def test_test_decoder_install_exact_bytes(self):
        directory = self.root / 'test-decoder'
        directory.mkdir()
        data = bytearray(120)
        data[:7] = b'\x7fELF\x02\x01\x01'
        struct.pack_into('<HH', data, 16, 2, 62)
        struct.pack_into('<Q', data, 32, 64)
        struct.pack_into('<HH', data, 54, 56, 1)
        struct.pack_into('<I', data, 64, 1)
        (directory / 'podcairn-ffmpeg').write_bytes(data)
        (directory / 'native.json').write_text(json.dumps(self.receipts['amd64']))
        target = self.root / 'decoder'
        handoff.install_test(directory, target, REV, '123', '1')
        self.assertEqual(target.read_bytes(), data)
        self.assertEqual(target.stat().st_mode & 0o777, 0o500)
        data[-1] = 1
        (directory / 'podcairn-ffmpeg').write_bytes(data)
        with self.assertRaisesRegex(ValueError, 'decoder digest mismatch'):
            handoff.install_test(directory, self.root / 'wrong', REV, '123', '1')
        self.assertFalse((self.root / 'wrong').exists())

    def test_pinned_component_test_install_requires_manifest_digest_and_bytes(self):
        directory = self.root / 'component-test-decoder'
        directory.mkdir()
        (directory / 'notices').mkdir()
        notice = directory / 'notices/FFmpeg.txt'
        notice.write_bytes(b'synthetic notice')
        data = bytearray(120)
        data[:7] = b'\x7fELF\x02\x01\x01'
        struct.pack_into('<HH', data, 16, 2, 62)
        struct.pack_into('<Q', data, 32, 64)
        struct.pack_into('<HH', data, 54, 56, 1)
        struct.pack_into('<I', data, 64, 1)
        executable = directory / 'podcairn-ffmpeg'
        executable.write_bytes(data)
        manifest = {'schema': 'org.podcairn.decoder-component', 'schema_version': 2,
                    'component': {'architecture': 'amd64'},
                    'files': {'podcairn-ffmpeg': {'sha256': hashlib.sha256(data).hexdigest(),
                                                   'size': len(data), 'mode': '0555'},
                              'notices/FFmpeg.txt': {'sha256': hashlib.sha256(b'synthetic notice').hexdigest(),
                                                     'size': len(b'synthetic notice'), 'mode': '0444'}},
                    'notices': ['notices/FFmpeg.txt']}
        raw = handoff.consumer.canonical(manifest) + b'\n'
        (directory / 'component.json').write_bytes(raw)
        lock = self.root / 'components.lock.json'
        value = {'schema': 'org.podcairn.decoder-component-pins', 'schema_version': 2,
                 'repository': 'ghcr.io/certain1989/decoder-components',
                 'components': {'amd64': {'digest': 'sha256:' + 'a' * 64,
                                          'manifest_sha256': hashlib.sha256(raw).hexdigest(),
                                          'recipe_sha256': 'd' * 64, 'qualification_policy_sha256': 'e' * 64},
                                'arm64': {'digest': 'sha256:' + 'b' * 64,
                                          'manifest_sha256': 'c' * 64, 'recipe_sha256': 'd' * 64,
                                          'qualification_policy_sha256': 'e' * 64}}}
        lock.write_bytes(handoff.consumer.canonical(value) + b'\n')
        target = self.root / 'pinned-decoder'
        with patch.object(handoff.verify, 'static_elf'):
            handoff.install_pinned_test(directory, target, lock=lock)
        self.assertEqual(target.read_bytes(), data)
        self.assertEqual(target.stat().st_mode & 0o777, 0o500)
        manifest['files']['podcairn-ffmpeg']['sha256'] = 'd' * 64
        (directory / 'component.json').write_bytes(handoff.consumer.canonical(manifest) + b'\n')
        with self.assertRaisesRegex(ValueError, 'differs from admitted pin'):
            handoff.install_pinned_test(directory, self.root / 'rejected-decoder', lock=lock)

    def test_native_archive_not_release_candidate(self):
        with self.assertRaisesRegex(ValueError, 'inventory'):
            handoff.oci.inspect(self.native / 'amd64/platform.oci.tar', self.receipts['amd64']['index'], REV,
                                self.source, origin=ORIGIN)

    def test_missing_and_wrong_arch_decoder(self):
        for options in ({'missing_decoder': True}, {'wrong_decoder': True}):
            path = self.root / 'bad.tar'
            index = fixtures.archive(path, self.source, platforms=('amd64',), **options)
            with self.assertRaises(ValueError):
                handoff.oci.inspect(path, index, REV, self.source, origin=ORIGIN, native='amd64')
            path.unlink()


if __name__ == '__main__':
    unittest.main()
