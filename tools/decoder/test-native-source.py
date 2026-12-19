#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Offline source acquisition controls, with synthetic archive and recipe bytes."""
import hashlib
import importlib.util
import io
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import urllib.error
from contextlib import redirect_stdout

spec = importlib.util.spec_from_file_location('native_source', Path(__file__).with_name('native-source.py'))
source = importlib.util.module_from_spec(spec)
spec.loader.exec_module(source)


class SourceCollection(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.dest = self.root / 'verified'
        self.data = {}
        stream = io.BytesIO()
        with tarfile.open(fileobj=stream, mode='w:gz') as archive:
            value = b'synthetic copyright notice\n'
            info = tarfile.TarInfo('synthetic-1/COPYRIGHT')
            info.size = len(value)
            archive.addfile(info, io.BytesIO(value))
        self.data['synthetic.tar.gz'] = stream.getvalue()
        self.data['change.patch'] = b'synthetic patch\n'
        self.recipe = self.make_recipe()
        self.data['APKBUILD'] = self.recipe
        self.component = dict(version='1-r0', commit='a' * 40, recipe_sha256=hashlib.sha256(self.recipe).hexdigest(),
                              archive='synthetic.tar.gz', urls=('https://example.invalid/synthetic.tar.gz',),
                              root='synthetic-1', notices=('COPYRIGHT',), entries=2)

    def make_recipe(self):
        return ('sha512sums="\n' + '\n'.join(hashlib.sha512(data).hexdigest() + '  ' + name
                                            for name, data in self.data.items()) + '\n"\n').encode()

    def download(self, url, dest, algorithm, expected, limit):
        value = self.data[url.rsplit('/', 1)[-1]]
        source.require(0 < len(value) <= limit and hashlib.new(algorithm, value).hexdigest() == expected,
                       'synthetic hash mismatch')
        dest.write_bytes(value)
        return len(value)

    def collect(self):
        source.collect(self.dest, download=self.download, components={'synthetic': self.component})

    def test_actual_lock_versions_and_mismatch(self):
        source.check_lock()
        changed = self.root / "lock"
        changed.write_text(source.LOCK.read_text().replace("musl-dev 1.2.6-r3", "musl-dev 1.2.6-r4"))
        with self.assertRaisesRegex(ValueError, 'version differs'):
            source.check_lock(changed)

    def test_exact_collection(self):
        self.collect()
        self.assertEqual((self.dest / 'synthetic/change.patch').read_bytes(), self.data['change.patch'])
        self.assertEqual((self.dest / 'synthetic/notices/COPYRIGHT').read_bytes(), b'synthetic copyright notice\n')
        self.assertTrue((self.dest / 'source-inventory.json').is_file())

    def test_materialize_bundle_resolves_default_notice_pins(self):
        self.collect()
        bundle = self.root / 'bundle.tar'
        components = {'synthetic': self.component}
        pins = {'synthetic-COPYRIGHT': hashlib.sha256(
            b'synthetic copyright notice\n').hexdigest()}
        source.pack_bundle(self.dest, bundle, components, pins)
        workspace = self.root / 'scan-material'
        with patch.object(source, 'notice_pins', return_value=pins) as resolve:
            digest = source.materialize_bundle(bundle, workspace, components)
        resolve.assert_called_once_with()
        self.assertEqual(digest, source.check_bundle(bundle, components, pins))
        self.assertEqual((workspace / 'synthetic/APKBUILD').read_bytes(), self.recipe)
        self.assertEqual((workspace / 'synthetic/notices/COPYRIGHT').read_bytes(),
                         b'synthetic copyright notice\n')

    def test_wrong_recipe_and_cleanup(self):
        self.data['APKBUILD'] += b'changed'
        with self.assertRaisesRegex(ValueError, 'all pinned source endpoints failed'):
            self.collect()
        self.assertEqual(list(self.root.iterdir()), [])

    def test_wrong_patch_and_cleanup(self):
        self.data['change.patch'] += b'changed'
        with self.assertRaisesRegex(ValueError, 'all pinned source endpoints failed'):
            self.collect()
        self.assertEqual(list(self.root.iterdir()), [])

    def test_pinned_mirror_and_partial_cleanup(self):
        path = self.root / "file"
        data = b"verified synthetic source"
        calls = []

        def download(url, dest, algorithm, expected, limit):
            calls.append(url)
            self.assertFalse(dest.exists())
            if len(calls) == 1:
                dest.write_bytes(b"partial")
                raise urllib.error.HTTPError(url, 404, "synthetic private diagnostic", {}, None)
            self.assertEqual(hashlib.new(algorithm, data).hexdigest(), expected)
            dest.write_bytes(data)
            return len(data)

        out = io.StringIO()
        urls = ("https://example.invalid/first", "https://example.invalid/second")
        with redirect_stdout(out):
            self.assertEqual(source.retrieve(urls, path, "sha256", hashlib.sha256(data).hexdigest(),
                                             100, download), len(data))
        self.assertEqual(calls, list(urls))
        self.assertEqual(path.read_bytes(), data)
        self.assertIn("HTTP 404", out.getvalue())
        self.assertNotIn("synthetic private diagnostic", out.getvalue())
        self.assertNotIn("example.invalid", out.getvalue())

    def test_musl_uses_alpine_source_cache_after_upstream_failure(self):
        self.assertEqual(source.COMPONENTS['musl']['urls'], (
            'https://musl.libc.org/releases/musl-1.2.6.tar.gz',
            'https://distfiles.alpinelinux.org/distfiles/v3.24/musl-1.2.6.tar.gz',
        ))

        path = self.root / 'musl-1.2.6.tar.gz'
        expected = b'authenticated pinned source bytes'
        digest = hashlib.sha512(expected).hexdigest()
        urls = source.COMPONENTS['musl']['urls']
        calls = []

        def download(url, dest, algorithm, pinned, limit):
            calls.append(url)
            self.assertEqual(algorithm, 'sha512')
            self.assertEqual(pinned, digest)
            if url == urls[0]:
                raise urllib.error.URLError(OSError(source.errno.ENETUNREACH, 'upstream unavailable'))
            self.assertFalse(dest.exists())
            dest.write_bytes(expected)
            self.assertLessEqual(len(expected), limit)
            return len(expected)

        with patch.object(source.time, 'sleep'):
            self.assertEqual(source.retrieve(urls, path, 'sha512', digest, 100, download), len(expected))
        self.assertEqual(calls, [urls[0], urls[0], urls[1]])
        self.assertEqual(path.read_bytes(), expected)

    def test_missing_and_corrupt_source_fallback_fail_closed(self):
        path = self.root / 'source.tar.gz'
        urls = ('https://example.invalid/primary', 'https://example.invalid/mirror')
        digest = hashlib.sha512(b'expected').hexdigest()
        calls = []

        def missing(url, dest, algorithm, expected, limit):
            calls.append(url)
            raise urllib.error.HTTPError(url, 404, 'missing', {}, None)

        with self.assertRaisesRegex(ValueError, 'all pinned source endpoints failed'):
            source.retrieve(urls, path, 'sha512', digest, 100, missing)
        self.assertEqual(calls, list(urls))
        self.assertFalse(path.exists())

        calls.clear()

        def corrupt(url, dest, algorithm, expected, limit):
            calls.append(url)
            dest.write_bytes(b'wrong bytes')
            if hashlib.new(algorithm, dest.read_bytes()).hexdigest() != expected:
                raise ValueError('source hash mismatch')
            return dest.stat().st_size

        with self.assertRaisesRegex(ValueError, 'all pinned source endpoints failed'):
            source.retrieve(urls, path, 'sha512', digest, 100, corrupt)
        self.assertEqual(calls, list(urls))
        self.assertFalse(path.exists())

    def test_existing_file_not_removed_by_retry(self):
        path = self.root / "existing"
        path.write_bytes(b"keep")
        with self.assertRaisesRegex(ValueError, "already exists"):
            source.retrieve(("https://example.invalid/source",), path, "sha256", "0" * 64, 10, self.download)
        self.assertEqual(path.read_bytes(), b"keep")

    def test_transient_single_source_retry_discards_partial_file(self):
        path = self.root / "file"
        data = b"verified synthetic source"
        calls = []

        def download(url, dest, algorithm, expected, limit):
            calls.append(url)
            self.assertFalse(dest.exists())
            if len(calls) == 1:
                dest.write_bytes(b"partial response")
                raise urllib.error.URLError(TimeoutError("synthetic timeout"))
            dest.write_bytes(data)
            self.assertEqual(hashlib.new(algorithm, dest.read_bytes()).hexdigest(), expected)
            return len(data)

        out = io.StringIO()
        with patch.object(source.time, "sleep"), redirect_stdout(out):
            self.assertEqual(source.retrieve(("https://example.invalid/source",), path, "sha256",
                hashlib.sha256(data).hexdigest(), 100, download), len(data))
        self.assertEqual(calls, ["https://example.invalid/source"] * 2)
        self.assertEqual(path.read_bytes(), data)
        self.assertIn("transient failure; retrying once", out.getvalue())
        self.assertNotIn("synthetic timeout", out.getvalue())
        self.assertNotIn("example.invalid", out.getvalue())

    def test_transient_exhaustion_and_integrity_failure_do_not_advance(self):
        path = self.root / "file"
        calls = []

        def timeout(url, dest, algorithm, expected, limit):
            calls.append(url)
            dest.write_bytes(b"partial")
            raise urllib.error.URLError(TimeoutError("synthetic timeout"))

        with patch.object(source.time, "sleep"), self.assertRaisesRegex(ValueError, "all pinned source endpoints failed"):
            source.retrieve(("https://example.invalid/first", "https://example.invalid/second"), path,
                "sha256", "0" * 64, 100, timeout)
        self.assertEqual(calls, ["https://example.invalid/first"] * 2 + ["https://example.invalid/second"] * 2)
        self.assertFalse(path.exists())

        calls.clear()

        def mismatch(url, dest, algorithm, expected, limit):
            calls.append(url)
            dest.write_bytes(b"wrong but complete")
            raise ValueError("checksum mismatch")

        with patch.object(source.time, "sleep"), self.assertRaisesRegex(ValueError, "all pinned source endpoints failed"):
            source.retrieve(("https://example.invalid/first", "https://example.invalid/second"), path,
                "sha256", "0" * 64, 100, mismatch)
        self.assertEqual(calls, ["https://example.invalid/first", "https://example.invalid/second"])
        self.assertFalse(path.exists())

    def test_unclassified_network_failure_reports_safe_reason_type_without_retry(self):
        path = self.root / "file"
        calls = []
        out = io.StringIO()

        def fail(url, dest, algorithm, expected, limit):
            calls.append(url)
            raise urllib.error.URLError(RuntimeError("synthetic private diagnostic"))

        with redirect_stdout(out), self.assertRaisesRegex(ValueError, "all pinned source endpoints failed"):
            source.retrieve(("https://example.invalid/source",), path, "sha256", "0" * 64, 100, fail)
        self.assertEqual(calls, ["https://example.invalid/source"])
        self.assertIn("network failure (RuntimeError)", out.getvalue())
        self.assertNotIn("synthetic private diagnostic", out.getvalue())
        self.assertFalse(path.exists())

    def test_timed_out_system_error_retries_once_without_disclosing_message(self):
        path = self.root / "file"
        data = b"verified synthetic source"
        calls = []
        out = io.StringIO()

        def timeout_once(url, dest, algorithm, expected, limit):
            calls.append(url)
            if len(calls) == 1:
                raise urllib.error.URLError(OSError(source.errno.ETIMEDOUT, "synthetic private diagnostic"))
            dest.write_bytes(data)
            return len(data)

        with patch.object(source.time, "sleep"), redirect_stdout(out):
            self.assertEqual(source.retrieve(("https://example.invalid/source",), path, "sha256",
                hashlib.sha256(data).hexdigest(), 100, timeout_once), len(data))
        self.assertEqual(len(calls), 2)
        self.assertIn(f"TimeoutError errno={source.errno.ETIMEDOUT}", out.getvalue())
        self.assertNotIn("synthetic private diagnostic", out.getvalue())

    def test_wrong_notice_and_cleanup(self):
        self.component['notices'] = ('ABSENT',)
        with self.assertRaisesRegex(ValueError, 'missing upstream notice'):
            self.collect()
        self.assertEqual(list(self.root.iterdir()), [])

    def test_existing_destination_untouched(self):
        self.dest.mkdir()
        with self.assertRaisesRegex(ValueError, 'destination must be new'):
            self.collect()
        self.assertTrue(self.dest.is_dir())

    def test_recipe_path_traversal_refused(self):
        recipe = self.recipe.replace(b'change.patch', b'../change.patch')
        component = dict(self.component, recipe_sha256=hashlib.sha256(recipe).hexdigest())
        with self.assertRaisesRegex(ValueError, 'invalid recipe checksum entry'):
            source.manifest(recipe, component)

    def test_leading_underscore_source_filename(self):
        # Alpine musl's recipe includes a C source with this naming pattern.
        recipe = self.recipe.replace(b'change.patch', b'__synthetic.c')
        component = dict(self.component, recipe_sha256=hashlib.sha256(recipe).hexdigest())
        self.assertIn('__synthetic.c', source.manifest(recipe, component))

    def test_native_source_notice_must_match_image_pin(self):
        pins = {}
        for origin, component in source.COMPONENTS.items():
            directory = self.root / origin / 'notices'
            directory.mkdir(parents=True)
            for name in component['notices']:
                value = b'synthetic native notice'
                (directory / name).write_bytes(value)
                pins[origin + '-' + name] = hashlib.sha256(value).hexdigest()
        source.verify_notice_material(self.root, pins)
        (self.root / 'musl/notices/COPYRIGHT').write_bytes(b'changed')
        with self.assertRaisesRegex(ValueError, 'differs from image pin'):
            source.verify_notice_material(self.root, pins)

    def bundle(self):
        self.collect()
        components = {'synthetic': self.component}
        pins = {'synthetic-COPYRIGHT': hashlib.sha256(b'synthetic copyright notice\n').hexdigest()}
        bundle = self.root / 'native-source.tar'
        digest = source.pack_bundle(self.dest, bundle, components, pins)
        self.assertEqual(source.check_bundle(bundle, components, pins), digest)
        return bundle, components, pins

    def test_source_bundle_round_trip_and_determinism(self):
        bundle, components, pins = self.bundle()
        other = self.root / 'other.tar'
        self.assertEqual(source.pack_bundle(self.dest, other, components, pins), source.check_bundle(bundle, components, pins))

    def test_verified_bundle_materializes_only_into_a_new_source_workspace(self):
        bundle, components, pins = self.bundle()
        workspace = self.root / 'scan-material'
        digest = source.materialize_bundle(bundle, workspace, components, pins)
        self.assertEqual(digest, source.check_bundle(bundle, components, pins))
        self.assertEqual((workspace / 'synthetic/APKBUILD').read_bytes(), self.recipe)
        self.assertEqual((workspace / 'synthetic/synthetic.tar.gz').read_bytes(), self.data['synthetic.tar.gz'])
        self.assertEqual((workspace / 'source-inventory.json').is_file(), True)
        with self.assertRaisesRegex(ValueError, 'must be new'):
            source.materialize_bundle(bundle, workspace, components, pins)

    def test_source_bundle_modified_member(self):
        bundle, components, pins = self.bundle()
        with tarfile.open(bundle) as archive:
            offset = archive.getmember('synthetic/change.patch').offset_data
        with bundle.open('r+b') as raw:
            raw.seek(offset)
            raw.write(b'X')
        with self.assertRaisesRegex(ValueError, 'checksum mismatch'):
            source.check_bundle(bundle, components, pins)

    def test_source_bundle_hidden_trailing_data(self):
        bundle, components, pins = self.bundle()
        with bundle.open('r+b') as raw:
            raw.seek(-1, 2)
            raw.write(b'X')
        with self.assertRaisesRegex(ValueError, 'trailing'):
            source.check_bundle(bundle, components, pins)

    def test_incomplete_recipe_refused(self):
        component = dict(self.component, entries=3)
        with self.assertRaisesRegex(ValueError, 'incomplete recipe'):
            source.manifest(self.recipe, component)


if __name__ == '__main__':
    unittest.main()
