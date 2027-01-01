"""Bind fresh Trivy DB schema 2 bytes to the two successful image scans."""
import datetime as dt
import hashlib
import json
import os
import stat
from pathlib import Path
import re
import sys

# Trivy's two published default locations, in the order in which they are tried.
SOURCES = ("mirror.gcr.io/aquasec/trivy-db:2", "ghcr.io/aquasecurity/trivy-db:2")
KEYS = {"source", "sha256", "metadata_sha256", "updated", "next_update", "downloaded"}
REPORT_KEYS = {"runtime_report_sha256"}
# The database of 2026-12-31. Its publisher produced no successor when it was due:
# https://github.com/aquasecurity/trivy-db/issues/731
# Only these exact bytes may be overdue, and only within the seven-day age policy.
LAST_PUBLISHED = "8fc6aee6ac06632189d18e6b1a30ded7aec23b5baca0c7223c8a9976ed11a135"


def require(ok, message):
    if not ok:
        raise ValueError(message)


def timestamp(value):
    require(isinstance(value, str) and re.fullmatch(
        r"20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z", value),
        "invalid Trivy timestamp")
    return dt.datetime.fromisoformat(value)


def load(path):
    def unique(items):
        result = {}
        for key, value in items:
            require(key not in result, "duplicate Trivy metadata field")
            result[key] = value
        return result
    require(not path.is_symlink() and path.is_file() and 0 < path.stat().st_size <= 16384,
            "invalid Trivy metadata file")
    return json.loads(path.read_bytes(), object_pairs_hook=unique)


def digest(path, cap=None):
    # The scanner has already downloaded its database to the runner disk.
    # Stream its bytes without imposing an unrelated database size ceiling.
    # JSON evidence retains explicit size bounds.
    def identity(info):
        return (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns)

    before = path.lstat()
    require(stat.S_ISREG(before.st_mode) and before.st_size > 0,
            "missing, empty or non-regular Trivy evidence file")
    require(cap is None or before.st_size <= cap, "oversize Trivy JSON evidence file")
    with path.open("rb") as f:
        require(identity(os.fstat(f.fileno())) == identity(before), "Trivy evidence file replaced")
        result = hashlib.file_digest(f, "sha256").hexdigest()
        require(identity(os.fstat(f.fileno())) == identity(before) == identity(path.lstat()),
                "Trivy evidence file changed while hashing")
    if cap is None:
        print("Trivy database bytes:", before.st_size)
    return result


def validate(item, completed, now):
    require(type(item) is dict and set(item) == KEYS | REPORT_KEYS and item["source"] in SOURCES,
            "unexpected Trivy evidence fields or source")
    for key in ("sha256", "metadata_sha256", *REPORT_KEYS):
        require(isinstance(item[key], str) and re.fullmatch(r"[a-f0-9]{64}", item[key]),
                "invalid Trivy evidence digest")
    updated, next_update, downloaded = (timestamp(item[key]) for key in ("updated", "next_update", "downloaded"))
    require(updated < next_update and updated <= downloaded <= completed <= now,
            "inconsistent Trivy database timestamps")
    # Do not mistake the next scheduled refresh for an advisory expiry date.
    # Demand a current download, the existing seven-day content age policy,
    # and a scan completed within one hour of retrieval. A new download alone
    # cannot make an overdue database current.
    require(downloaded <= next_update + dt.timedelta(hours=1) or item["sha256"] == LAST_PUBLISHED,
            "Trivy database refresh overdue")
    require(now - updated <= dt.timedelta(days=7), "Trivy database content too old")
    require(completed - downloaded <= dt.timedelta(hours=1), "Trivy scan used an old download")


def snapshot(directory, source, now):
    metadata = directory / "metadata.json"
    value = load(metadata)
    require(type(value.get("Version")) is int and value["Version"] == 2, "unsupported Trivy database schema")
    item = {"source": source, "sha256": digest(directory / "trivy.db"),
            "metadata_sha256": digest(metadata, 16384), "updated": value["UpdatedAt"],
            "next_update": value["NextUpdate"], "downloaded": value["DownloadedAt"]}
    validate(dict(item, **{key: "0" * 64 for key in REPORT_KEYS}), now, now)
    return item


def finish(directory, previous, runtime, now):
    before = load(previous)
    item = snapshot(directory, before.get("source"), now)
    require(item == before, "Trivy database changed during scanning")
    item["runtime_report_sha256"] = digest(runtime, 64 * 1024 * 1024)
    validate(item, now, now)
    return item


if __name__ == "__main__":
    if sys.argv[1:] == ["sources"]:
        print(*SOURCES, sep="\n")
        raise SystemExit
    mode, directory, output, *args = sys.argv[1:]
    now = dt.datetime.now(dt.timezone.utc)
    if mode == "snapshot" and len(args) == 1:
        item = snapshot(Path(directory), args[0], now)
    elif mode == "finish-runtime" and len(args) == 2:
        item = finish(Path(directory), Path(args[0]), Path(args[1]), now)
    else:
        raise SystemExit("invalid Trivy evidence operation")
    with Path(output).open("x") as f:
        json.dump(item, f, sort_keys=True)
    print("Trivy database evidence:", item["sha256"], item["downloaded"])
