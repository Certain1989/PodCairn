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
RECIPE = ("Dockerfile.component", "apks.lock", "lock.awk", "provision.sh", "fetch-apk.sh", "fetch-source.sh", "build.sh", "ffmpeg.patch", "sandbox.h", "sandbox-test.c", "descriptor-test.c", "native-notices.lock", "native-inputs.lock", "native-inputs.sh")
BUILDER_RECIPE = ("tools/patch-builder.sh", "tools/builder-apks.lock", "tools/builder-fingerprint.sh")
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


def native_notice_pins(source=ROOT):
    expected = {"musl-COPYRIGHT", "gcc-COPYING", "gcc-COPYING3", "gcc-COPYING.LIB",
                "gcc-COPYING3.LIB", "gcc-COPYING.RUNTIME"}
    pins = {}
    for line in regular(source / "tools/decoder/native-notices.lock").decode("ascii").splitlines():
        fields = line.split()
        require(len(fields) == 4, "invalid native notice pin")
        digest, origin, name, commit = fields
        key = origin + "-" + name
        require(key in expected and key not in pins and re.fullmatch(r"[a-f0-9]{64}", digest)
                and re.fullmatch(r"[a-f0-9]{40}", commit), "invalid native notice pin")
        pins[key] = digest
    require(set(pins) == expected, "incomplete native notice pins")
    return pins


def static_elf(data, arch):
    require(len(data) >= 64 and data[:7] == b"\x7fELF\x02\x01\x01", "not native ELF64 little endian")
    kind, machine = struct.unpack_from("<HH", data, 16)
    require(kind in (2, 3) and machine == ARCHES[arch][0], "native ELF architecture mismatch")
    off = struct.unpack_from("<Q", data, 32)[0]
    size, count = struct.unpack_from("<HH", data, 54)
    require(size == 56 and 0 < count <= 128 and off >= 64 and off + size * count <= len(data), "invalid ELF program headers")
    headers = [struct.unpack_from("<IIQQQQQQ", data, off + size * i) for i in range(count)]
    types = {header[0] for header in headers}
    require(1 in types and 3 not in types, "decoder is not a static executable (interpreter or missing load)")
    dynamic = [header for header in headers if header[0] == 2]
    if not dynamic:
        return
    # Static PIEs have a dynamic table for self-relocation, but no interpreter
    # or external dependency. Inspect that table rather than reject PT_DYNAMIC.
    require(kind == 3 and len(dynamic) == 1, "unexpected ELF dynamic segment")
    _, _, start, vaddr, _, length, memory, _ = dynamic[0]
    require(0 < length <= memory and length % 16 == 0 and length <= 65536
            and start + length <= len(data), "invalid ELF dynamic table extent")
    require(any(h[0] == 1 and h[2] <= start and start + length <= h[2] + h[5]
                and h[3] <= vaddr and vaddr + memory <= h[3] + h[6]
                and start - h[2] == vaddr - h[3] for h in headers),
            "ELF dynamic table outside load segment")
    # Standard relocation, symbol, initialization and local binding metadata.
    # Unknown tags, NEEDED, RPATH/RUNPATH, audit, filter and auxiliary entries
    # are not permitted. A static PIE must not request external shared objects.
    allowed = {2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 16, 17, 18, 19, 20,
               21, 23, 24, 25, 26, 27, 28, 30, 32, 33, 35, 36, 37,
               0x6ffffef5, 0x6ffffff9, 0x6ffffffa, 0x6ffffffb}
    entries = {}
    terminated = False
    for pos in range(start, start + length, 16):
        tag, value = struct.unpack_from("<qQ", data, pos)
        if tag == 0:
            require(value == 0, "invalid ELF dynamic terminator")
            terminated = True
            continue
        require(not terminated and tag in allowed and tag not in entries,
                f"ELF dynamic dependency, unsupported or duplicate tag ({tag:#x})")
        entries[tag] = value
    # Permit the PIE marker and immediate binding only, not loader features.
    require(terminated and entries.get(0x6ffffffb, 0) in (0x08000000, 0x08000001)
            and entries.get(30, 0) & ~0xA == 0, "invalid static PIE flags or termination")


def link_inventory(text):
    """Diagnostic-only conservative archive references, never raw linker paths."""
    loaded, referenced, startup = set(), set(), set()
    for line in text.splitlines():
        if line.startswith("LOAD "):
            name = Path(line[5:].strip()).name
            if re.fullmatch(r"[A-Za-z0-9._+-]{1,120}\.a", name):
                loaded.add(name)
            elif re.fullmatch(r"[A-Za-z0-9._+-]*crt[A-Za-z0-9._+-]{0,80}\.o", name):
                startup.add(name)
        # References in GNU ld maps include archive extraction and discarded
        # input sections. Do not equate references with retained object code.
        referenced.update(re.findall(r"(?<![A-Za-z0-9._+-])([A-Za-z0-9._+-]{1,120}\.a)\(", line))
    return {"loaded-archives": loaded, "referenced-archives": referenced, "startup-objects": startup}


def report_link_inventory(text):
    for label, names in link_inventory(text).items():
        if not names or len(names) > 64:
            print("link-" + label + ": unavailable or over diagnostic limit")
        else:
            print("link-" + label + ":", " ".join(sorted(names)))


# All externally loaded archives and startup objects, not a count of retained
# object sections. Pin the conservative set to exact files in signed APKs.
FFMPEG_ARCHIVES = {"libavcodec.a", "libavfilter.a", "libavformat.a", "libavutil.a", "libswresample.a", "libswscale.a"}
INPUT_OWNERS = {
    "musl-dev": {"libc.a", "libm.a", "libpthread.a", "libssp_nonshared.a", "crti.o", "crtn.o", "rcrt1.o"},
    "gcc": {"libatomic.a", "libgcc_eh.a"},
    "libgcc-static": {"libgcc.a", "crtbeginS.o", "crtendS.o"},
}


def native_input_rows(arch, source=ROOT):
    require(arch in ARCHES, "invalid link inventory architecture")
    native = ARCHES[arch][1]
    apk_rows = [line.split() for line in regular(source / "tools/decoder/apks.lock").decode("ascii").splitlines()]
    versions = {(target, package): version for target, _, package, version in apk_rows}
    result, seen = [], set()
    for line in regular(source / "tools/decoder/native-inputs.lock").decode("ascii").splitlines():
        fields = line.split()
        require(len(fields) == 5, "invalid native input lock row")
        target, digest, package, version, path = fields
        name = Path(path).name
        require(target in {"x86_64", "aarch64"} and re.fullmatch(r"[a-f0-9]{64}", digest)
                and name in INPUT_OWNERS.get(package, set()) and versions.get((target, package)) == version
                and re.fullmatch(r"usr/lib/(?:[A-Za-z0-9_+-]+(?:\.[A-Za-z0-9_+-]+)*/)*[A-Za-z0-9_+-]+\.(?:a|o)", path)
                and (target, name) not in seen, "invalid native input lock identity")
        seen.add((target, name))
        if target == native:
            result.append(line)
    expected = {(target, name) for target in ("x86_64", "aarch64") for names in INPUT_OWNERS.values() for name in names}
    require(seen == expected, "incomplete native input lock")
    return ("\n".join(result) + "\n").encode("ascii")


def check_native_inputs(data, linker_map, arch, source=ROOT):
    require(data == native_input_rows(arch, source), "native linker input evidence mismatch")
    names = {Path(line.split()[-1]).name for line in data.decode("ascii").splitlines()}
    text = linker_map.decode("utf-8")
    for line in text.splitlines():
        if line.startswith("LOAD "):
            require(len(line.split()) == 2 or (arch == "arm64" and line == "LOAD linker stubs"),
                    "unexpected linker LOAD record shape")
    observed = link_inventory(text)
    require(observed["loaded-archives"] == FFMPEG_ARCHIVES | {name for name in names if name.endswith(".a")}
            and observed["startup-objects"] == {name for name in names if name.endswith(".o")}
            and observed["referenced-archives"] <= observed["loaded-archives"], "native linker map differs from input lock")


def check_build_material(material, arch):
    """Validate producer-exported build semantics at both export and package use."""
    require(arch in ARCHES and type(material) is dict and
            set(material) == {"config.h", "config_components.h", "configure-summary",
                              "installed-apks", "apks.lock"},
            "incomplete native build material")
    config = material["config.h"].decode("ascii")
    for flag in ("GPL", "NONFREE", "VERSION3", "NETWORK"):
        require(re.findall(rf"^#define CONFIG_{flag} (\d+)$", config, re.M) == ["0"],
                "unexpected decoder licence or network capability")
    components = material["config_components.h"].decode("ascii")
    for kind, allowed in (("PROTOCOL", "FD"), ("MUXER", "NULL")):
        require(re.findall(rf"^#define CONFIG_([A-Z0-9_]+)_{kind} 1$", components, re.M) == [allowed],
                "unexpected decoder protocol or muxer")
    summary = material["configure-summary"].decode("utf-8")
    require("License: LGPL version 2.1 or later" in summary.splitlines(),
            "unexpected decoder licence summary")
    inventory = material["installed-apks"].decode("ascii").splitlines()
    require(len(inventory) == len(set(inventory)) and
            all(re.fullmatch(r"[a-z0-9][a-z0-9_+.-]*=[0-9][a-z0-9._+~-]*", entry)
                for entry in inventory), "invalid native package inventory")
    locked = [line.split() for line in material["apks.lock"].decode("ascii").splitlines()]
    require(all(len(row) == 4 for row in locked), "invalid native package lock")
    target = ARCHES[arch][1]
    pins = {f"{name}={version}" for platform, _, name, version in locked if platform == target}
    require(bool(pins) and pins <= set(inventory), "native build package lock mismatch")


def verify(directory, arch, source=ROOT):
    require(arch in ARCHES and directory.is_dir() and not directory.is_symlink(), "invalid native export")
    expected = {"podcairn-ffmpeg", "sandbox-test", "descriptor-test"}
    native_notices = native_notice_pins(source)
    expected |= {"notices/" + name for name in (*NOTICES, *native_notices)}
    prefix = "corresponding-source/"
    expected |= {prefix + name for name in (*SOURCE, "LICENSE", "configure-arguments", "configure-summary",
                 "binary-sha256", "config.h", "config_components.h", "ffmpeg-link.map", "elf-inventory",
                 "compiler-version", "linker-version", "config.mak", "installed-apks", "native-inputs")}
    expected |= {prefix + "tools/decoder/" + name for name in RECIPE}
    expected |= {prefix + name for name in BUILDER_RECIPE}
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
        try:
            static_elf(regular(path), arch)
        except ValueError as error:
            raise ValueError(f"{name}: {error}") from None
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
    for name, pin in native_notices.items():
        require(sha(regular(directory / "notices" / name)) == pin, "native runtime notice mismatch")
    for name in RECIPE:
        require(regular(material / "tools/decoder" / name) == regular(source / "tools/decoder" / name), "decoder recipe mismatch")
    for name in BUILDER_RECIPE:
        require(regular(material / name) == regular(source / name), "decoder builder recipe mismatch")
    require(regular(material / "LICENSE") == regular(source / "LICENSE") == regular(directory / "notices/PodCairn-MIT"), "MIT notice mismatch")
    check_build_material({name: regular(material / name) for name in
                          ("config.h", "config_components.h", "configure-summary", "installed-apks")}
                         | {"apks.lock": regular(source / "tools/decoder/apks.lock")}, arch)
    check_native_inputs(regular(material / "native-inputs"), regular(material / "ffmpeg-link.map"), arch, source)
    print(f"native {arch} decoder {digest}; signed-source pins, native ELF, build material and package inventory verified")
    return digest


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("architecture", choices=ARCHES)
    args = parser.parse_args()
    try:
        verify(args.directory, args.architecture)
        # Diagnostic availability is not native execution admission. The
        # separate redistribution gate still needs complete component evidence.
        report_link_inventory(regular(args.directory / "corresponding-source/ffmpeg-link.map").decode("utf-8", errors="replace"))
    except (OSError, ValueError, UnicodeError, struct.error) as error:
        raise SystemExit(f"native artifact verification failed: {error}") from None
