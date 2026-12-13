#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic integrity and admission checks for decoder component packages."""
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

SPEC = importlib.util.spec_from_file_location("decoder_component", Path(__file__).with_name("component.py"))
component = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(component)


class ComponentTests(unittest.TestCase):
    def package(self, root):
        (root / "qualification").mkdir()
        (root / "corresponding-source/runtime").mkdir(parents=True)
        (root / "notices").mkdir()
        files = {
            "podcairn-ffmpeg": b"synthetic executable",
            "ffmpeg-source.tar.gz": b"synthetic corresponding source",
            "corresponding-source/runtime/native-runtime-source.tar": b"synthetic runtime source",
            "corresponding-source/runtime/native-advisories.json": b"synthetic advisories",
            "corresponding-source/runtime/native-source-record.json": b"synthetic source record",
            "notices/FFmpeg.txt": b"synthetic notice",
        }
        for name, value in files.items():
            path = root / name
            path.write_bytes(value)
            path.chmod(0o555 if name == "podcairn-ffmpeg" else 0o444)
        native = {
            "arch": "amd64", "decoder_sha256": component.sha(files["podcairn-ffmpeg"]),
            "source_sha256": "a" * 64, "revision": "1" * 40, "run": "123", "attempt": "1",
            "builder_fingerprint": "b" * 64, "index": "sha256:" + "c" * 64,
            "archive_sha256": "d" * 64,
        }
        runtime_source = {"revision": native["revision"], "run": native["run"], "attempt": native["attempt"],
                          "runtime_source_sha256": "f" * 64, "advisories_sha256": "9" * 64}
        evidence = {"producer": native, "runtime_source": runtime_source,
                    "sbom": {"bomFormat": "CycloneDX", "version": 1}}
        for name, value in (("qualification/native.json", native),
                            ("qualification/native-evidence.json", evidence),
                            ("sbom.json", evidence["sbom"])):
            path = root / name
            path.write_bytes(component.canonical(value) + b"\n")
            path.chmod(0o444)
        return native, evidence

    def seal(self, root, native, evidence):
        with mock.patch.object(component, "source_id", return_value={"source_sha256": native["source_sha256"], "decoder_sha256": native["decoder_sha256"]}), \
             mock.patch.object(component, "source_revision", return_value=native["revision"]), \
             mock.patch.object(component, "recipe_identity", return_value={name: "e" * 64 for name in component.RECIPE_FILES}), \
             mock.patch.object(component, "verify_runtime_source", return_value=evidence["runtime_source"]), \
             mock.patch.object(component, "verify_static_elf"):
            manifest = component.make_manifest(root, "amd64", native, evidence)
        (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
        (root / "component.json").chmod(0o444)
        return manifest

    def check(self, root, recipe_hash="e", current_revision=None):
        native = json.loads((root / "qualification/native.json").read_text())
        with mock.patch.object(component, "source_id", return_value={
                "source_sha256": native["source_sha256"],
                "decoder_sha256": native["decoder_sha256"]}), \
             mock.patch.object(component, "source_revision", return_value=current_revision or native["revision"]), \
             mock.patch.object(component, "recipe_identity", return_value={name: recipe_hash * 64 for name in component.RECIPE_FILES}), \
             mock.patch.object(component, "verify_runtime_source", return_value=json.loads((root / "qualification/native-evidence.json").read_text())["runtime_source"]), \
             mock.patch.object(component, "verify_static_elf"):
            return component.verify_package(root, "amd64")

    def test_valid_package_is_admitted_by_complete_byte_inventory(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            self.assertEqual(self.check(root), manifest)

    def test_wrong_architecture_is_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            self.seal(root, native, evidence)
            with self.assertRaisesRegex(ValueError, "identity or architecture"):
                component.verify_package(root, "arm64")

    def test_changed_recipe_pin_invalidates_admission(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            self.seal(root, native, evidence)
            with self.assertRaisesRegex(ValueError, "manifest does not match"):
                self.check(root, recipe_hash="f")

    def test_manifest_binds_component_image_build_and_readback_recipe(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            for name in ("tools/decoder/Dockerfile.component-image",
                         "tools/decoder/build-component-image.sh",
                         "tools/decoder/verify-component-image.sh"):
                self.assertIn(name, manifest["recipe"])

    def test_qualified_package_remains_verifiable_after_application_only_commit(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            self.assertEqual(self.check(root, current_revision="2" * 40), manifest)

    def test_new_package_requires_native_receipt_for_current_revision(self):
        native = {"revision": "1" * 40}
        with mock.patch.object(component, "source_revision", return_value="2" * 40):
            with self.assertRaisesRegex(ValueError, "different source revision"):
                component.require_current_source(native)

    def test_unknown_component_version_is_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            manifest["component"]["version"] = "99.0"
            (root / "component.json").chmod(0o644)
            (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
            (root / "component.json").chmod(0o444)
            with self.assertRaisesRegex(ValueError, "identity or architecture"):
                self.check(root)

    def test_missing_and_extra_files_are_rejected(self):
        for mutation in ("missing", "extra"):
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                native, evidence = self.package(root)
                self.seal(root, native, evidence)
                if mutation == "missing":
                    (root / "notices/FFmpeg.txt").unlink()
                else:
                    extra = root / "unreviewed.bin"
                    extra.write_bytes(b"extra")
                    extra.chmod(0o444)
                with self.assertRaisesRegex(ValueError, "missing, extra or changed"):
                    self.check(root)

    def test_extra_empty_directory_is_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            self.seal(root, native, evidence)
            (root / "unexpected-empty-directory").mkdir()
            with self.assertRaisesRegex(ValueError, "missing or extra directories"):
                self.check(root)

    def test_corrupt_file_and_noncanonical_manifest_are_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            self.seal(root, native, evidence)
            (root / "podcairn-ffmpeg").chmod(0o755)
            (root / "podcairn-ffmpeg").write_bytes(b"changed")
            (root / "podcairn-ffmpeg").chmod(0o555)
            with self.assertRaisesRegex(ValueError, "missing, extra or changed"):
                self.check(root)
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            self.seal(root, native, evidence)
            (root / "podcairn-ffmpeg").chmod(0o755)
            with self.assertRaisesRegex(ValueError, "file mode mismatch"):
                self.check(root)
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            self.seal(root, native, evidence)
            (root / "component.json").chmod(0o644)
            (root / "component.json").write_text(json.dumps(json.loads((root / "component.json").read_text()), indent=2))
            (root / "component.json").chmod(0o444)
            with self.assertRaisesRegex(ValueError, "not canonical"):
                self.check(root)

    def test_unknown_manifest_fields_are_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            manifest["mutable_tag"] = "latest"
            (root / "component.json").chmod(0o644)
            (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
            (root / "component.json").chmod(0o444)
            with self.assertRaisesRegex(ValueError, "unknown component manifest"):
                self.check(root)

    def test_unsafe_dot_paths_are_rejected(self):
        for name in ("../escape", ".hidden", "notices/.cache/item"):
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "unsafe component path"):
                component.safe_path(name)


if __name__ == "__main__":
    unittest.main(verbosity=2)
