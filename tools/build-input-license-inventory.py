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
FIELDS = ("pkgname", "pkgver", "arch", "license", "origin", "url", "commit")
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


def apk_metadata(path, expected_arch, expected_name, expected_version, checksum, allow_noarch=False):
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
    require(all(len(metadata.get(key, [])) == 1 for key in FIELDS[:-1])
            and len(metadata.get("commit", [])) <= 1,
            "locked APK package metadata is incomplete or ambiguous")
    commit = metadata.get("commit", [None])[0]
    require(commit is None or re.fullmatch(r"[0-9a-f]{40}", commit),
            "locked APK repository commit is invalid")
    result = {key: metadata[key][0] for key in FIELDS[:-1]}
    result["commit"] = commit
    result["identity_mismatches"] = [
        field for field, expected in (("pkgname", expected_name), ("pkgver", expected_version))
        if result[field] != expected
    ]
    if result["arch"] != expected_arch and not (result["arch"] == "noarch" and allow_noarch):
        result["identity_mismatches"].append("arch")
    if not result["origin"]:
        result["identity_mismatches"].append("origin")
    return result


def inventory(staging, root=ROOT):
    locks = read_locks(root)
    output = []
    by_origin = {}
    mismatches = []
    for arch in ARCHES:
        for name, (checksum, version) in sorted(locks[arch].items()):
            metadata = apk_metadata(staging / "apks" / arch / (name + "-" + version + ".apk"),
                                    arch, name, version, checksum,
                                    allow_noarch=all(name in locks[other] and locks[other][name][1] == version
                                                     for other in ARCHES))
            if metadata["identity_mismatches"]:
                mismatches.append({"architecture": arch, "package": name,
                                   "fields": metadata["identity_mismatches"]})
            group = by_origin.setdefault(metadata["origin"], {})
            group.setdefault("metadata", set()).add(
                (metadata["license"], metadata["url"], metadata["commit"]))
            group.setdefault("packages", set()).add(name)
            group.setdefault("arches", set()).add(arch)
            output.append({"architecture": arch, **metadata, "sha256": checksum})
    summary = [{"origin": origin,
                "metadata_variants":[{"license": license_name, "url": url, "repository_commit": commit}
                                     for license_name, url, commit in sorted(
                                         values["metadata"], key=lambda v: tuple(x or "" for x in v))],
                "packages": sorted(values["packages"]),
                "architectures": sorted(values["arches"])}
               for origin, values in sorted(by_origin.items())]
    return {"format": 1, "package_rows": output, "source_origins": summary,
            "identity_mismatches": mismatches}


def safe_summary(report):
    """Return metadata suitable for public job logs; omit upstream URL values."""
    return {
        "format": report["format"],
        "package_rows": [{
            "target_architecture": row["architecture"],
            "apk_architecture": row["arch"],
            "package": row["pkgname"],
            "version": row["pkgver"],
            "license": row["license"],
            "origin": row["origin"],
            "repository_commit": row["commit"],
        } for row in report["package_rows"]],
        "identity_mismatches": report["identity_mismatches"],
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("staging", type=Path, help="acquired build-input staging directory")
    parser.add_argument("--summary-output", type=Path,
                        help="write a value-safe package summary without source URLs")
    args = parser.parse_args()
    report = inventory(args.staging)
    print(json.dumps(report, sort_keys=True, indent=2))
    if args.summary_output:
        args.summary_output.write_text(json.dumps(safe_summary(report), sort_keys=True, indent=2) + "\n",
                                       encoding="utf-8")
    if report["identity_mismatches"]:
        details = ";".join(f"{row['architecture']}/{row['package']}:{','.join(row['fields'])}"
                           for row in report["identity_mismatches"])
        raise SystemExit("locked APK metadata identity mismatches: " + details)


if __name__ == "__main__":
    try:
        main()
    except (OSError, UnicodeError, tarfile.TarError, ValueError) as error:
        raise SystemExit(f"Build-input license inventory refused: {error}") from error
