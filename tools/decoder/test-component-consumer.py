#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic component-pin resolution and local runtime staging tests."""
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import tempfile
import tarfile
import unittest
from types import SimpleNamespace
from unittest import mock

HERE = Path(__file__).resolve().parent


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


consumer = load("component_consumer", HERE / "component-consumer.py")
fixture_module = load("component_fixtures", HERE / "test-component.py")


class ComponentConsumerTests(unittest.TestCase):
    def lock(self, path, *, repository="ghcr.io/certain1989/decoder-components", digest="a", manifest="b"):
        value = {
            "schema": "org.podcairn.decoder-component-pins", "schema_version": 1,
            "repository": repository,
            "components": {
                "amd64": {"digest": "sha256:" + digest * 64, "manifest_sha256": manifest * 64},
                "arm64": {"digest": "sha256:" + digest * 64, "manifest_sha256": manifest * 64},
            },
        }
        path.write_bytes(consumer.canonical(value) + b"\n")

    def test_resolve_uses_immutable_platform_digest(self):
        with tempfile.TemporaryDirectory() as temp:
            lock = Path(temp) / "pins.json"
            self.lock(lock)
            pin = consumer.pin_for(lock, "arm64")
            self.assertEqual(pin["image"], "ghcr.io/certain1989/decoder-components@sha256:" + "a" * 64)
            self.assertEqual(pin["arch"], "arm64")
            self.assertEqual(pin["manifest_sha256"], "b" * 64)

    def test_unadmitted_repository_and_digest_fail_closed(self):
        with tempfile.TemporaryDirectory() as temp:
            lock = Path(temp) / "pins.json"
            value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 1,
                     "repository": None, "components": {"amd64": None, "arm64": None}}
            lock.write_bytes(consumer.canonical(value) + b"\n")
            with self.assertRaisesRegex(ValueError, "repository is not owner-admitted"):
                consumer.pin_for(lock, "amd64")
            self.lock(lock, digest="0")
            with self.assertRaisesRegex(ValueError, "immutable sha256 digest"):
                consumer.pin_for(lock, "amd64")

    def test_tagged_and_wrong_repository_pins_are_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            lock = Path(temp) / "pins.json"
            self.lock(lock, repository="docker.io/certain1989/decoder")
            with self.assertRaisesRegex(ValueError, "component repository is not owner-admitted"):
                consumer.pin_for(lock, "amd64")
            value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 1,
                     "repository": "ghcr.io/certain1989/decoder-components",
                     "components": {"amd64": {"digest": "latest", "manifest_sha256": "b" * 64},
                                    "arm64": None}}
            lock.write_bytes(consumer.canonical(value) + b"\n")
            with self.assertRaisesRegex(ValueError, "immutable sha256 digest"):
                consumer.pin_for(lock, "amd64")

    def test_non_integer_schema_version_is_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            lock = Path(temp) / "pins.json"
            value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": True,
                     "repository": "ghcr.io/certain1989/decoder-components",
                     "components": {"amd64": None, "arm64": None}}
            lock.write_bytes(consumer.canonical(value) + b"\n")
            with self.assertRaisesRegex(ValueError, "unknown component pin lock schema"):
                consumer.pin_for(lock, "amd64")

    def test_application_runtime_consumes_component_without_decoder_builder(self):
        dockerfile = (HERE.parents[1] / "Dockerfile").read_text()
        app_builder = (HERE / "build-application.sh").read_text()
        component_builder = (HERE / "Dockerfile.component").read_text()
        component_image = (HERE / "Dockerfile.component-image").read_text()
        self.assertIn("ARG DECODER_COMPONENT_IMAGE=scratch", dockerfile)
        self.assertIn("FROM ${DECODER_COMPONENT_IMAGE} AS decoder-runtime", dockerfile)
        self.assertIn("COPY --from=decoder-runtime /podcairn-ffmpeg", dockerfile)
        self.assertNotIn("decoder-builder", dockerfile)
        self.assertNotIn("provision.sh", dockerfile)
        self.assertNotIn("build.sh", dockerfile)
        self.assertIn("component-consumer.py resolve", app_builder)
        self.assertIn("DECODER_COMPONENT_IMAGE=$image", app_builder)
        self.assertIn("tools/decoder/build.sh", component_builder)
        self.assertIn("COPY . /", component_image)

    def test_application_builder_rejects_unadmitted_lock_before_image_tools(self):
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / "application.oci"
            result = subprocess.run(
                ["sh", str(HERE / "build-application.sh"), "amd64", str(output)],
                cwd=HERE.parents[1], text=True, capture_output=True, check=False,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("component repository is not owner-admitted", result.stderr)
            self.assertFalse(output.exists())

    def test_local_fixture_stages_only_runtime_bytes_after_manifest_check(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            package = Path(temp) / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            manifest = helper.seal(package, native, evidence)
            manifest_sha = hashlib.sha256((package / "component.json").read_bytes()).hexdigest()
            output = Path(temp) / "context"
            verified = SimpleNamespace(verify_package=lambda p, a, **_kw: helper.check(p))
            with mock.patch.object(consumer, "load_component_module", return_value=verified):
                consumer.stage(package, "amd64", manifest_sha, output)
            self.assertEqual((output / "podcairn-ffmpeg").read_bytes(), (package / "podcairn-ffmpeg").read_bytes())
            self.assertEqual((output / "podcairn-ffmpeg").stat().st_mode & 0o777, 0o555)
            self.assertEqual((output / "notices/FFmpeg.txt").read_bytes(), b"synthetic notice")
            self.assertEqual({p.relative_to(output).as_posix() for p in output.rglob("*") if p.is_file()},
                             {"podcairn-ffmpeg", "component.json", "notices/FFmpeg.txt"})
            self.assertEqual(manifest["component"]["architecture"], "amd64")

    def test_wrong_admitted_manifest_digest_does_not_create_context(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            package = Path(temp) / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            helper.seal(package, native, evidence)
            output = Path(temp) / "context"
            verified = SimpleNamespace(verify_package=lambda p, a, **_kw: helper.check(p))
            with mock.patch.object(consumer, "load_component_module", return_value=verified), \
                 self.assertRaisesRegex(ValueError, "manifest does not match"):
                consumer.stage(package, "amd64", "c" * 64, output)
            self.assertFalse(output.exists())

    def test_exported_image_rootfs_is_verified_before_context_staging(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            package = Path(temp) / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            helper.seal(package, native, evidence)
            manifest_sha = hashlib.sha256((package / "component.json").read_bytes()).hexdigest()
            rootfs = Path(temp) / "component-rootfs.tar"
            with tarfile.open(rootfs, "w:") as archive:
                for path in sorted(package.rglob("*")):
                    archive.add(path, arcname=path.relative_to(package).as_posix(), recursive=False)
            output = Path(temp) / "context"
            verified_package = Path(temp) / "verified-package"
            verifier = SimpleNamespace(
                MAX_TOTAL=fixture_module.component.MAX_TOTAL,
                MAX_FILE=fixture_module.component.MAX_FILE,
                safe_path=fixture_module.component.safe_path,
                verify_package=lambda p, a, **_kw: helper.check(p),
            )
            with mock.patch.object(consumer, "load_component_module", return_value=verifier):
                consumer.unpack_and_stage(rootfs, "amd64", manifest_sha, output,
                                          package_output=verified_package)
            self.assertEqual((output / "podcairn-ffmpeg").read_bytes(), (package / "podcairn-ffmpeg").read_bytes())
            self.assertEqual((output / "notices/FFmpeg.txt").read_bytes(), b"synthetic notice")
            self.assertEqual((verified_package / "component.json").read_bytes(),
                             (package / "component.json").read_bytes())
            self.assertEqual({p.relative_to(verified_package).as_posix() for p in verified_package.rglob("*") if p.is_file()},
                             set(json.loads((package / "component.json").read_text())["files"]) | {"component.json"})

    def test_rootfs_rejects_traversal_member(self):
        with tempfile.TemporaryDirectory() as temp:
            rootfs = Path(temp) / "bad.tar"
            with tarfile.open(rootfs, "w:") as archive:
                item = tarfile.TarInfo("../escape")
                item.size = 1
                archive.addfile(item, io.BytesIO(b"x"))
            output = Path(temp) / "context"
            with self.assertRaisesRegex(ValueError, "non-canonical component image path"):
                consumer.unpack_and_stage(rootfs, "amd64", "b" * 64, output)
            self.assertFalse(output.exists())

    def test_rootfs_rejects_noncanonical_path_aliases(self):
        for name in ("files//decoder", "files/./decoder", "files/../decoder"):
            with self.subTest(name=name), tempfile.TemporaryDirectory() as temp:
                rootfs = Path(temp) / "bad.tar"
                with tarfile.open(rootfs, "w:") as archive:
                    item = tarfile.TarInfo(name)
                    item.size = 1
                    archive.addfile(item, io.BytesIO(b"x"))
                output = Path(temp) / "context"
                with self.assertRaisesRegex(ValueError, "non-canonical component image path"):
                    consumer.unpack_and_stage(rootfs, "amd64", "b" * 64, output)
                self.assertFalse(output.exists())

    def test_rootfs_rejects_links_and_special_files(self):
        for kind in (tarfile.SYMTYPE, tarfile.LNKTYPE, tarfile.FIFOTYPE):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as temp:
                rootfs = Path(temp) / "bad.tar"
                with tarfile.open(rootfs, "w:") as archive:
                    item = tarfile.TarInfo("decoder")
                    item.type = kind
                    item.linkname = "elsewhere" if kind != tarfile.FIFOTYPE else ""
                    archive.addfile(item)
                output = Path(temp) / "context"
                expected = "unsupported or oversized" if kind == tarfile.FIFOTYPE else "duplicate, linked or sparse"
                with self.assertRaisesRegex(ValueError, expected):
                    consumer.unpack_and_stage(rootfs, "amd64", "b" * 64, output)
                self.assertFalse(output.exists())

    def test_rootfs_rejects_duplicate_members(self):
        with tempfile.TemporaryDirectory() as temp:
            rootfs = Path(temp) / "bad.tar"
            with tarfile.open(rootfs, "w:") as archive:
                for _ in range(2):
                    item = tarfile.TarInfo("decoder")
                    item.size = 1
                    archive.addfile(item, io.BytesIO(b"x"))
            output = Path(temp) / "context"
            with self.assertRaisesRegex(ValueError, "duplicate, linked or sparse"):
                consumer.unpack_and_stage(rootfs, "amd64", "b" * 64, output)
            self.assertFalse(output.exists())


if __name__ == "__main__":
    unittest.main(verbosity=2)
