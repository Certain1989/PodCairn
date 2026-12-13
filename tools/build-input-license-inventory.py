#!/usr/bin/env python3
"""Read exact locked APK metadata for build-input licensing review."""
import argparse
import hashlib
import json
import re
import tarfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
ARCHES = ("x86_64", "aarch64")
LOCKS = ("tools/builder-apks.lock", "tools/decoder/apks.lock")
FIELDS = ("pkgname", "pkgver", "arch", "license", "origin", "url")
VALUE = re.compile(r"[\x20-\x7e]{1,2048}\Z")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def read_locks(root=ROOT):
    packages = {arch: {} for arch in ARCHES}
    for relative in LOCKS:
        for line in (root / relative).read_text().splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            arch, checksum, name, version = line.split()
            require(arch in packages and re.fullmatch(r"[0-9a-f]{64}", checksum) is not None,
                    "invalid build-input APK lock row")
            previous = packages[arch].get(name)
            require(previous is None or previous == (checksum, version),
                    "conflicting build-input APK lock rows")
            packages[arch][name] = (checksum, version)
    return packages


def apk_metadata(path, expected_arch, expected_name, expected_version, checksum):
    require(path.is_file() and not path.is_symlink(),
            f"locked APK is missing or not a regular file: {expected_arch}/{expected_name}-{expected_version}")
    hasher = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            hasher.update(block)
    require(hasher.hexdigest() == checksum, "locked APK digest mismatch")
    with tarfile.open(path, "r:gz") as archive:
        members = [member for member in archive.getmembers() if member.name == ".PKGINFO"]
        require(len(members) == 1 and members[0].isfile() and members[0].size <= 1024 * 1024,
                "locked APK has no unique bounded package metadata")
        raw = archive.extractfile(members[0]).read()
    metadata = {}
    for line in raw.decode("utf-8", "strict").splitlines():
        if " = " not in line:
            continue
        key, value = line.split(" = ", 1)
        if key in FIELDS:
            require(VALUE.fullmatch(value) is not None, "invalid locked APK metadata value")
            metadata.setdefault(key, []).append(value)
    require(all(len(metadata.get(key, [])) == 1 for key in FIELDS),
            "locked APK package metadata is incomplete or ambiguous")
    result = {key: metadata[key][0] for key in FIELDS}
    require(result["pkgname"] == expected_name and result["pkgver"] == expected_version
            and result["arch"] == expected_arch and result["origin"],
            "locked APK metadata does not match its lock row")
    return result


def inventory(staging, root=ROOT):
    locks = read_locks(root)
    output = []
    by_origin = {}
    for arch in ARCHES:
        for name, (checksum, version) in sorted(locks[arch].items()):
            metadata = apk_metadata(staging / "apks" / arch / (name + "-" + version + ".apk"),
                                    arch, name, version, checksum)
            group = by_origin.setdefault(metadata["origin"], {})
            legal = (metadata["license"], metadata["url"])
            require(not group or group["metadata"] == legal,
                    "architecture or split-package license metadata differs for one origin")
            group["metadata"] = legal
            group.setdefault("packages", set()).add(name)
            group.setdefault("arches", set()).add(arch)
            output.append({"architecture": arch, **metadata, "sha256": checksum})
    summary = [{"origin": origin, "license": values["metadata"][0],
                "url": values["metadata"][1], "packages": sorted(values["packages"]),
                "architectures": sorted(values["arches"])}
               for origin, values in sorted(by_origin.items())]
    return {"format": 1, "package_rows": output, "source_origins": summary}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("staging", type=Path, help="acquired build-input staging directory")
    args = parser.parse_args()
    print(json.dumps(inventory(args.staging), sort_keys=True, indent=2))


if __name__ == "__main__":
    try:
        main()
    except (OSError, UnicodeError, tarfile.TarError, ValueError) as error:
        raise SystemExit(f"Build-input license inventory refused: {error}") from error
