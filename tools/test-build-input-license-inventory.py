"""Synthetic tests for lock-bound APK license metadata extraction."""
import hashlib
import importlib.util
import io
import tarfile
import tempfile
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location(
    "license_inventory", Path(__file__).with_name("build-input-license-inventory.py"))
inventory_tool = importlib.util.module_from_spec(spec)
spec.loader.exec_module(inventory_tool)


def apk(name, version, arch, origin="zlib", license_name="Zlib", url="https://example.invalid/src"):
    pkginfo = "\n".join((f"pkgname = {name}", f"pkgver = {version}", f"arch = {arch}",
                          f"license = {license_name}", f"origin = {origin}", f"url = {url}", ""))
    output = io.BytesIO()
    with tarfile.open(fileobj=output, mode="w:gz") as archive:
        data = pkginfo.encode()
        member = tarfile.TarInfo(".PKGINFO")
        member.size = len(data)
        archive.addfile(member, io.BytesIO(data))
    return output.getvalue()


class LicenseInventory(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        (self.root / "tools").mkdir()
        self.staging = self.root / "staging"
        for arch in inventory_tool.ARCHES:
            (self.staging / "apks" / arch).mkdir(parents=True)
        records = []
        for arch in inventory_tool.ARCHES:
            data = apk("zlib", "1.4-r0", arch)
            checksum = hashlib.sha256(data).hexdigest()
            (self.staging / "apks" / arch / "zlib-1.4-r0.apk").write_bytes(data)
            records.append(f"{arch} {checksum} zlib 1.4-r0")
        for lock in inventory_tool.LOCKS:
            path = self.root / lock
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("\n".join(records) + "\n")

    def test_inventory_binds_license_to_both_locked_archives(self):
        result = inventory_tool.inventory(self.staging, self.root)
        self.assertEqual(len(result["package_rows"]), 2)
        self.assertEqual(result["source_origins"], [{
            "origin": "zlib", "license": "Zlib", "url": "https://example.invalid/src",
            "packages": ["zlib"], "architectures": ["aarch64", "x86_64"],
        }])

    def test_wrong_digest_is_refused(self):
        path = self.staging / "apks" / "x86_64" / "zlib-1.4-r0.apk"
        path.write_bytes(path.read_bytes() + b"tamper")
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            inventory_tool.inventory(self.staging, self.root)

    def test_wrong_package_identity_is_refused(self):
        path = self.staging / "apks" / "aarch64" / "zlib-1.4-r0.apk"
        path.write_bytes(apk("other", "1.4-r0", "aarch64"))
        checksum = hashlib.sha256(path.read_bytes()).hexdigest()
        for lock in inventory_tool.LOCKS:
            content = (self.root / lock).read_text().replace(
                next(line for line in (self.root / lock).read_text().splitlines() if line.startswith("aarch64 ")),
                f"aarch64 {checksum} zlib 1.4-r0")
            (self.root / lock).write_text(content)
        with self.assertRaisesRegex(ValueError, "does not match"):
            inventory_tool.inventory(self.staging, self.root)


if __name__ == "__main__":
    unittest.main()
