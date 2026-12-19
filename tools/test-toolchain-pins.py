#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Offline synchronized and drift controls for shared toolchain pins."""
import importlib.util
from pathlib import Path
import unittest

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("toolchain_pins", HERE / "check-toolchain-pins.py")
pins = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pins)


class ToolchainPins(unittest.TestCase):
    def setUp(self):
        self.sources = {name: (HERE.parent / name).read_text() for name in pins.FILES}

    def test_current_and_coherently_updated_pins_pass(self):
        self.assertEqual(pins.check(self.sources)["go"], "1.27.5")
        updated = dict(self.sources)
        for path in ("Dockerfile", ".github/workflows/validate.yaml", ".github/workflows/maintenance.yaml",
                     "tools/debian-inputs.json", "tools/native-go-sdk.json"):
            updated[path] = updated[path].replace("1.27.5", "1.27.6")
        self.assertEqual(pins.check(updated)["go"], "1.27.6")

    def test_missed_go_consumer_fails(self):
        for path in ("Dockerfile", ".github/workflows/maintenance.yaml", "tools/debian-inputs.json"):
            updated = dict(self.sources)
            updated[path] = updated[path].replace("1.27.5", "1.27.6", 1)
            with self.assertRaisesRegex(ValueError, "versions diverge"):
                pins.check(updated)

    def test_buildkit_consumers_and_scanner_receipts_fail_on_drift(self):
        updated = dict(self.sources)
        path = "tools/decoder/qualify-native.sh"
        updated[path] = updated[path].replace("baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c", "b" * 64)
        with self.assertRaisesRegex(ValueError, "BuildKit tag and digest"):
            pins.check(updated)
        updated = dict(self.sources)
        path = ".github/workflows/validate.yaml"
        updated[path] = updated[path].replace("govulncheck@v1.10.0", "govulncheck@v1.11.0", 1)
        with self.assertRaisesRegex(ValueError, "govulncheck and receipt"):
            pins.check(updated)
        updated = dict(self.sources)
        path = "tools/native-trivy.sh"
        updated[path] = updated[path].replace("trivy/releases/download/v0.77.0", "trivy/releases/download/v0.78.0")
        with self.assertRaisesRegex(ValueError, "Trivy and receipt"):
            pins.check(updated)


if __name__ == "__main__":
    unittest.main()
