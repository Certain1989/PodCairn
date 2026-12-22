#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Fail-closed browser family discovery controls."""
import importlib.util
from pathlib import Path
import unittest

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("browser_inventory", HERE / "browser-test-inventory.py")
inventory = importlib.util.module_from_spec(spec)
spec.loader.exec_module(inventory)


class BrowserInventory(unittest.TestCase):
    def setUp(self):
        self.output = "\n".join(inventory.FAMILIES) + "\n"

    def test_complete_known_families_are_classified_with_bounds(self):
        rows = inventory.inventory(self.output)
        self.assertEqual({name for name, _ in rows}, set(inventory.FAMILIES))
        self.assertTrue(all(0 < seconds <= 200 for _, seconds in rows))

    def test_new_family_fails_until_classified(self):
        with self.assertRaisesRegex(ValueError, "unclassified"):
            inventory.inventory(self.output + "TestRealBrowserNewFeature\n")

    def test_missing_renamed_or_empty_inventory_fails(self):
        with self.assertRaisesRegex(ValueError, "missing"):
            inventory.inventory(self.output.replace("TestRealBrowserDirectory\n", ""))
        with self.assertRaisesRegex(ValueError, "empty"):
            inventory.inventory("")

    def test_duplicate_and_invalid_rows_fail(self):
        with self.assertRaisesRegex(ValueError, "duplicated"):
            inventory.inventory(self.output + "TestRealBrowserForms\n")
        with self.assertRaisesRegex(ValueError, "invalid"):
            inventory.inventory(self.output + "TestRealBrowser bad name\n")


if __name__ == "__main__":
    unittest.main()
