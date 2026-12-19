#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Offline single-source and drift controls for shared toolchain pins."""
import importlib.util
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("toolchain_pins", HERE / "check-toolchain-pins.py")
pins = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pins)


class ToolchainPins(unittest.TestCase):
    def setUp(self):
        self.sources = pins.tracked(HERE.parent)
        self.manifest = self.sources[pins.MANIFEST]

    def bumped(self, **changes):
        data = json.loads(self.manifest)
        data.update(changes)
        return json.dumps(data)

    def test_current_tree_agrees(self):
        self.assertEqual(pins.check(self.manifest, self.sources)["go"], json.loads(self.manifest)["go"])

    def test_manifest_only_change_names_every_stale_literal(self):
        with self.assertRaisesRegex(ValueError, r"stale toolchain literals: .*Dockerfile:\d+ go=") as caught:
            pins.check(self.bumped(go="1.99.0"), self.sources)
        message = str(caught.exception)
        for path in (".github/workflows/validate.yaml", ".github/workflows/maintenance.yaml",
                     "tools/debian-inputs.json", "DEVELOPMENT.md"):
            self.assertIn(path + ":", message)
        for key, value in (("govulncheck", "v9.0.0"), ("trivy", "v9.0.0"), ("ffmpeg", "9.2"),
                           ("gcc_major", "15"), ("glibc", "2.41-12+deb13u7")):
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, "stale toolchain literals"):
                pins.check(self.bumped(**{key: value}), self.sources)

    def test_single_stray_literal_fails(self):
        for path, old, new in ((".github/workflows/maintenance.yaml", "1.27.5", "1.27.6"),
                               ("tools/decoder/fetch-source.sh", "ffmpeg-9.1.tar", "ffmpeg-9.2.tar"),
                               (".github/workflows/validate.yaml", "govulncheck@v1.10.0", "govulncheck@v1.11.0")):
            updated = dict(self.sources)
            self.assertIn(old, updated[path])
            updated[path] = updated[path].replace(old, new, 1)
            with self.subTest(path=path), self.assertRaisesRegex(ValueError, path + r":\d+"):
                pins.check(self.manifest, updated)

    def test_required_consumer_cannot_disappear(self):
        updated = dict(self.sources)
        updated["tools/release-scan-evidence.py"] = updated["tools/release-scan-evidence.py"].replace(
            'image_scanner"] == "v0.77.0"', 'image_scanner"] is not None')
        with self.assertRaisesRegex(ValueError, "missing trivy pin consumer"):
            pins.check(self.manifest, updated)

    def test_tests_and_historical_records_are_not_pins(self):
        updated = dict(self.sources, **{"tools/test-synthetic.py": "golang:1.20.0-trixie go1.20.0",
                                         "docs/releases/v0.1.0.md": "Go 1.20.0"})
        pins.check(self.manifest, updated)

    def test_invalid_manifest(self):
        for change in ({"go": "go1.27.5"}, {"trivy_sha256": {"amd64": "0" * 64}},
                       {"runners": {"native_amd64": "ubuntu-26.04", "native_arm64": "ubuntu-24.04-arm",
                                    "standard": "ubuntu-24.04"}}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                pins.load(self.bumped(**change))

    def test_update_rewrites_every_literal_from_the_manifest(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "tree"
            shutil.copytree(HERE.parent, root, ignore=shutil.ignore_patterns(".git"))
            subprocess.run(["git", "init", "-q", str(root)], check=True)
            subprocess.run(["git", "-C", str(root), "add", "-A"], check=True)
            old = root / "old-pins.json"
            old.write_text(self.manifest)
            (root / pins.MANIFEST).write_text(self.bumped(go="1.27.6", trivy="v0.78.0"))
            pins.update(old.read_text(), root)
            sources = pins.tracked(root)
            result = pins.check(sources[pins.MANIFEST], sources)
            self.assertEqual((result["go"], result["trivy"]), ("1.27.6", "v0.78.0"))
            self.assertIn("go1.27.6", (root / "Dockerfile").read_text())


if __name__ == "__main__":
    unittest.main()
