#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic admitted-pin application OCI handoff tests; no image engine needed."""
import importlib.util
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


handoff = load("application_handoff", HERE / "application-handoff.py")
fixtures = load("oci_fixtures", HERE.parent / "test-inspect-oci.py")


class ApplicationHandoffTests(unittest.TestCase):
    def test_application_identity_uses_bounded_ascii_native_forms(self):
        handoff.identity("a" * 40, "123", "1")
        for run, attempt in (("١", "1"), ("9" * 21, "1"), ("1", "9" * 10), ("0", "1")):
            with self.subTest(run=run, attempt=attempt), self.assertRaises(ValueError):
                handoff.identity("a" * 40, run, attempt)

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        (self.root / "LICENSE").write_text("synthetic licence")
        (self.root / "THIRD_PARTY_NOTICES.md").write_text("synthetic notice")
        (self.root / "pkg/podcairn").mkdir(parents=True)
        (self.root / "pkg/podcairn/VERSION").write_text("1.2.3\n")
        self.base_oci = handoff.oci
        handoff.oci = fixtures.oci
        handoff.oci.NOTICE_HASHES = fixtures.oci.NOTICE_HASHES
        handoff.oci.PASSWD = fixtures.oci.PASSWD
        handoff.oci.CA = fixtures.oci.CA
        self.addCleanup(setattr, handoff, "oci", self.base_oci)
        self.lock = self.root / "components.lock.json"
        pins = {}
        for arch, letter in (("amd64", "a"), ("arm64", "b")):
            component_ref = f"ghcr.io/certain1989/decoder-components@sha256:{letter * 64}"
            pins[arch] = component_ref
        value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 2,
                 "repository": "ghcr.io/certain1989/decoder-components",
                 "components": {arch: {"digest": "sha256:" + ("a" if arch == "amd64" else "b") * 64,
                                        "manifest_sha256": "c" * 64, "recipe_sha256": "d" * 64,
                                        "qualification_policy_sha256": "e" * 64} for arch in ("amd64", "arm64")}}
        consumer = load("consumer", HERE / "component-consumer.py")
        self.lock.write_bytes(consumer.canonical(value) + b"\n")
        self.refs = pins

    def archive_for(self, arch, path):
        return fixtures.archive(path, self.root, platforms=(arch,), decoder_component=self.refs[arch])

    def test_merge_accepts_same_attempt_and_admitted_component_for_each_arch(self):
        origins = "https://github.com/example/PodCairn"
        directories = self.root / "inputs"
        directories.mkdir()
        components = self.root / "components"
        components.mkdir()
        manifest_hashes = {}
        decoder_hashes = {}
        manifests = {}
        consumer = load("consumer", HERE / "component-consumer.py")
        for arch in handoff.ARCHES:
            output = self.root / f"{arch}.oci.tar"
            self.archive_for(arch, output)
            stage = directories / arch
            stage.mkdir()
            handoff.record(output, stage, arch, fixtures.REV, "123", "1", origins,
                           "e" * 64, self.root, self.lock)
            decoder_hashes[arch] = json.loads((stage / "application.json").read_text())["decoder_sha256"][7:]
            package = components / arch
            package.mkdir()
            producer = {"arch": arch, "revision": "2" * 40, "run": "456", "attempt": "2",
                        "index": "sha256:" + "7" * 64, "archive_sha256": "8" * 64,
                        "decoder_sha256": decoder_hashes[arch], "builder_fingerprint": "9" * 64,
                        "source_sha256": "a" * 64}
            component_manifest = {"component": {"architecture": arch},
                                  "executable": {"sha256": decoder_hashes[arch]},
                                  "qualification": {key: producer[key] for key in
                                                    ("revision", "run", "attempt", "builder_fingerprint", "index")}}
            manifest_raw = json.dumps(component_manifest, ensure_ascii=True, separators=(",", ":"), sort_keys=True).encode() + b"\n"
            (package / "component.json").write_bytes(manifest_raw)
            (package / "qualification").mkdir()
            (package / "qualification/native-evidence.json").write_bytes(
                consumer.canonical({"producer": producer}) + b"\n")
            manifests[arch] = component_manifest
            manifest_hashes[arch] = hashlib.sha256(manifest_raw).hexdigest()
        lock_data = json.loads(self.lock.read_text())
        for arch in handoff.ARCHES:
            lock_data["components"][arch]["manifest_sha256"] = manifest_hashes[arch]
        self.lock.write_bytes(consumer.canonical(lock_data) + b"\n")
        merged = self.root / "merged.oci.tar"
        with patch.object(handoff, "verify_component_package",
                          side_effect=lambda _package, arch: manifests[arch]):
            index, fingerprints = handoff.merge(directories, merged, fixtures.REV, "123", "1", origins,
                                                self.root, self.lock, components)
        self.assertTrue(merged.is_file())
        self.assertRegex(index, r"^sha256:[a-f0-9]{64}$")
        self.assertEqual(fingerprints, {"amd64": "e" * 64, "arm64": "e" * 64})
        archive_hash = hashlib.sha256(merged.read_bytes()).hexdigest()
        for arch in handoff.ARCHES:
            receipt = self.root / f"{arch}-application-evidence.json"
            with patch.object(handoff, "verify_component_package",
                              side_effect=lambda _package, package_arch: manifests[package_arch]):
                handoff.evidence(merged, components, arch, fixtures.REV, "123", "1", origins,
                                 index, archive_hash, fingerprints[arch], receipt, self.root, self.lock)
            wrapper = json.loads(receipt.read_text())
            self.assertEqual(wrapper["schema"], "org.podcairn.application-component-evidence")
            self.assertEqual(wrapper["application"]["archive_sha256"], archive_hash)
            self.assertEqual(wrapper["component"]["manifest_sha256"], manifest_hashes[arch])

    def test_attempt_mismatch_is_rejected(self):
        self.assertRaises(ValueError, handoff.identity, fixtures.REV, "123", "0")


if __name__ == "__main__":
    unittest.main(verbosity=2)
