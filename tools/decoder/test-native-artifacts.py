#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic verification controls; no claim of native compilation or execution."""
import importlib.util
import io
from pathlib import Path
import struct
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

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


def fixture_link_map(arch, source=verify.ROOT):
    rows = verify.native_input_rows(arch, source)
    paths = [line.split()[-1] for line in rows.decode("ascii").splitlines()]
    return ("\n".join("LOAD " + path for path in paths + sorted(verify.FFMPEG_ARCHIVES)) + "\n").encode()


class ArmLinkMap(unittest.TestCase):
    def test_generated_stubs_are_not_external_files(self):
        rows = verify.native_input_rows('arm64')
        verify.check_native_inputs(rows, fixture_link_map('arm64') + b'LOAD linker stubs\n', 'arm64')

    def test_build_verifier_recognizes_only_arm_generated_stubs(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scripts = root / 'scripts'
            scripts.mkdir()
            script = scripts / 'native-inputs.sh'
            script.write_bytes((verify.ROOT / 'tools/decoder/native-inputs.sh').read_bytes())
            (scripts / 'apks.lock').write_bytes((verify.ROOT / 'tools/decoder/apks.lock').read_bytes())
            build = root / 'build'
            build.mkdir()
            for arch in ('amd64', 'arm64'):
                rows, loads = [], []
                for line in verify.native_input_rows(arch).decode().splitlines():
                    target, _, package, version, path = line.split()
                    file = root / path
                    file.parent.mkdir(parents=True, exist_ok=True)
                    file.write_bytes(path.encode())
                    rows.append(f'{target} {verify.sha(file.read_bytes())} {package} {version} {path}\n')
                    loads.append(f'LOAD {file}\n')
                (scripts / 'native-inputs.lock').write_text(''.join(rows))
                output = root / 'receipt'
                for record, allowed in (('', True), ('LOAD linker stubs\n', arch == 'arm64'),
                                        ('LOAD linker stubs extra\n', False)):
                    (build / 'ffmpeg-link.map').write_text(''.join(loads) + record)
                    result = subprocess.run(['sh', str(script), str(build), str(root), target, str(output)],
                                            capture_output=True, timeout=10)
                    with self.subTest(arch=arch, record=record):
                        self.assertEqual(result.returncode == 0, allowed, result.stderr.decode())
                        self.assertEqual(output.exists(), allowed)
                    output.unlink(missing_ok=True)

    def test_unexpected_record_is_still_refused(self):
        for arch, line in (('amd64', b'LOAD linker stubs\n'),
                           ('arm64', b'LOAD linker stubs extra\n'),
                           ('arm64', b'LOAD unknown input\n')):
            with self.subTest(arch=arch, line=line), self.assertRaisesRegex(ValueError, 'LOAD record shape'):
                verify.check_native_inputs(verify.native_input_rows(arch), fixture_link_map(arch) + line, arch)


class NativeExport(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.material = self.root / "corresponding-source"
        self.material.mkdir()
        (self.root / "notices").mkdir()
        (self.material / "tools/decoder").mkdir(parents=True)
        for name in ("podcairn-ffmpeg", "sandbox-test", "descriptor-test"):
            path = self.root / name
            path.write_bytes(elf(62))
            path.chmod(0o755)
        for name in verify.NOTICES[:-1]:
            (self.root / "notices" / name).write_bytes(b"synthetic notice")
        pins = verify.native_notice_pins()
        for name in pins:
            (self.root / "notices" / name).write_bytes(b"synthetic native notice")
        p = patch.object(verify, "native_notice_pins", return_value={name: verify.sha(b"synthetic native notice") for name in pins})
        p.start()
        self.addCleanup(p.stop)
        with tarfile.open(self.material / "ffmpeg-9.1.tar.xz", "w:xz") as archive:
            for name in verify.NOTICES[:-1]:
                value = b"synthetic notice"
                info = tarfile.TarInfo("ffmpeg-9.1/" + name)
                info.size = len(value)
                archive.addfile(info, io.BytesIO(value))
        for name in ("ffmpeg-9.1.tar.xz.asc", "ffmpeg-devel.asc"):
            (self.material / name).write_bytes(b"synthetic signature material")
        source_pins = {name: verify.sha((self.material / name).read_bytes()) for name in verify.SOURCE}
        p = patch.object(verify, "SOURCE", source_pins)
        p.start()
        self.addCleanup(p.stop)
        for name in verify.RECIPE:
            (self.material / "tools/decoder" / name).write_bytes((verify.ROOT / "tools/decoder" / name).read_bytes())
        for name in verify.BUILDER_RECIPE:
            (self.material / name).write_bytes((verify.ROOT / name).read_bytes())
        licence = (verify.ROOT / "LICENSE").read_bytes()
        (self.material / "LICENSE").write_bytes(licence)
        (self.root / "notices/PodCairn-MIT").write_bytes(licence)
        (self.material / "binary-sha256").write_text(verify.sha(elf(62)) + "  podcairn-ffmpeg\n")
        (self.material / "config.h").write_text("".join(f"#define CONFIG_{flag} 0\n" for flag in ("GPL", "NONFREE", "VERSION3", "NETWORK")))
        (self.material / "config_components.h").write_text("#define CONFIG_FD_PROTOCOL 1\n#define CONFIG_NULL_MUXER 1\n")
        (self.material / "configure-summary").write_text("License: LGPL version 2.1 or later\n")
        for name in ("configure-arguments", "ffmpeg-link.map", "elf-inventory", "compiler-version", "linker-version", "config.mak"):
            (self.material / name).write_text("synthetic build evidence\n")
        (self.material / "native-inputs").write_bytes(verify.native_input_rows("amd64"))
        (self.material / "ffmpeg-link.map").write_bytes(fixture_link_map("amd64"))
        rows = [line.split() for line in (verify.ROOT / "tools/decoder/apks.lock").read_text().splitlines()]
        (self.material / "installed-apks").write_text("".join(f"{name}={version}\n" for arch, _, name, version in rows if arch == "x86_64"))

    def test_valid_synthetic_export(self):
        self.assertEqual(verify.verify(self.root, "amd64"), verify.sha(elf(62)))

    def test_wrong_architecture(self):
        with self.assertRaisesRegex(ValueError, "architecture mismatch"):
            verify.verify(self.root, "arm64")

    def test_wrong_digest(self):
        (self.material / "binary-sha256").write_text("0" * 64 + "  podcairn-ffmpeg\n")
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            verify.verify(self.root, "amd64")

    def test_enabled_network(self):
        path = self.material / "config.h"
        path.write_text(path.read_text().replace("CONFIG_NETWORK 0", "CONFIG_NETWORK 1"))
        with self.assertRaisesRegex(ValueError, "network capability"):
            verify.verify(self.root, "amd64")

    def test_changed_notice(self):
        (self.root / "notices/CREDITS").write_text("wrong notice\n")
        with self.assertRaisesRegex(ValueError, "notice mismatch"):
            verify.verify(self.root, "amd64")

    def test_changed_native_notice(self):
        (self.root / "notices/musl-COPYRIGHT").write_text("wrong notice\n")
        with self.assertRaisesRegex(ValueError, "native runtime notice mismatch"):
            verify.verify(self.root, "amd64")

    def test_native_link_input_evidence_mismatch(self):
        (self.material / "native-inputs").write_bytes(verify.native_input_rows("arm64"))
        with self.assertRaisesRegex(ValueError, "linker input evidence mismatch"):
            verify.verify(self.root, "amd64")

    def test_unexpected_link_archive(self):
        with (self.material / "ffmpeg-link.map").open("ab") as output:
            output.write(b"LOAD libsynthetic.a\n")
        with self.assertRaisesRegex(ValueError, "linker map differs"):
            verify.verify(self.root, "amd64")

    def test_extra_file(self):
        (self.root / "unexpected").write_text("synthetic\n")
        with self.assertRaisesRegex(ValueError, "unexpected native export file"):
            verify.verify(self.root, "amd64")

    def test_wrong_package(self):
        path = self.material / "installed-apks"
        path.write_text("\n".join(line for line in path.read_text().splitlines() if not line.startswith("musl=")) + "\n")
        with self.assertRaisesRegex(ValueError, "package lock mismatch"):
            verify.verify(self.root, "amd64")

    def test_dynamic_binary(self):
        data = bytearray(elf(62))
        struct.pack_into("<I", data, 64, 3)
        (self.root / "descriptor-test").write_bytes(data)
        with self.assertRaisesRegex(ValueError, "not a static executable"):
            verify.verify(self.root, "amd64")

    def test_symlink(self):
        (self.root / "sandbox-test").unlink()
        (self.root / "sandbox-test").symlink_to("podcairn-ffmpeg")
        with self.assertRaisesRegex(ValueError, "symlink"):
            verify.verify(self.root, "amd64")


if __name__ == "__main__":
    unittest.main()
