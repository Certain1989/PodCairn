#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic integrity and admission checks for decoder component packages."""
import importlib.util
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

SPEC = importlib.util.spec_from_file_location("decoder_component", Path(__file__).with_name("component.py"))
component = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(component)


class ComponentTests(unittest.TestCase):
    def test_component_validation_errors_retain_safe_fixed_reasons(self):
        with self.assertRaisesRegex(component.ComponentValidationError,
                                    "manifest mode or type mismatch"):
            component.require(False, "manifest mode or type mismatch")
        self.assertEqual(component.safe_validation_reason(ValueError("manifest mode or type mismatch")),
                         "manifest mode or type mismatch")
        self.assertEqual(component.safe_validation_reason(ValueError("bad input /private/path")), "ValueError")

    def test_create_checks_full_producer_separately_from_component_input(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            package_input = root / "component-input"
            (package_input / "notices").mkdir(parents=True)
            producer = root / "native-producer"
            producer.mkdir()
            runtime = root / "runtime-source"
            runtime.mkdir()
            output = root / "component"
            native = {"arch": "amd64", "revision": "a" * 40, "run": "123", "attempt": "1"}
            evidence = {"runtime_source": {"revision": native["revision"], "run": "123", "attempt": "1"},
                        "sbom": {"components": []}}
            for path, data in ((package_input / "native.json", b"receipt"),
                               (package_input / "podcairn-ffmpeg", b"decoder"),
                               (package_input / "ffmpeg-source.tar.gz", b"source"),
                               (producer / "native.json", b"producer receipt"),
                               (producer / "platform.oci.tar", b"producer image"),
                               (producer / "ffmpeg-source.tar.gz", b"producer source"),
                               (runtime / "native-runtime-source.tar", b"runtime"),
                               (runtime / "native-advisories.json", b"advisories"),
                               (runtime / "native-source-record.json", b"record"),
                               (package_input / "notices/LICENSE", b"notice")):
                path.write_bytes(data)
            evidence_path = root / "evidence.json"
            evidence_path.write_bytes(b"evidence")
            native_evidence = SimpleNamespace(platform_identity=mock.Mock(return_value=evidence))

            def read_json(path, _limit=component.MAX_FILE):
                return native if Path(path).name == "native.json" else evidence

            args = SimpleNamespace(output=output, arch="amd64", native_dir=package_input,
                                   native_producer=producer, native_evidence=evidence_path,
                                   runtime_source=runtime)
            with mock.patch.object(component, "read_json", side_effect=read_json), \
                 mock.patch.object(component, "require_current_source"), \
                 mock.patch.object(component, "load_module", return_value=native_evidence), \
                 mock.patch.object(component.subprocess, "check_output", return_value="https://github.com/Certain1989/PodCairn.git"), \
                 mock.patch.object(component, "make_manifest", return_value={"files": {}}), \
                 mock.patch.object(component, "verify_package", return_value={}):
                component.create(args)

            native_evidence.platform_identity.assert_called_once_with(
                producer, evidence["runtime_source"], "amd64", native["revision"], "123", "1",
                "https://github.com/Certain1989/PodCairn", source_dir=runtime)

    def test_fixture_generator_is_a_pinned_qualification_input(self):
        self.assertIn("tools/decoder/container-fixtures.py", component.QUALIFICATION_FILES)
        self.assertIn("tools/decoder/application-image-smoke.sh", component.QUALIFICATION_FILES)
        self.assertIn("tools/decoder/test-application-image-smoke.py", component.QUALIFICATION_FILES)
        self.assertIn("tools/decoder/test-build-application.py", component.QUALIFICATION_FILES)
        self.assertIn("tools/maintenance-report.py", component.QUALIFICATION_FILES)
        for name in ("tools/builder_pins.py", "tools/race-shard.py", "tools/race-weights.tsv",
                     "tools/install-skopeo.sh", "tools/oci-transport.sh", "tools/publish-oci.sh",
                     "tools/compare-layout.py", "tools/release-sbom.py",
                     "tools/decoder/test-qualification-route.py", "tools/test-build-context.py",
                     "tools/test-release-sbom.py", "tools/test-publish-oci.py",
                     "tools/test-maintenance.py", "tools/test-race-shard.py"):
            self.assertIn(name, component.QUALIFICATION_FILES)
        before = component.qualification_identity()
        read_regular = component.read_regular

        def changed(path, limit=component.MAX_FILE):
            data = read_regular(path, limit)
            if path == component.ROOT / "tools/decoder/container-fixtures.py":
                return data + b"# changed generator\n"
            return data

        with mock.patch.object(component, "read_regular", side_effect=changed):
            after = component.qualification_identity()
        self.assertNotEqual(component.identity_digests(qualification=before),
                            component.identity_digests(qualification=after))

    def test_transitive_advisory_dependency_invalidates_policy_identity(self):
        before = component.qualification_identity()
        read_regular = component.read_regular

        def changed(path, limit=component.MAX_FILE):
            data = read_regular(path, limit)
            if path == component.ROOT / "tools/builder_pins.py":
                return data + b"# changed transitive advisory helper\n"
            return data

        with mock.patch.object(component, "read_regular", side_effect=changed):
            after = component.qualification_identity()
        self.assertNotEqual(component.identity_digests(qualification=before),
                            component.identity_digests(qualification=after))

    def package(self, root):
        (root / "qualification").mkdir()
        (root / "corresponding-source/runtime").mkdir(parents=True)
        (root / "notices").mkdir()
        verify = component.load_module("decoder_verify_artifacts", component.HERE / "verify-artifacts.py")
        files = {
            "podcairn-ffmpeg": b"synthetic executable",
            "ffmpeg-source.tar.gz": b"synthetic corresponding source",
            "corresponding-source/runtime/native-runtime-source.tar": b"synthetic runtime source",
            "corresponding-source/runtime/native-advisories.json": b"synthetic advisories",
            "corresponding-source/runtime/native-source-record.json": b"synthetic source record",
        }
        files.update({"notices/" + name: b"synthetic notice: " + name.encode()
                      for name in (*verify.NOTICES, *verify.native_notice_pins())})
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
        native_evidence = component.load_module("decoder_native_evidence", component.HERE / "native-evidence.py")
        sbom = native_evidence.sbom(native, runtime_source)
        evidence = {"producer": native, "runtime_source": runtime_source,
                    "platform": {"decoder": "sha256:" + native["decoder_sha256"],
                                 "manifest": "sha256:" + "1" * 64, "config": "sha256:" + "2" * 64},
                    "sbom": sbom,
                    "advisory_dispositions": {"state": "final", "architecture": "amd64",
                        "advisories_sha256": runtime_source["advisories_sha256"],
                        "upstream_matches": [], "reviewed_upstream_fixes": [],
                        "excluded": [], "unresolved": [],
                        "reviewed_record_sha256": component.load_module(
                            "decoder_native_security", component.HERE / "native-security.py"
                        ).FFMPEG_REVIEWED_RECORD_SHA256.copy()}}
        for name, value in (("qualification/native.json", native),
                            ("qualification/native-evidence.json", evidence),
                            ("sbom.json", sbom)):
            path = root / name
            path.write_bytes(component.canonical(value) + b"\n")
            path.chmod(0o444)
        return native, evidence

    def seal(self, root, native, evidence):
        original_loader = component.load_module
        def load_module(name, path):
            module = original_loader(name, path)
            if name == "decoder_native_evidence":
                original_check = module.check_platform_record
                module.check_platform_record = lambda record, identity, **kwargs: original_check(record, identity)
            return module
        with mock.patch.object(component, "load_module", side_effect=load_module), \
             mock.patch.object(component, "source_id", return_value={"source_sha256": native["source_sha256"], "decoder_sha256": native["decoder_sha256"]}), \
             mock.patch.object(component, "source_revision", return_value=native["revision"]), \
             mock.patch.object(component, "recipe_identity", return_value={name: "e" * 64 for name in component.RECIPE_FILES}), \
             mock.patch.object(component, "qualification_identity", return_value={name: "f" * 64 for name in component.QUALIFICATION_FILES}), \
             mock.patch.object(component, "verify_runtime_source", return_value=evidence["runtime_source"]), \
             mock.patch.object(component, "verify_notices"), \
             mock.patch.object(component, "verify_static_elf"):
            manifest = component.make_manifest(root, "amd64", native, evidence)
        (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
        (root / "component.json").chmod(0o444)
        return manifest

    def check(self, root, recipe_hash="e", current_revision=None):
        native = json.loads((root / "qualification/native.json").read_text())
        original_loader = component.load_module
        def load_module(name, path):
            module = original_loader(name, path)
            if name == "decoder_native_evidence":
                original_check = module.check_platform_record
                module.check_platform_record = lambda record, identity, **kwargs: original_check(record, identity)
            return module
        with mock.patch.object(component, "load_module", side_effect=load_module), \
             mock.patch.object(component, "source_id", return_value={
                "source_sha256": native["source_sha256"],
                "decoder_sha256": native["decoder_sha256"]}), \
             mock.patch.object(component, "source_revision", return_value=current_revision or native["revision"]), \
             mock.patch.object(component, "recipe_identity", return_value={name: recipe_hash * 64 for name in component.RECIPE_FILES}), \
             mock.patch.object(component, "qualification_identity", return_value={name: "f" * 64 for name in component.QUALIFICATION_FILES}), \
             mock.patch.object(component, "verify_runtime_source", return_value=json.loads((root / "qualification/native-evidence.json").read_text())["runtime_source"]), \
             mock.patch.object(component, "verify_notices"), \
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

    def test_manifest_binds_native_qualification_policy_and_tests(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            for name in (".github/workflows/validate.yaml", "tools/decoder/test-native-security.py",
                         "tools/test-build-context.py", "tools/maintenance-report.py",
                         "tools/builder_pins.py", "tools/race-shard.py", "tools/race-weights.tsv",
                         "tools/test-race-shard.py", "tools/install-skopeo.sh", "tools/oci-transport.sh",
                         "tools/publish-oci.sh", "tools/compare-layout.py", "tools/release-sbom.py",
                         "tools/decoder/test-native-evidence.py", "tools/test-release-sbom.py",
                         "tools/test-publish-oci.py", "tools/decoder/descriptor-test.c",
                         "tools/dependency-probe/probe_test.go"):
                self.assertIn(name, manifest["qualification_policy"])

    def test_media_fixtures_are_part_of_qualification_identity(self):
        identity = component.qualification_identity()
        self.assertIn("pkg/podcairn/testdata/media/aac.m4a", identity)
        self.assertIn("pkg/podcairn/testdata/episode.mp3", identity)

    def test_changed_qualification_policy_invalidates_admission(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            self.seal(root, native, evidence)
            original_loader = component.load_module
            def load_module(name, path):
                module = original_loader(name, path)
                if name == "decoder_native_evidence":
                    original_check = module.check_platform_record
                    module.check_platform_record = lambda record, identity, **kwargs: original_check(record, identity)
                return module
            with mock.patch.object(component, "load_module", side_effect=load_module), \
                 mock.patch.object(component, "source_id", return_value={"source_sha256": native["source_sha256"], "decoder_sha256": native["decoder_sha256"]}), \
                 mock.patch.object(component, "source_revision", return_value=native["revision"]), \
                 mock.patch.object(component, "recipe_identity", return_value={name: "e" * 64 for name in component.RECIPE_FILES}), \
                 mock.patch.object(component, "qualification_identity", return_value={name: "0" * 64 for name in component.QUALIFICATION_FILES}), \
                 mock.patch.object(component, "verify_runtime_source", return_value=evidence["runtime_source"]), \
                 mock.patch.object(component, "verify_notices"), \
                 mock.patch.object(component, "verify_static_elf"):
                with self.assertRaisesRegex(ValueError, "manifest does not match"):
                    component.verify_package(root, "amd64")

    def test_self_consistent_sbom_with_fabricated_contents_is_rejected(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            false_sbom = {"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
                          "metadata": {"component": {"name": "invented"}}, "components": [], "dependencies": []}
            path = root / "sbom.json"
            path.chmod(0o644)
            path.write_bytes(component.canonical(false_sbom) + b"\n")
            path.chmod(0o444)
            manifest["files"] = component.files(root)
            (root / "component.json").chmod(0o644)
            (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
            (root / "component.json").chmod(0o444)
            with self.assertRaisesRegex(ValueError, "SBOM semantics"):
                self.check(root)

    def test_strict_handoff_and_platform_receipt_validation_is_reused(self):
        for field, value, message in (("index", "sha256:bad", "invalid producer index"),
                                      ("builder_fingerprint", "bad", "invalid producer digest")):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                native, evidence = self.package(root)
                native[field] = value
                evidence["producer"] = native
                evidence["sbom"] = component.load_module(
                    "decoder_native_evidence", component.HERE / "native-evidence.py").sbom(
                        native, evidence["runtime_source"])
                with mock.patch.object(component, "source_id", return_value={"source_sha256": native["source_sha256"], "decoder_sha256": native["decoder_sha256"]}), \
                     mock.patch.object(component, "verify_static_elf"), \
                     mock.patch.object(component, "verify_runtime_source", return_value=evidence["runtime_source"]), \
                     mock.patch.object(component, "verify_notices"):
                    with self.assertRaisesRegex(ValueError, message):
                        component.make_manifest(root, "amd64", native, evidence)
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            evidence["platform"]["config"] = "sha256:bad"
            with mock.patch.object(component, "source_id", return_value={"source_sha256": native["source_sha256"], "decoder_sha256": native["decoder_sha256"]}), \
                 mock.patch.object(component, "verify_static_elf"), \
                 mock.patch.object(component, "verify_runtime_source", return_value=evidence["runtime_source"]), \
                 mock.patch.object(component, "verify_notices"):
                with self.assertRaisesRegex(ValueError, "platform digest is malformed"):
                    component.make_manifest(root, "amd64", native, evidence)

    def test_native_evidence_must_bind_platform_to_producer_decoder(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            native, evidence = self.package(root)
            manifest = self.seal(root, native, evidence)
            evidence_path = root / "qualification/native-evidence.json"
            evidence["platform"]["decoder"] = "sha256:" + "0" * 64
            evidence_path.chmod(0o644)
            evidence_path.write_bytes(component.canonical(evidence) + b"\n")
            evidence_path.chmod(0o444)
            manifest["files"] = component.files(root)
            (root / "component.json").chmod(0o644)
            (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
            (root / "component.json").chmod(0o444)
            with self.assertRaisesRegex(ValueError, "does not bind to producer bytes"):
                self.check(root)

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

    def test_missing_and_self_consistently_declared_extra_files_are_rejected(self):
        for mutation in ("missing", "extra"):
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                native, evidence = self.package(root)
                self.seal(root, native, evidence)
                if mutation == "missing":
                    (root / "notices/CREDITS").unlink()
                else:
                    extra = root / "notices/Unreviewed.txt"
                    extra.write_bytes(b"extra")
                    extra.chmod(0o444)
                    manifest = json.loads((root / "component.json").read_text())
                    manifest["files"] = component.files(root)
                    (root / "component.json").chmod(0o644)
                    (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
                    (root / "component.json").chmod(0o444)
                with self.assertRaisesRegex(ValueError, "permitted inventory|missing, extra or changed"):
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
            (root / "component.json").chmod(0o644)
            with self.assertRaisesRegex(ValueError, "component manifest mode or type mismatch"):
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

    def test_numeric_manifest_equivalents_are_rejected_by_type_or_canonical_bytes(self):
        for mutation in ("schema_version", "file_size"):
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                native, evidence = self.package(root)
                manifest = self.seal(root, native, evidence)
                if mutation == "schema_version":
                    manifest["schema_version"] = 2.0
                else:
                    row = next(iter(manifest["files"].values()))
                    row["size"] = float(row["size"])
                (root / "component.json").chmod(0o644)
                (root / "component.json").write_bytes(component.canonical(manifest) + b"\n")
                (root / "component.json").chmod(0o444)
                with self.assertRaises(ValueError):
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
