#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Check a native decoder export before local execution; not a licence or scan receipt."""
import argparse
import hashlib
import re
import stat
import struct
import tarfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
MAX_FILE = 64 * 1024 * 1024
ARCHES = {"amd64": (62, "x86_64"), "arm64": (183, "aarch64")}
SOURCE = {
    "ffmpeg-9.1.tar.xz": "1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433",
    "ffmpeg-9.1.tar.xz.asc": "8c0bf6017492434e11766c6cc841b30e4a6b31e896eaf813de0acd05757fd50e",
    "ffmpeg-devel.asc": "397b3becedcd5a98769967ff1ff8501ddc89f8368b8f766e4701377d7dbaabe5",
}
RECIPE = ("apks.lock", "lock.awk", "provision.sh", "fetch-source.sh", "build.sh", "ffmpeg.patch", "sandbox.h")
NOTICES = ("COPYING.LGPLv2.1", "COPYING.LGPLv3", "LICENSE.md", "CREDITS", "PodCairn-MIT")


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def regular(path):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and 0 < info.st_size <= MAX_FILE,
            "missing, linked or oversized native artifact")
    return path.read_bytes()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def static_elf(data, arch):
    require(len(data) >= 64 and data[:7] == b"\x7fELF\x02\x01\x01", "not native ELF64 little endian")
    kind, machine = struct.unpack_from("<HH", data, 16)
    require(kind in (2, 3) and machine == ARCHES[arch][0], "native ELF architecture mismatch")
    off = struct.unpack_from("<Q", data, 32)[0]
    size, count = struct.unpack_from("<HH", data, 54)
    require(size == 56 and 0 < count <= 128 and off >= 64 and off + size * count <= len(data), "invalid ELF program headers")
    types = {struct.unpack_from("<I", data, off + size * i)[0] for i in range(count)}
    require(1 in types and 2 not in types and 3 not in types, "decoder is not a static executable")


def verify(directory, arch, source=ROOT):
    require(arch in ARCHES and directory.is_dir() and not directory.is_symlink(), "invalid native export")
    expected = {"podcairn-ffmpeg", "sandbox-test", "descriptor-test"}
    expected |= {"notices/" + name for name in NOTICES}
    prefix = "corresponding-source/"
    expected |= {prefix + name for name in (*SOURCE, "LICENSE", "configure-arguments", "configure-summary",
                 "binary-sha256", "config.h", "config_components.h", "ffmpeg-link.map", "elf-inventory",
                 "compiler-version", "linker-version", "config.mak", "installed-apks")}
    expected |= {prefix + "tools/decoder/" + name for name in RECIPE}
    dirs = {str(parent) for name in expected for parent in Path(name).parents if str(parent) != "."}
    actual = set()
    for path in directory.rglob("*"):
        name = path.relative_to(directory).as_posix()
        require(not path.is_symlink(), "symlink in native export")
        if path.is_dir():
            require(name in dirs, "unexpected native export directory")
        else:
            require(name in expected, "unexpected native export file")
            actual.add(name)
    require(actual == expected, "incomplete native export")
    for name in expected:
        regular(directory / name)
    material = directory / prefix
    binary = regular(directory / "podcairn-ffmpeg")
    for name in ("podcairn-ffmpeg", "sandbox-test", "descriptor-test"):
        path = directory / name
        require(path.stat().st_mode & 0o111 != 0 and path.stat().st_mode & 0o022 == 0, "unsafe native executable mode")
        static_elf(regular(path), arch)
    digest = sha(binary)
    require(regular(material / "binary-sha256") == (digest + "  podcairn-ffmpeg\n").encode(), "decoder digest mismatch")
    for name, pin in SOURCE.items():
        require(sha(regular(material / name)) == pin, "signed upstream material hash mismatch")
    # Notices must match the verified upstream archive, not merely exist.
    with tarfile.open(material / "ffmpeg-9.1.tar.xz", "r:xz") as archive:
        for name in NOTICES[:-1]:
            member = archive.getmember("ffmpeg-9.1/" + name)
            require(member.isfile() and 0 < member.size <= MAX_FILE, "invalid upstream notice")
            require(archive.extractfile(member).read() == regular(directory / "notices" / name), "upstream notice mismatch")
    for name in RECIPE:
        require(regular(material / "tools/decoder" / name) == regular(source / "tools/decoder" / name), "decoder recipe mismatch")
    require(regular(material / "LICENSE") == regular(source / "LICENSE") == regular(directory / "notices/PodCairn-MIT"), "MIT notice mismatch")
    config = regular(material / "config.h").decode("ascii")
    for flag in ("GPL", "NONFREE", "VERSION3", "NETWORK"):
        require(re.findall(rf"^#define CONFIG_{flag} (\d+)$", config, re.M) == ["0"], "unexpected decoder licence or network capability")
    components = regular(material / "config_components.h").decode("ascii")
    for kind, allowed in (("PROTOCOL", "FD"), ("MUXER", "NULL")):
        require(re.findall(rf"^#define CONFIG_([A-Z0-9_]+)_{kind} 1$", components, re.M) == [allowed], "unexpected decoder protocol or muxer")
    summary = regular(material / "configure-summary").decode("utf-8")
    require("License: LGPL version 2.1 or later" in summary.splitlines(), "unexpected decoder licence summary")
    inventory = regular(material / "installed-apks").decode("ascii").splitlines()
    require(len(inventory) == len(set(inventory)) and all(re.fullmatch(r"[a-z0-9][a-z0-9_+.-]*=[0-9][a-z0-9._+~-]*", entry) for entry in inventory), "invalid native package inventory")
    locked = [line.split() for line in regular(source / "tools/decoder/apks.lock").decode("ascii").splitlines()]
    pins = {f"{name}={version}" for target, _, name, version in locked if target == ARCHES[arch][1]}
    require(bool(pins) and pins <= set(inventory), "native build package lock mismatch")
    print(f"native {arch} decoder {digest}; signed-source pins, native ELF, build material and package inventory verified")
    return digest


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("architecture", choices=ARCHES)
    args = parser.parse_args()
    try:
        verify(args.directory, args.architecture)
    except (OSError, ValueError, UnicodeError, struct.error) as error:
        raise SystemExit(f"native artifact verification failed: {error}") from None
