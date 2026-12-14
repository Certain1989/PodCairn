#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic component-pin resolution and local runtime staging tests."""
import gzip
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import sys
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
            "schema": "org.podcairn.decoder-component-pins", "schema_version": 2,
            "repository": repository,
            "components": {
                "amd64": {"digest": "sha256:" + digest * 64, "manifest_sha256": manifest * 64,
                          "recipe_sha256": "e" * 64, "qualification_policy_sha256": "f" * 64},
                "arm64": {"digest": "sha256:" + digest * 64, "manifest_sha256": manifest * 64,
                          "recipe_sha256": "e" * 64, "qualification_policy_sha256": "f" * 64},
            },
        }
        path.write_bytes(consumer.canonical(value) + b"\n")

    def fixture_pin(self, path, manifest, manifest_sha):
        identities = fixture_module.component.identity_digests(manifest["recipe"], manifest["qualification_policy"])
        value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 2,
                 "repository": "ghcr.io/certain1989/decoder-components",
                 "components": {"amd64": {"digest": "sha256:" + "a" * 64,
                                             "manifest_sha256": manifest_sha, **identities},
                                "arm64": {"digest": "sha256:" + "b" * 64,
                                          "manifest_sha256": "c" * 64, **identities}}}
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
            value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 2,
                     "repository": "ghcr.io/certain1989/decoder-components",
                     "components": {"amd64": {"digest": "latest", "manifest_sha256": "b" * 64,
                                                 "recipe_sha256": "e" * 64, "qualification_policy_sha256": "f" * 64},
                                    "arm64": {"digest": "sha256:" + "a" * 64, "manifest_sha256": "b" * 64,
                                              "recipe_sha256": "e" * 64, "qualification_policy_sha256": "f" * 64}}}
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
        image_verifier = (HERE / "verify-component-image.sh").read_text()
        self.assertIn("component-consumer.py verify-rootfs", image_verifier)
        self.assertNotIn("component-consumer.py stage-rootfs", image_verifier)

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
            verified = SimpleNamespace(verify_package=lambda p, a, **_kw: helper.check(p),
                                       identity_digests=fixture_module.component.identity_digests,
                                       MAX_TOTAL=fixture_module.component.MAX_TOTAL,
                                       MAX_FILE=fixture_module.component.MAX_FILE,
                                       safe_path=fixture_module.component.safe_path)
            lock = Path(temp) / "pins.json"
            self.fixture_pin(lock, manifest, manifest_sha)
            with mock.patch.object(consumer, "load_component_module", return_value=verified):
                consumer.stage(package, "amd64", manifest_sha, output, lock)
            self.assertEqual((output / "podcairn-ffmpeg").read_bytes(), (package / "podcairn-ffmpeg").read_bytes())
            self.assertEqual((output / "podcairn-ffmpeg").stat().st_mode & 0o777, 0o555)
            self.assertEqual((output / "notices/CREDITS").read_bytes(), b"synthetic notice: CREDITS")
            self.assertIn("notices/COPYING.LGPLv2.1", {p.relative_to(output).as_posix() for p in output.rglob("*") if p.is_file()})
            self.assertEqual(manifest["component"]["architecture"], "amd64")

    def test_wrong_admitted_manifest_digest_does_not_create_context(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            package = Path(temp) / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            helper.seal(package, native, evidence)
            output = Path(temp) / "context"
            verified = SimpleNamespace(verify_package=lambda p, a, **_kw: helper.check(p),
                                       identity_digests=fixture_module.component.identity_digests,
                                       MAX_TOTAL=fixture_module.component.MAX_TOTAL,
                                       MAX_FILE=fixture_module.component.MAX_FILE,
                                       safe_path=fixture_module.component.safe_path)
            with mock.patch.object(consumer, "load_component_module", return_value=verified), \
                 self.assertRaisesRegex(ValueError, "manifest does not match"):
                consumer.stage(package, "amd64", "c" * 64, output)
            self.assertFalse(output.exists())

    def test_actual_manifest_must_equal_pin_even_when_caller_hash_matches(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            package = root / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            manifest = helper.seal(package, native, evidence)
            actual_sha = hashlib.sha256((package / "component.json").read_bytes()).hexdigest()
            lock = root / "pins.json"
            self.fixture_pin(lock, manifest, actual_sha)
            changed_pin = json.loads(lock.read_text())
            changed_pin["components"]["amd64"]["manifest_sha256"] = "9" * 64
            lock.write_bytes(consumer.canonical(changed_pin) + b"\n")
            output = root / "context"
            verified = SimpleNamespace(verify_package=lambda p, a, **_kw: helper.check(p),
                                       identity_digests=fixture_module.component.identity_digests,
                                       MAX_TOTAL=fixture_module.component.MAX_TOTAL,
                                       MAX_FILE=fixture_module.component.MAX_FILE,
                                       safe_path=fixture_module.component.safe_path)
            with mock.patch.object(consumer, "load_component_module", return_value=verified), \
                 self.assertRaisesRegex(ValueError, "manifest does not match the admitted pin"):
                consumer.stage(package, "amd64", actual_sha, output, lock)
            self.assertFalse(output.exists())
            rootfs = root / "rootfs.tar"
            with tarfile.open(rootfs, "w") as archive:
                for path in sorted(package.rglob("*")):
                    if path.is_file():
                        data = path.read_bytes()
                        info = tarfile.TarInfo(path.relative_to(package).as_posix())
                        info.mode = path.stat().st_mode & 0o777
                        info.size = len(data)
                        archive.addfile(info, io.BytesIO(data))
            rootfs_output = root / "rootfs-context"
            with mock.patch.object(consumer, "load_component_module", return_value=verified), \
                 self.assertRaisesRegex(ValueError, "manifest does not match the admitted pin"):
                consumer.unpack_and_stage(rootfs, "amd64", actual_sha, rootfs_output, lock_path=lock)
            self.assertFalse(rootfs_output.exists())

    def test_rootfs_unpack_rejects_special_file_mode_before_normalization(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            package = root / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            manifest = helper.seal(package, native, evidence)
            manifest_sha = hashlib.sha256((package / "component.json").read_bytes()).hexdigest()
            lock = root / "pins.json"
            self.fixture_pin(lock, manifest, manifest_sha)
            rootfs = root / "rootfs.tar"
            with tarfile.open(rootfs, "w") as archive:
                for path in sorted(package.rglob("*")):
                    if not path.is_file():
                        continue
                    data = path.read_bytes()
                    info = tarfile.TarInfo(path.relative_to(package).as_posix())
                    info.mode = (path.stat().st_mode & 0o777) | (0o4000 if info.name == "component.json" else 0)
                    info.size = len(data)
                    archive.addfile(info, io.BytesIO(data))
            output = root / "staged"
            with self.assertRaisesRegex(ValueError, "special component file mode"):
                consumer.unpack_and_stage(rootfs, "amd64", manifest_sha, output, lock_path=lock)
            self.assertFalse(output.exists())
            directory_tar = root / "special-directory.tar"
            with tarfile.open(directory_tar, "w") as archive:
                info = tarfile.TarInfo("notices/")
                info.type = tarfile.DIRTYPE
                info.mode = 0o4777
                archive.addfile(info)
            with self.assertRaisesRegex(ValueError, "special component directory mode"):
                consumer.unpack_and_stage(directory_tar, "amd64", manifest_sha, output, lock_path=lock)
            self.assertFalse(output.exists())

    def test_exported_image_rootfs_is_verified_before_context_staging(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            package = Path(temp) / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            helper.seal(package, native, evidence)
            manifest_sha = hashlib.sha256((package / "component.json").read_bytes()).hexdigest()
            lock = Path(temp) / "pins.json"
            self.fixture_pin(lock, json.loads((package / "component.json").read_text()), manifest_sha)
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
                identity_digests=fixture_module.component.identity_digests,
            )
            with mock.patch.object(consumer, "load_component_module", return_value=verifier):
                consumer.unpack_and_stage(rootfs, "amd64", manifest_sha, output,
                                          package_output=verified_package, lock_path=lock)
            self.assertEqual((output / "podcairn-ffmpeg").read_bytes(), (package / "podcairn-ffmpeg").read_bytes())
            self.assertEqual((output / "notices/CREDITS").read_bytes(), b"synthetic notice: CREDITS")
            self.assertEqual((verified_package / "component.json").read_bytes(),
                             (package / "component.json").read_bytes())
            self.assertEqual({p.relative_to(verified_package).as_posix() for p in verified_package.rglob("*") if p.is_file()},
                             set(json.loads((package / "component.json").read_text())["files"]) | {"component.json"})

    def test_local_image_readback_verifies_without_production_admission(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            package = root / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            helper.seal(package, native, evidence)
            manifest_sha = hashlib.sha256((package / "component.json").read_bytes()).hexdigest()
            rootfs = root / "component-rootfs.tar"
            with tarfile.open(rootfs, "w:") as archive:
                for path in sorted(package.rglob("*")):
                    archive.add(path, arcname=path.relative_to(package).as_posix(), recursive=False)
            verifier = SimpleNamespace(
                MAX_TOTAL=fixture_module.component.MAX_TOTAL,
                MAX_FILE=fixture_module.component.MAX_FILE,
                safe_path=fixture_module.component.safe_path,
                verify_package=lambda p, a, **_kw: helper.check(p),
                identity_digests=fixture_module.component.identity_digests,
            )
            local_output = root / "local-context"
            with mock.patch.object(consumer, "load_component_module", return_value=verifier):
                consumer.unpack_and_stage(rootfs, "amd64", manifest_sha, local_output,
                                          require_admitted=False)
            self.assertEqual((local_output / "podcairn-ffmpeg").read_bytes(),
                             (package / "podcairn-ffmpeg").read_bytes())
            self.assertEqual((local_output / "component.json").read_bytes(),
                             (package / "component.json").read_bytes())
            self.assertEqual((local_output / "notices/CREDITS").read_bytes(), b"synthetic notice: CREDITS")
            admitted_output = root / "admitted-context"
            with mock.patch.object(consumer, "load_component_module", return_value=verifier), \
                 self.assertRaisesRegex(ValueError, "repository is not owner-admitted"):
                consumer.unpack_and_stage(rootfs, "amd64", manifest_sha, admitted_output)
            self.assertFalse(admitted_output.exists())

    def test_verify_rootfs_cli_selects_local_verification_only(self):
        args = ["component-consumer.py", "verify-rootfs", "/tmp/image-layer.tar", "/tmp/staged",
                "--arch", "amd64", "--manifest-sha256", "a" * 64]
        with mock.patch.object(sys, "argv", args), \
             mock.patch.object(consumer, "unpack_and_stage") as unpack:
            consumer.main()
        self.assertEqual(unpack.call_args.args,
                         (Path("/tmp/image-layer.tar"), "amd64", "a" * 64, Path("/tmp/staged")))
        self.assertIs(unpack.call_args.kwargs["require_admitted"], False)

    def saved_image(self, path, layer, *, arch="amd64", compressed=False,
                    wrong_config=False, wrong_blob=False, wrong_diff=False,
                    extra_layer=False, duplicate=False):
        """Independent fixture for Docker 28's image-save manifest/blob format."""
        blob = gzip.compress(layer, mtime=0) if compressed else layer
        layer_hash = hashlib.sha256(blob).hexdigest()
        layer_path = "blobs/sha256/" + ("b" * 64 if wrong_blob else layer_hash)
        diff_id = "sha256:" + ("a" * 64 if wrong_diff else hashlib.sha256(layer).hexdigest())
        config = json.dumps({"os": "linux", "architecture": arch,
                             "rootfs": {"type": "layers", "diff_ids": [diff_id]}}).encode()
        image_id = "sha256:" + ("c" * 64 if wrong_config else hashlib.sha256(config).hexdigest())
        config_path = "blobs/sha256/" + image_id[7:]
        layers = [layer_path] * (2 if extra_layer else 1)
        manifest = json.dumps([{"Config": config_path, "RepoTags": None, "Layers": layers}]).encode()
        with tarfile.open(path, "w:") as archive:
            entries = [("manifest.json", manifest), (config_path, config), (layer_path, blob)]
            if duplicate:
                entries.append((layer_path, blob))
            for name, data in entries:
                item = tarfile.TarInfo(name)
                item.size = len(data)
                archive.addfile(item, io.BytesIO(data))
        return image_id

    def test_saved_image_layer_has_only_verified_package_bytes(self):
        helper = fixture_module.ComponentTests()
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            package = root / "package"
            package.mkdir()
            native, evidence = helper.package(package)
            helper.seal(package, native, evidence)
            manifest_sha = hashlib.sha256((package / "component.json").read_bytes()).hexdigest()
            lock = root / "pins.json"
            self.fixture_pin(lock, json.loads((package / "component.json").read_text()), manifest_sha)
            # Docker 28 creates a separate init layer when a container is
            # created. It is not part of the one-layer scratch image itself.
            layer = io.BytesIO()
            with tarfile.open(fileobj=layer, mode="w:") as archive:
                for path in sorted(package.rglob("*")):
                    archive.add(path, arcname=path.relative_to(package).as_posix(), recursive=False)
            saved = root / "image.tar"
            for compressed in (False, True):
                with self.subTest(compressed=compressed):
                    image_id = self.saved_image(saved, layer.getvalue(), compressed=compressed)
                    rootfs = root / ("rootfs-" + str(compressed) + ".tar")
                    output = root / ("staged-" + str(compressed))
                    consumer.image_layer(saved, "amd64", image_id, rootfs)
                    self.assertEqual(rootfs.read_bytes(), layer.getvalue())
                    verifier = SimpleNamespace(
                        MAX_TOTAL=fixture_module.component.MAX_TOTAL,
                        MAX_FILE=fixture_module.component.MAX_FILE,
                        safe_path=fixture_module.component.safe_path,
                        verify_package=lambda p, a, **_kw: helper.check(p),
                        identity_digests=fixture_module.component.identity_digests,
                    )
                    with mock.patch.object(consumer, "load_component_module", return_value=verifier):
                        consumer.unpack_and_stage(rootfs, "amd64", manifest_sha, output, lock_path=lock)
                    self.assertEqual((output / "podcairn-ffmpeg").read_bytes(),
                                     (package / "podcairn-ffmpeg").read_bytes())

    def test_saved_image_layer_rejects_wrong_identity_or_structure(self):
        for options, message in (({"arch": "arm64"}, "platform mismatch"),
                                 ({"wrong_config": True}, "config digest mismatch"),
                                 ({"wrong_blob": True}, "blob digest mismatch"),
                                 ({"wrong_diff": True}, "diff ID mismatch"),
                                 ({"extra_layer": True}, "one layer"),
                                 ({"duplicate": True}, "duplicate saved image")):
            with self.subTest(options=options), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                saved, output = root / "image.tar", root / "layer.tar"
                image_id = self.saved_image(saved, b"synthetic layer", **options)
                with self.assertRaisesRegex(ValueError, message):
                    consumer.image_layer(saved, "amd64", image_id, output)
                self.assertFalse(output.exists())

    def test_component_layer_rejects_daemon_init_files(self):
        # Never fix container-export contamination by permitting hidden paths.
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            layer = io.BytesIO()
            with tarfile.open(fileobj=layer, mode="w:") as archive:
                archive.addfile(tarfile.TarInfo(".dockerenv"))
            saved, rootfs = root / "image.tar", root / "layer.tar"
            image_id = self.saved_image(saved, layer.getvalue())
            consumer.image_layer(saved, "amd64", image_id, rootfs)
            with self.assertRaisesRegex(ValueError, "unsafe component path"):
                consumer.unpack_and_stage(rootfs, "amd64", "b" * 64, root / "context")
            self.assertFalse((root / "context").exists())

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
