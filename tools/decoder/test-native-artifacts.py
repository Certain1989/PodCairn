#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic static ELF and link inventory controls; no native compilation or execution."""
import importlib.util
import io
from pathlib import Path
import struct
import unittest

spec = importlib.util.spec_from_file_location("verify_artifacts", Path(__file__).with_name("verify-artifacts.py"))
verify = importlib.util.module_from_spec(spec)
spec.loader.exec_module(verify)


def elf(machine):
    data = bytearray(120)
    data[:7] = b"\x7fELF\x02\x01\x01"
    struct.pack_into("<HH", data, 16, 2, machine)
    struct.pack_into("<Q", data, 32, 64)
    struct.pack_into("<HH", data, 54, 56, 1)
    struct.pack_into("<I", data, 64, 1)
    return bytes(data)


def pie(machine, entries=((0x6ffffffb, 0x08000000), (0, 0))):
    data = bytearray(176 + 16 * len(entries))
    data[:7] = b"\x7fELF\x02\x01\x01"
    struct.pack_into("<HH", data, 16, 3, machine)
    struct.pack_into("<Q", data, 32, 64)
    struct.pack_into("<HH", data, 54, 56, 2)
    struct.pack_into("<IIQQQQQQ", data, 64, 1, 6, 0, 0, 0, len(data), len(data), 4096)
    struct.pack_into("<IIQQQQQQ", data, 120, 2, 6, 176, 176, 176,
                     16 * len(entries), 16 * len(entries), 8)
    for i, (tag, value) in enumerate(entries):
        struct.pack_into("<qQ", data, 176 + i * 16, tag, value)
    return bytes(data)


class StaticExecutable(unittest.TestCase):
    def test_static_pie_both_architectures(self):
        for arch, machine in (("amd64", 62), ("arm64", 183)):
            verify.static_elf(pie(machine), arch)

    def test_dynamic_dependencies_and_loader_features_refused(self):
        for tag in (1, 15, 29, 0x6ffffefc, 0x6ffffefb, 0x7ffffffd, 0x7fffffff):
            with self.subTest(tag=tag), self.assertRaisesRegex(ValueError, "dynamic dependency"):
                verify.static_elf(pie(62, ((tag, 1), (0x6ffffffb, 0x08000000), (0, 0))), "amd64")

    def test_missing_terminator_or_pie_flag(self):
        for entries in (((0x6ffffffb, 0x08000000),), ((0, 0),), ((0x6ffffffb, 1), (0, 0))):
            with self.subTest(entries=entries), self.assertRaises(ValueError):
                verify.static_elf(pie(62, entries), "amd64")

    def test_unmapped_or_truncated_dynamic_segment(self):
        data = bytearray(pie(62))
        struct.pack_into("<Q", data, 120 + 16, 4096)
        with self.assertRaisesRegex(ValueError, "outside load segment"):
            verify.static_elf(data, "amd64")
        with self.assertRaisesRegex(ValueError, "table extent"):
            verify.static_elf(pie(62)[:-1], "amd64")

    def test_entries_after_terminator_refused(self):
        with self.assertRaisesRegex(ValueError, "dynamic dependency"):
            verify.static_elf(pie(62, ((0, 0), (0x6ffffffb, 0x08000000))), "amd64")


class LinkInventory(unittest.TestCase):
    def test_many_objects_do_not_hide_runtime_archives(self):
        lines = [f"LOAD fftools/synthetic-{i}.o" for i in range(500)]
        lines += ["LOAD /synthetic/path/libc.a", "LOAD /synthetic/path/crtbeginS.o",
                  " /synthetic/path/libgcc.a(synthetic.o)"]
        self.assertEqual(verify.link_inventory("\n".join(lines)), {
            "loaded-archives": {"libc.a"}, "referenced-archives": {"libgcc.a"},
            "startup-objects": {"crtbeginS.o"}})

    def test_unavailable_inventory_does_not_fail_runtime_gate(self):
        import contextlib
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            verify.report_link_inventory("\n".join(f"LOAD libsynthetic{i}.a" for i in range(100)))
        self.assertNotIn("libsynthetic", out.getvalue())
        self.assertEqual(out.getvalue().count("unavailable or over diagnostic limit"), 3)


if __name__ == "__main__":
    unittest.main()
