"""Retrieve and scan against one integrity-checked authoritative Go DB snapshot.

Each isolated scanner job obtains its own snapshot. The database's modified
field describes advisory content, not the freshness of this retrieval.
See https://go.dev/doc/security/vuln/database#api.
"""
from collections import Counter
import datetime as dt
import hashlib
import json
from pathlib import Path
import re
import stat
import subprocess
import sys
import zipfile

import security_policy

SOURCE = "https://vuln.go.dev/vulndb.zip"
SCANNER = "v1.10.0"
INDEX = {"index/db.json", "index/modules.json", "index/vulns.json"}
REPORT = re.compile(r"ID/(GO-\d{4}-\d+)\.json\Z")
MAX_ZIP = 128 * 1024 * 1024
MAX_ENTRY = 32 * 1024 * 1024
MAX_TOTAL = 512 * 1024 * 1024
MAX_ENTRIES = 50000
# Match the bounded runtime Go metadata inventory (1024 module rows),
# with two additional identities for the standard library and toolchain.
MAX_SCOPE = 1026


def require(ok, message):
    if not ok:
        raise ValueError(message)


def utc_now():
    return dt.datetime.now(dt.timezone.utc)


def stamp(now):
    return now.isoformat().replace("+00:00", "Z")


def timestamp(value):
    require(isinstance(value, str) and re.fullmatch(
        r"20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z", value),
        "invalid Go database timestamp")
    return dt.datetime.fromisoformat(value)


def digest(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def decode(raw):
    def unique(items):
        result = {}
        for key, value in items:
            require(key not in result, "duplicate Go database JSON key")
            result[key] = value
        return result
    return json.loads(raw, object_pairs_hook=unique)


def unpack(archive, target, retrieved):
    """Validate complete v1 index and report inventory; never extract paths."""
    require(0 < archive.stat().st_size <= MAX_ZIP, "Go database ZIP size invalid")
    entries = {}
    reports = {}
    indexes = {}
    total = 0
    with zipfile.ZipFile(archive) as z:
        require(3 < len(z.infolist()) <= MAX_ENTRIES, "Go database entry count invalid")
        for info in z.infolist():
            name = info.filename
            report = REPORT.fullmatch(name)
            require((name in INDEX or report) and name not in entries and
                    not info.is_dir() and stat.S_IFMT(info.external_attr >> 16) in (0, stat.S_IFREG),
                    "unexpected or duplicate Go database ZIP entry")
            total += info.file_size
            require(0 < info.file_size <= MAX_ENTRY and total <= MAX_TOTAL,
                    "Go database extraction limit exceeded")
            with z.open(info) as f:
                raw = f.read(info.file_size + 1)
            require(len(raw) == info.file_size, "Go database entry size mismatch")
            value = decode(raw)
            entries[name] = hashlib.sha256(raw).hexdigest()
            if report:
                ident = report[1]
                require(isinstance(value, dict) and value.get("id") == ident and
                        isinstance(value.get("affected"), list) and value["affected"],
                        "invalid Go vulnerability report")
                modified = timestamp(value["modified"])
                require(modified <= retrieved, "future-dated vulnerability report")
                modules = Counter()
                for affected in value["affected"]:
                    package = affected["package"]
                    require(package["ecosystem"] == "Go" and isinstance(package["name"], str)
                            and package["name"], "invalid affected Go module")
                    modules[package["name"]] += 1
                reports[ident] = (modified, modules)
            else:
                indexes[name] = value
            dest = target / name
            dest.parent.mkdir(exist_ok=True)
            with dest.open("xb") as f:
                f.write(raw)
            dest.chmod(0o400)
    require(set(indexes) == INDEX and reports, "incomplete Go database indexes")
    modified = timestamp(indexes["index/db.json"]["modified"])
    require(modified <= retrieved, "future-dated Go database modification")
    ids = set()
    vulns = indexes["index/vulns.json"]
    require(isinstance(vulns, list) and vulns, "empty Go vulnerability index")
    for item in vulns:
        ident = item["id"]
        require(ident in reports and ident not in ids and
                timestamp(item["modified"]) == reports[ident][0] <= modified,
                "Go vulnerability index/report mismatch")
        ids.add(ident)
    require(ids == set(reports), "missing indexed Go vulnerability reports")
    modules = indexes["index/modules.json"]
    require(isinstance(modules, list) and modules, "empty Go module index")
    paths = set()
    pairs = Counter()
    for module in modules:
        path = module["path"]
        require(isinstance(path, str) and path and path not in paths and
                isinstance(module["vulns"], list) and module["vulns"], "invalid Go module index")
        paths.add(path)
        for item in module["vulns"]:
            ident = item["id"]
            require(ident in reports, "Go module index references missing advisory")
            require(path in reports[ident][1], "Go module index references wrong module")
            require(timestamp(item["modified"]) == reports[ident][0], "Go module index modification mismatch")
            # The authoritative generator emits one index record per affected
            # entry, including multiple affected entries for the same module.
            # Check multiplicity rather than rejecting legitimate repetitions.
            pairs[(path, ident)] += 1
    expected = Counter({(path, ident): count for ident, (_, paths) in reports.items()
                        for path, count in paths.items()})
    require(pairs == expected, "Go module index affected-entry multiplicity mismatch")
    return indexes["index/db.json"]["modified"], entries


def fetch(root):
    root.mkdir(mode=0o700)
    archive = root / "vulndb.zip"
    status = subprocess.check_output(["curl", "--disable", "--fail", "--silent", "--show-error", "--proto", "=https",
                    "--connect-timeout", "15", "--max-time", "120", "--retry", "3",
                    "--retry-max-time", "180", "--max-filesize", str(MAX_ZIP),
                    "--header", "Cache-Control: no-cache", "--output", str(archive),
                    "--write-out", "%{http_code}", SOURCE], text=True, timeout=300)
    require(status == "200", "authoritative Go database retrieval did not return HTTP 200")
    retrieved = utc_now()
    target = root / "db"
    target.mkdir(mode=0o700)
    modified, entries = unpack(archive, target, retrieved)
    receipt = {"source": SOURCE, "retrieved": stamp(retrieved), "modified": modified,
               "sha256": digest(archive), "entries": entries}
    archive.chmod(0o400)
    for directory in (target / "ID", target / "index", target):
        directory.chmod(0o500)
    manifest = root / "snapshot.json"
    manifest.write_text(json.dumps(receipt, sort_keys=True) + "\n")
    manifest.chmod(0o400)
    print("Go DB retrieved", receipt["retrieved"], "modified", modified,
          "SHA256", receipt["sha256"], "entries", len(entries), flush=True)


def verify(root):
    receipt = decode((root / "snapshot.json").read_bytes())
    require(receipt["source"] == SOURCE and receipt["sha256"] == digest(root / "vulndb.zip"),
            "Go database snapshot archive changed")
    require(dt.timedelta(0) <= utc_now() - timestamp(receipt["retrieved"]) <= dt.timedelta(hours=6),
            "Go database retrieval not current for this job")
    target = root / "db"
    paths = list(target.rglob("*"))
    require(all(not p.is_symlink() and (p.is_dir() or p.is_file()) for p in paths),
            "unexpected Go database snapshot object")
    actual = {p.relative_to(target).as_posix(): digest(p) for p in paths if p.is_file()}
    require(actual == receipt["entries"], "Go database snapshot contents changed")
    return {key: receipt[key] for key in ("source", "retrieved", "modified", "sha256")}


def validate_module_scope(scope):
    """Exact Go build-info module inventory plus standard library/toolchain.

    This is deliberately conservative: the projection includes all advisory
    versions for each named module. A changed record for another version of
    the same module requires requalification, rather than a new semver solver.
    """
    require(type(scope) is dict and 2 <= len(scope) <= MAX_SCOPE and
            {'stdlib', 'toolchain'} <= set(scope) and scope['stdlib'] == scope['toolchain'] and
            re.fullmatch(r'go1\.\d+\.\d+', scope['stdlib']), 'invalid Go module scope')
    for path, version in scope.items():
        require(type(path) is str and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._~+/-]{0,255}', path) and
                all(part not in ('', '.', '..') for part in path.split('/')) and
                type(version) is str and (version == '(devel)' or
                    re.fullmatch(r'(?:v|go)\d[A-Za-z0-9.+~-]{0,127}', version)),
                'invalid Go build-info module identity')
    return scope


def binary_module_scope(binary):
    metadata = subprocess.check_output(['go', 'version', '-m', str(binary)], text=True, timeout=30)
    lines = metadata.splitlines()
    require(0 < len(lines) <= 1024 and len(metadata) <= 256 * 1024,
            'missing or excessive Go build information')
    version = lines[0].rsplit(': ', 1)[-1]
    scope = {'stdlib': version, 'toolchain': version}
    path_seen = False
    for line in lines[1:]:
        fields = line.split('\t')
        require(len(fields) >= 3 and fields[0] == '', 'malformed Go build information')
        kind = fields[1]
        if kind == 'path':
            require(len(fields) == 3 and fields[2] and not path_seen, 'invalid Go package identity')
            path_seen = True
        elif kind in ('mod', 'dep'):
            require(len(fields) in (4, 5) and fields[2] not in scope, 'duplicate or invalid Go module identity')
            scope[fields[2]] = fields[3]
        elif kind == 'build':
            continue
        else:
            # Local or alternate module replacements need their own verified
            # source identities; never silently project the original module.
            raise ValueError('unsupported Go build-info replacement or field')
    require(path_seen, 'missing Go binary package identity')
    return validate_module_scope(scope)


def relevant_records(root, scope):
    """Return the complete authoritative records for an exact module scope.

    Call only after verify() of the complete authoritative index and reports.
    Include records even when the binary scanner has no finding for them.
    """
    validate_module_scope(scope)
    index = decode((root / 'db/index/modules.json').read_bytes())
    ids = {vuln['id'] for row in index if row['path'] in scope for vuln in row['vulns']}
    require(all(REPORT.fullmatch('ID/' + ident + '.json') for ident in ids),
            'invalid relevant Go advisory identity')
    return {ident: decode((root / 'db/ID' / (ident + '.json')).read_bytes()) for ident in sorted(ids)}


def record_projection(scope, records):
    """Fingerprint already collected complete records, not scanner findings."""
    validate_module_scope(scope)
    require(type(records) is dict and all(
        type(ident) is str and REPORT.fullmatch('ID/' + ident + '.json') and
        type(record) is dict and record.get('id') == ident and
        any(row['package']['name'] in scope for row in record['affected'])
        for ident, record in records.items()), 'invalid relevant Go advisory record')
    return security_policy.fingerprint({'modules': scope, 'records': {
        ident: security_policy.fingerprint(record) for ident, record in records.items()}})


def relevant_projection(root, scope):
    """Compare complete canonical records for every exact build-info module."""
    return record_projection(scope, relevant_records(root, scope))


def scan(root, scanner, args):
    (root / "scan.json").unlink(missing_ok=True)
    receipt = verify(root)
    metadata = subprocess.check_output(["go", "version", "-m", str(scanner)], text=True, timeout=30)
    require(f"\tmod\tgolang.org/x/vuln\t{SCANNER}\t" in metadata and
            "\tpath\tgolang.org/x/vuln/cmd/govulncheck\n" in metadata,
            "unexpected Go scanner identity")
    print(metadata, end="", flush=True)
    binary = Path(args[1]) if len(args) == 2 and args[0] == "-mode=binary" else None
    if binary:
        receipt["binary_sha256"] = digest(binary)
        receipt["module_scope"] = binary_module_scope(binary)
        receipt["relevant_sha256"] = relevant_projection(root, receipt["module_scope"])
    subprocess.run([str(scanner), "-db", (root / "db").resolve().as_uri(), *args], check=True)
    require(verify(root) == {key: receipt[key] for key in ("source", "retrieved", "modified", "sha256")},
            "Go database snapshot changed during scan")
    if binary:
        require(receipt["binary_sha256"] == digest(binary), "scanned binary changed")
    receipt.update(scanner=SCANNER, completed=stamp(utc_now()))
    (root / "scan.json").write_text(json.dumps(receipt, sort_keys=True) + "\n")
    print("Go scan completed", receipt["completed"], flush=True)


if __name__ == "__main__":
    mode, location, *args = sys.argv[1:]
    try:
        if mode == "fetch" and not args:
            fetch(Path(location))
        elif mode == "scan" and len(args) >= 2:
            scan(Path(location), Path(args[0]), args[1:])
        else:
            raise ValueError("invalid Go database operation")
    except (OSError, ValueError, KeyError, TypeError, zipfile.BadZipFile, subprocess.SubprocessError) as e:
        raise SystemExit(f"Go database/scan qualification failed: {type(e).__name__}: {e}") from None
