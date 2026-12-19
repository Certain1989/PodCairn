"""Record and check freshness of exact-artifact scan evidence.

The release owner must authenticate receipt origin against the approved CI
run. These small JSON records are not signatures or release authorization.
"""
import datetime as dt
import hashlib
import json
import os
import re
import sys
import runpy
import tempfile
from pathlib import Path

import trivy_evidence
import security_policy

go_db = runpy.run_path(str(Path(__file__).with_name("go-vulndb.py")))

ARCHES = ("amd64", "arm64")
FIELDS = {"revision", "index", "archive_sha256", "architecture", "binary_sha256",
          "run_id", "run_attempt", "go_db_modified", "go_db_retrieved", "go_db_source",
          "go_db_sha256", "go_module_scope", "go_relevant_sha256", "go_scan_completed", "scan_completed", "trivy",
          "go_scanner", "image_scanner", "candidate_builder", "native_builder", "builder_config"}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def load(path):
    def unique(items):
        result = {}
        for key, value in items:
            require(key not in result, "duplicate receipt key")
            result[key] = value
        return result
    require(path.stat().st_size <= 16384, "oversize evidence")
    return json.loads(path.read_text(), object_pairs_hook=unique)


def timestamp(stamp):
    require(isinstance(stamp, str) and re.fullmatch(
        r"20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z", stamp),
        "invalid database timestamp")
    return dt.datetime.fromisoformat(stamp)


def recent(stamp):
    then = timestamp(stamp)
    require(dt.timedelta(0) <= dt.datetime.now(dt.timezone.utc) - then <= dt.timedelta(days=7),
            "stale or future-dated release scan evidence")
    return then


def validate(item, arch, revision, index, archive, binary, *, runtime_only=False):
    require(type(item) is dict and set(item) == FIELDS, "unexpected scan evidence fields")
    require(item["architecture"] == arch and item["revision"] == revision
            and item["index"] == index and item["archive_sha256"] == archive
            and item["binary_sha256"] == binary, "scan evidence does not identify exact candidate bytes")
    require(item["go_scanner"] == "v1.10.0" and item["image_scanner"] == "v0.77.0",
            "scan evidence tool version mismatch")
    for key in ("run_id", "run_attempt"):
        require(isinstance(item[key], str) and re.fullmatch(r"[1-9][0-9]{0,19}", item[key]),
                "invalid scan run identifier")
    require(item["go_db_source"] == "https://vuln.go.dev/vulndb.zip" and
            isinstance(item["go_db_sha256"], str) and re.fullmatch(r"[0-9a-f]{64}", item["go_db_sha256"]),
            "invalid Go database provenance")
    go_db["validate_module_scope"](item["go_module_scope"])
    require("github.com/Certain1989/PodCairn" in item["go_module_scope"],
            "Go scan scope lacks the application module")
    require(security_policy.digest(item["go_relevant_sha256"]), "invalid Go advisory projection")
    retrieved = recent(item["go_db_retrieved"])
    go_completed = recent(item["go_scan_completed"])
    completed = recent(item["scan_completed"])
    require(timestamp(item["go_db_modified"]) <= retrieved <= go_completed <= completed,
            "inconsistent Go database and scan timestamps")
    require(go_completed - retrieved <= dt.timedelta(hours=6), "Go scan used an old retrieval")
    trivy_evidence.validate(item["trivy"], completed, dt.datetime.now(dt.timezone.utc), runtime_only=runtime_only)
    require(all(re.fullmatch(r"[a-f0-9]{64}", item[key]) for key in ("candidate_builder", "native_builder"))
            and re.fullmatch(r"sha256:[a-f0-9]{64}", item["builder_config"]), "invalid builder provenance")
    require(item["native_builder"] == item["candidate_builder"], "scanned builder differs from build inputs")



def binaries(inspection):
    result = {}
    for line in inspection.read_text().splitlines():
        fields = line.split()
        if len(fields) == 9 and fields[0] in ARCHES and fields[1] == "manifest" and fields[5] == "binary":
            require(fields[0] not in result and re.fullmatch(r"sha256:[0-9a-f]{64}", fields[6]),
                    "invalid binary inspection evidence")
            result[fields[0]] = fields[6][7:]
    require(set(result) == set(ARCHES), "missing inspected binary digests")
    return result


def record(args):
    arch, revision, index, archive, binary, go_db, trivy_db, candidate_builder, native_builder, builder_config, output = args
    go = load(Path(go_db))
    item = {
        "architecture": arch, "revision": revision, "index": index, "archive_sha256": archive,
        "binary_sha256": hashlib.sha256(Path(binary).read_bytes()).hexdigest(),
        "run_id": os.environ["GITHUB_RUN_ID"], "run_attempt": os.environ["GITHUB_RUN_ATTEMPT"],
        "go_db_modified": go["modified"], "go_db_retrieved": go["retrieved"],
        "go_db_source": go["source"], "go_db_sha256": go["sha256"],
        "go_scan_completed": go["completed"],
        "go_module_scope": go["module_scope"], "go_relevant_sha256": go["relevant_sha256"],
        "scan_completed": dt.datetime.now(dt.timezone.utc).isoformat().replace("+00:00", "Z"),
        "trivy": load(Path(trivy_db)),
        "candidate_builder": candidate_builder, "native_builder": native_builder, "builder_config": builder_config,
        "go_scanner": go["scanner"], "image_scanner": "v0.77.0",
    }
    require(go["binary_sha256"] == item["binary_sha256"], "Go scan did not cover exact candidate binary")
    require(arch in ARCHES and re.fullmatch(r"[0-9a-f]{40}", revision)
            and re.fullmatch(r"sha256:[0-9a-f]{64}", index)
            and re.fullmatch(r"[0-9a-f]{64}", archive), "invalid scan identity")
    fixed = "builder_report_sha256" not in item["trivy"]
    validate(item, arch, revision, index, archive, item["binary_sha256"], runtime_only=fixed)
    Path(output).write_text(json.dumps(item, sort_keys=True) + "\n")


def check(args):
    directory, inspection, revision, index, archive = args
    hashes = binaries(Path(inspection))
    items = [load(Path(directory) / (arch + ".json")) for arch in ARCHES]
    for arch, item in zip(ARCHES, items, strict=True):
        fixed = any(line.startswith(f"{arch} build-root ") for line in Path(inspection).read_text().splitlines())
        validate(item, arch, revision, index, archive, hashes[arch], runtime_only=fixed)
    require(all(items[0][key] == items[1][key] for key in ("run_id", "run_attempt")),
            "scan receipts are from different runs or attempts")
    print("Exact binary scan receipts current; run", items[0]["run_id"], "attempt", items[0]["run_attempt"])


def compare_current_go(items, root, now):
    # The qualified scan receipt already binds build-info to the exact binary.
    # The fresh authoritative archive is independently verified before deriving
    # its relevant projection. No candidate binary is executed or rebuilt.
    fresh = go_db["verify"](root)
    for item in items:
        previous = {"go": {"raw_sha256": item["go_db_sha256"],
                           "content_sha256": item["go_relevant_sha256"],
                           "retrieved_at": item["go_db_retrieved"]}}
        current = {"go": {"raw_sha256": fresh["sha256"],
                          "content_sha256": go_db["relevant_projection"](root, item["go_module_scope"]),
                          "retrieved_at": fresh["retrieved"]}}
        security_policy.current_sources(current, {"go"}, now, release=True, previous=previous)


def refresh_go(args):
    directory, inspection, revision, index, archive = args
    check(args)
    items = [load(Path(directory) / (arch + ".json")) for arch in ARCHES]
    with tempfile.TemporaryDirectory(prefix="podcairn-go-advisories-") as temporary:
        root = Path(temporary) / "snapshot"
        go_db["fetch"](root)
        compare_current_go(items, root, dt.datetime.now(dt.timezone.utc))
    print("Fresh authoritative Go advisory projections match both qualified binaries")


if __name__ == "__main__":
    mode, *args = sys.argv[1:]
    if mode == "record":
        record(args)
    elif mode == "check":
        check(args)
    elif mode == "refresh-go":
        refresh_go(args)
    else:
        raise SystemExit("unknown scan evidence mode")
