#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic format and consumer checks for the inert build-input bundle."""
import importlib.util
import io
import copy
import hashlib
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch
from contextlib import redirect_stdout

ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("build_input_bundle", ROOT / "tools/build-input-bundle.py")
bundle = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(bundle)
real_locked_inputs = bundle.locked_inputs
EXPECTED = {
    "apks/x86_64/synthetic-1-r0.apk": None,
    "native/native-runtime-source.tar": None,
}


def add(archive, name, data):
    info = tarfile.TarInfo(name)
    info.size = len(data)
    info.mode = 0o644
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    info.mtime = 0
    archive.addfile(info, io.BytesIO(data))


class BundleFormat(unittest.TestCase):
    def test_current_lock_union_validates_for_both_platforms(self):
        locked = real_locked_inputs(ROOT)
        self.assertIn("apks/x86_64/busybox-1.37.0-r32.apk", locked)
        self.assertIn("apks/aarch64/busybox-1.37.0-r32.apk", locked)
        self.assertIn("native/native-runtime-source.tar", locked)
        self.assertEqual(list(locked), sorted(locked))

    def test_oci_transport_recipe_is_inert(self):
        recipe = (ROOT / "tools/build-inputs.Dockerfile").read_text()
        self.assertIn("FROM scratch\n", recipe)
        self.assertIn("ADD podcairn-build-inputs.tar /\n", recipe)
        self.assertNotRegex(recipe, r"(?m)^\s*(RUN|ENTRYPOINT|CMD|USER|ONBUILD)\b")

    def test_offline_consumer_disables_network_for_all_acquisition_steps(self):
        with tempfile.TemporaryDirectory() as temporary:
            generated = Path(temporary) / "Dockerfile.offline"
            bundle.offline_dockerfile(generated)
            dockerfile = generated.read_text()
            self.assertEqual(dockerfile.count("--network=none --mount=type=bind,from=podcairn-inputs"), 3)
            self.assertIn("PODCAIRN_BUILD_INPUTS=/podcairn-build-inputs sh /tmp/patch-builder.sh fetch", dockerfile)
            self.assertIn("PODCAIRN_BUILD_INPUTS=/podcairn-build-inputs sh tools/decoder/provision.sh fetch", dockerfile)
            self.assertIn("PODCAIRN_BUILD_INPUTS=/podcairn-build-inputs sh tools/decoder/fetch-source.sh", dockerfile)
            self.assertTrue(dockerfile.endswith("\n"))

    def test_acquisition_falls_back_only_for_missing_locked_objects(self):
        data = b"locked package bytes"
        expected = bundle.hashlib.sha256(data).hexdigest()
        calls = []

        class Response:
            def __init__(self):
                self.remaining = data

            def __enter__(self):
                return self

            def __exit__(self, *_):
                return None

            def read(self, size):
                result, self.remaining = self.remaining[:size], self.remaining[size:]
                return result

        def open_url(url, timeout):
            calls.append(url)
            if len(calls) == 1:
                raise bundle.urllib.error.HTTPError(url, 404, "missing", {}, None)
            return Response()

        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            destination = root / "package.apk"
            with patch.object(bundle.time, "sleep"):
                size = bundle.fetch_object(destination,
                    ["https://dl-cdn.alpinelinux.org/package.apk", "https://ftp.halifax.rwth-aachen.de/package.apk"],
                    expected, 1024, "synthetic/package.apk", bundle.time.monotonic() + 30,
                    allow_missing_mirrors=True, opener=open_url)
            self.assertEqual(size, len(data))
            self.assertEqual(destination.read_bytes(), data)
            self.assertEqual(len(calls), 2)
            self.assertEqual(sorted(x.name for x in root.iterdir()), ["package.apk"])

    def test_license_inventory_acquisition_needs_only_locked_apks(self):
        data = b"locked APK bytes"
        digest = hashlib.sha256(data).hexdigest()
        expected = {"apks/aarch64/sample-1-r0.apk": digest,
                    "apks/x86_64/sample-1-r0.apk": digest}
        calls = []

        def fetch(destination, urls, pinned, limit, label, deadline, **kwargs):
            calls.append((label, pinned))
            destination.parent.mkdir(parents=True, exist_ok=True)
            destination.write_bytes(data)
            return len(data)

        with tempfile.TemporaryDirectory() as temporary, \
             patch.object(bundle, "locked_inputs", return_value=expected), \
             patch.object(bundle, "fetch_object", side_effect=fetch), \
             redirect_stdout(io.StringIO()):
            root = Path(temporary)
            staging = root / "staging"
            bundle.acquire_locked_apks(staging, root=root)
            self.assertEqual(sorted(path.relative_to(staging).as_posix()
                                    for path in staging.rglob("*") if path.is_file()), sorted(expected))
            self.assertEqual(sorted(calls), [("aarch64/sample-1-r0.apk", digest),
                                             ("x86_64/sample-1-r0.apk", digest)])

    def test_acquisition_integrity_and_size_failures_clean_scratch(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            destination = root / "package.apk"

            class Response:
                def __init__(self): self.remaining = b"bad bytes"
                def __enter__(self): return self
                def __exit__(self, *_): return None
                def read(self, size):
                    result, self.remaining = self.remaining[:size], self.remaining[size:]
                    return result

            calls = []
            def open_url(url, timeout):
                calls.append(url)
                return Response()

            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                bundle.fetch_object(destination,
                    ["https://dl-cdn.alpinelinux.org/package.apk", "https://ftp.halifax.rwth-aachen.de/package.apk"],
                    "0" * 64, 1024, "synthetic/package.apk", bundle.time.monotonic() + 30,
                    allow_missing_mirrors=True, opener=open_url)
            self.assertEqual(len(calls), 1)
            self.assertFalse(destination.exists())
            self.assertEqual(list(root.iterdir()), [])

            class Redirected(Response):
                def geturl(self): return "https://unapproved.example/package.apk"
                def read(self, _): raise AssertionError("redirect body must not be read")

            with self.assertRaisesRegex(ValueError, "unapproved build-input redirect"):
                bundle.fetch_object(destination, ["https://dl-cdn.alpinelinux.org/package.apk"],
                    "0" * 64, 1024, "synthetic/package.apk", bundle.time.monotonic() + 30,
                    opener=lambda url, timeout: Redirected())
            self.assertEqual(list(root.iterdir()), [])

    def test_acquisition_retries_transient_once_and_cleans_exhaustion(self):
        data = b"locked package bytes"
        expected = bundle.hashlib.sha256(data).hexdigest()

        class Response:
            def __init__(self): self.remaining = data
            def __enter__(self): return self
            def __exit__(self, *_): return None
            def read(self, size):
                result, self.remaining = self.remaining[:size], self.remaining[size:]
                return result

        with tempfile.TemporaryDirectory() as temporary, patch.object(bundle.time, "sleep"):
            root = Path(temporary)
            destination = root / "package.apk"
            calls = []

            def transient_once(url, timeout):
                calls.append(url)
                if len(calls) == 1:
                    raise bundle.urllib.error.URLError(TimeoutError("synthetic timeout"))
                return Response()

            size = bundle.fetch_object(destination, ["https://dl-cdn.alpinelinux.org/package.apk"],
                expected, 1024, "synthetic/package.apk", bundle.time.monotonic() + 30,
                opener=transient_once)
            self.assertEqual(size, len(data))
            self.assertEqual(len(calls), 2)

            destination.unlink()
            calls.clear()

            def transient_string_once(url, timeout):
                calls.append(url)
                if len(calls) == 1:
                    raise bundle.urllib.error.URLError("timed out")
                return Response()

            size = bundle.fetch_object(destination, ["https://dl-cdn.alpinelinux.org/package.apk"],
                expected, 1024, "synthetic/package.apk", bundle.time.monotonic() + 30,
                opener=transient_string_once)
            self.assertEqual(size, len(data))
            self.assertEqual(len(calls), 2)

            destination.unlink()
            calls.clear()

            def transient_mirror(url, timeout):
                calls.append(url)
                if len(calls) <= 2:
                    raise bundle.urllib.error.URLError(TimeoutError("synthetic timeout"))
                return Response()

            size = bundle.fetch_object(destination,
                ["https://dl-cdn.alpinelinux.org/package.apk", "https://ftp.halifax.rwth-aachen.de/package.apk"],
                expected, 1024, "synthetic/package.apk", bundle.time.monotonic() + 30,
                allow_missing_mirrors=True, opener=transient_mirror)
            self.assertEqual(size, len(data))
            self.assertEqual(calls, [
                "https://dl-cdn.alpinelinux.org/package.apk",
                "https://dl-cdn.alpinelinux.org/package.apk",
                "https://ftp.halifax.rwth-aachen.de/package.apk",
            ])

            destination.unlink()
            calls.clear()

            def always_missing(url, timeout):
                calls.append(url)
                raise bundle.urllib.error.HTTPError(url, 404, "missing", {}, None)

            with self.assertRaisesRegex(ValueError, "HTTP 404"):
                bundle.fetch_object(destination, ["https://dl-cdn.alpinelinux.org/package.apk"],
                    expected, 1024, "synthetic/package.apk", bundle.time.monotonic() + 30,
                    allow_missing_mirrors=True, opener=always_missing)
            self.assertEqual(len(calls), 1)
            self.assertFalse(destination.exists())
            self.assertEqual(sorted(x.name for x in root.iterdir()), [])

            with self.assertRaisesRegex(ValueError, "oversize"):
                bundle.fetch_object(destination, ["https://dl-cdn.alpinelinux.org/package.apk"],
                    "0" * 64, 2, "synthetic/package.apk", bundle.time.monotonic() + 30,
                    opener=lambda url, timeout: Response())
            self.assertFalse(destination.exists())
            self.assertEqual(list(root.iterdir()), [])

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.input = self.root / "input"
        (self.input / "apks/x86_64").mkdir(parents=True)
        (self.input / "native").mkdir()
        (self.input / "apks/x86_64/synthetic-1-r0.apk").write_bytes(b"locked apk")
        (self.input / "native/native-runtime-source.tar").write_bytes(b"checked native source bundle")
        self.output = self.root / "build-inputs.tar"
        self.extract = self.root / "extracted"
        self.expected = dict(EXPECTED)
        self.revision = bundle.subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
        self.identity = {
            "format": bundle.VERSION,
            "source_revision": self.revision,
            "platforms": bundle.PLATFORMS,
            "builder_base": "golang:1.27.5-alpine3.24@sha256:" + "a" * 64,
            "toolchain": {"go": "go1.27.5", "alpine": "3.24", "buildkit": ["v0.35.1", "sha256:" + "b" * 64]},
            "locks": {},
            "recipes": {},
        }
        self.patches = (
            patch.object(bundle, "locked_inputs", return_value=self.expected),
            patch.object(bundle, "verify_native_source"),
            patch.object(bundle, "build_identity", side_effect=self.build_identity),
        )
        for item in self.patches:
            item.start()

    def tearDown(self):
        for item in reversed(self.patches):
            item.stop()
        self.temp.cleanup()

    def create(self):
        bundle.create_bundle(self.input, self.output, self.revision)
        return self.revision

    def build_identity(self, root, revision):
        self.assertEqual(revision, self.revision)
        return copy.deepcopy(self.identity)

    def test_roundtrip_is_canonical_and_extracts_only_verified_data(self):
        revision = self.create()
        manifest = bundle.read_bundle(self.output, self.extract, revision)
        self.assertEqual(manifest["format"], bundle.VERSION)
        self.assertEqual(manifest["source_revision"], revision)
        self.assertEqual((self.extract / "apks/x86_64/synthetic-1-r0.apk").read_bytes(), b"locked apk")
        self.assertEqual((self.extract / "native/native-runtime-source.tar").read_bytes(), b"checked native source bundle")
        self.assertEqual((self.extract / "apks/x86_64/synthetic-1-r0.apk").stat().st_mode & 0o777, 0o600)

    def test_corrupt_member_and_trailing_data_are_rejected(self):
        revision = self.create()
        corrupt = self.root / "corrupt.tar"
        with tarfile.open(self.output, "r:") as source, tarfile.open(corrupt, "w", format=tarfile.USTAR_FORMAT) as target:
            for member in source.getmembers():
                data = source.extractfile(member).read()
                if member.name.endswith("synthetic-1-r0.apk"):
                    data = b"corrupt ap"
                add(target, member.name, data)
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            bundle.read_bundle(corrupt, expected_revision=revision)

        trailing = self.root / "trailing.tar"
        trailing.write_bytes(self.output.read_bytes() + b"unlisted payload")
        with self.assertRaisesRegex(ValueError, "trailing"):
            bundle.read_bundle(trailing)

    def test_manifest_digest_unknown_format_duplicate_and_link_are_rejected(self):
        revision = self.create()
        corrupt_manifest = self.root / "manifest-digest.tar"
        with tarfile.open(self.output, "r:") as source, tarfile.open(corrupt_manifest, "w", format=tarfile.USTAR_FORMAT) as target:
            for member in source.getmembers():
                data = source.extractfile(member).read()
                if member.name == "manifest.json":
                    import json
                    manifest = json.loads(data)
                    manifest["entries"][0]["sha256"] = "0" * 64
                    data = (json.dumps(manifest, sort_keys=True, indent=2) + "\n").encode()
                add(target, member.name, data)
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            bundle.read_bundle(corrupt_manifest, expected_revision=revision)

        unknown = self.root / "unknown-format.tar"
        with tarfile.open(self.output, "r:") as source, tarfile.open(unknown, "w", format=tarfile.USTAR_FORMAT) as target:
            for member in source.getmembers():
                data = source.extractfile(member).read()
                if member.name == "manifest.json":
                    import json
                    manifest = json.loads(data)
                    manifest["format"] = 2
                    data = (json.dumps(manifest, sort_keys=True, indent=2) + "\n").encode()
                add(target, member.name, data)
        with self.assertRaisesRegex(ValueError, "unknown build-input manifest format"):
            bundle.read_bundle(unknown)

        linked = self.root / "linked.tar"
        with tarfile.open(self.output, "r:") as source, tarfile.open(linked, "w", format=tarfile.USTAR_FORMAT) as target:
            members = source.getmembers()
            for member in members:
                if member.name == "inputs/" + next(name for name in self.expected if name.startswith("apks/")):
                    link = tarfile.TarInfo(member.name)
                    link.type = tarfile.SYMTYPE
                    link.linkname = "../../outside"
                    target.addfile(link)
                else:
                    add(target, member.name, source.extractfile(member).read())
        with self.assertRaisesRegex(ValueError, "member types"):
            bundle.read_bundle(linked)

    def test_extra_source_and_existing_destinations_are_refused(self):
        (self.input / "native/unexpected.sh").write_text("exit 0\n")
        with self.assertRaisesRegex(ValueError, "extra build-input file"):
            self.create()
        (self.input / "native/unexpected.sh").unlink()
        self.output.write_bytes(b"existing")
        with self.assertRaisesRegex(ValueError, "destination must be new"):
            self.create()


if __name__ == "__main__":
    unittest.main()
