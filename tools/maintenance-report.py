#!/usr/bin/env python3
"""Read-only maintenance inventory; upstream responses never become commands.

A CVE match is a triage signal, not a reachable-vulnerability finding. Absence
from NVD is not proof of safety; consult SQLite's own CVE list as well.
"""
import gzip
import hashlib
import io
import json
from html.parser import HTMLParser
import tarfile
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.parse
import urllib.request

import builder_pins

LIMIT = 8 * 1024 * 1024


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def fetch_bytes(url):
    for attempt in range(3):
        try:
            with urllib.request.urlopen(urllib.request.Request(url, headers={"User-Agent": "PodCairn-maintenance"}), timeout=15) as response:
                data = response.read(LIMIT + 1)
            require(len(data) <= LIMIT, "upstream response too large")
            return data
        except OSError:
            if attempt == 2:
                raise
            time.sleep(2 ** attempt)


def fetch(url):
    return json.loads(fetch_bytes(url))


def version(value, pattern=r"v?\d+\.\d+\.\d+"):
    require(isinstance(value, str) and re.fullmatch(pattern, value), "unexpected upstream version")
    return value


def sqlite_version(probe):
    matches = re.findall(r"SQLite version=(\d+\.\d+\.\d+) source=", probe)
    require(len(matches) == 1, "missing or ambiguous embedded SQLite version")
    return matches[0]


def cve_ids(payload):
    entries = payload["vulnerabilities"]
    require(type(entries) is list and payload["totalResults"] == len(entries) and payload["startIndex"] == 0,
            "incomplete NVD results")
    result = set()
    for item in entries:
        cve = item["cve"]["id"]
        require(re.fullmatch(r"CVE-\d{4}-\d{4,}", cve), "invalid CVE identifier")
        if item["cve"].get("vulnStatus") != "Rejected":
            result.add(cve)
    return sorted(result)


def gh(path):
    return json.loads(subprocess.check_output(["gh", "api", path], timeout=30))


def release(repo):
    return version(gh(f"repos/{repo}/releases/latest")["tag_name"])


def module(directory, name):
    value = subprocess.check_output(["go", "list", "-m", "-f", "{{.Version}}", name], cwd=directory,
                                    text=True, timeout=30).strip()
    return version(value)


def numeric(value):
    return tuple(map(int, version(value).lstrip("v").split(".")))


class AdvisoryRows(HTMLParser):
    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.rows = []
        self.row = None
        self.cell = None

    def finish_cell(self):
        if self.cell is not None:
            self.row.append(" ".join(" ".join(self.cell).split()))
            self.cell = None

    def finish_row(self):
        if self.row is not None:
            self.finish_cell()
            self.rows.append(self.row)
            self.row = None

    def handle_starttag(self, tag, attrs):
        if tag == "tr":
            self.finish_row()
            self.row = []
        elif tag in ("td", "th") and self.row is not None:
            self.finish_cell()
            self.cell = []

    def handle_data(self, data):
        if self.cell is not None:
            self.cell.append(data)

    def handle_endtag(self, tag):
        if tag in ("td", "th"):
            self.finish_cell()
        elif tag in ("tr", "table"):
            self.finish_row()


def upstream_cves(html, installed):
    parser = AdvisoryRows()
    parser.feed(html.decode("utf-8"))
    parser.close()
    parser.finish_row()
    count = 0
    pending = set()
    for row in parser.rows:
        if not row:
            continue
        ids = re.findall(r"\bCVE-\d{4}-\d{4,}\b", row[0])
        if not ids:
            continue
        require(len(row) >= 3, "incomplete SQLite advisory row")
        count += len(ids)
        fix = row[1]
        # An explicit upstream non-library classification is not a new
        # library finding. Unknown fix forms remain actionable for review.
        if re.fullmatch(r"Not a bug in (?:SQLite|the core SQLite library)", fix, re.I):
            continue
        match = re.match(r"^(\d+\.\d+\.\d+)(?:\s|$)", fix)
        if not match or numeric(match[1]) > numeric(installed):
            pending.update(ids)
    require(count >= 1, "SQLite advisory table unavailable or changed")
    return sorted(pending)


def apk_versions(data, names):
    # APKINDEX is a signed gzip tar archive from the official repository.
    # This read-only monitor compares advertised versions; installation still
    # verifies APK signatures and pinned hashes independently.
    with gzip.GzipFile(fileobj=io.BytesIO(data)) as compressed:
        decoded = compressed.read(32 * 1024 * 1024 + 1)
    require(len(decoded) <= 32 * 1024 * 1024, "oversize APKINDEX archive")
    with tarfile.open(fileobj=io.BytesIO(decoded), mode="r:") as tar:
        member = tar.getmember("APKINDEX")
        require(member.isfile() and 0 < member.size <= 32 * 1024 * 1024, "invalid APKINDEX")
        index = tar.extractfile(member).read().decode("utf-8")
    result = {}
    for entry in index.split("\n\n"):
        name = re.findall(r"^P:(.+)$", entry, re.M)
        if len(name) != 1 or name[0] not in names:
            continue
        ver = re.findall(r"^V:(.+)$", entry, re.M)
        require(len(ver) == 1 and re.fullmatch(r"[A-Za-z0-9.+_~-]+", ver[0])
                and name[0] not in result, "invalid APK package inventory")
        result[name[0]] = ver[0]
    require(set(result) == set(names), "missing monitored Alpine package")
    return result


def pinned(pattern, source):
    matches = set(re.findall(pattern, source, re.M))
    require(len(matches) == 1, "missing or inconsistent dependency pin")
    return matches.pop()


def builder_drift(dockerfile, overlay, lock, unavailable=None):
    tag, digest = pinned(r"golang:([0-9.]+-alpine)@(sha256:[a-f0-9]{64})", dockerfile)
    branch = pinned(r"/alpine/v(\d+\.\d+)/main/", overlay)
    pins = builder_pins.parse(lock)
    ca = builder_pins.ca_version(overlay)
    changes = []

    def compare_base():
        output = subprocess.check_output(["docker", "buildx", "imagetools", "inspect", "golang:" + tag], text=True, timeout=60)
        actual = pinned(r"^Digest:\s+(sha256:[a-f0-9]{64})\s*$", output)
        if actual != digest:
            changes.append("Go builder tag digest changed; review new multiarch base")

    def compare_alpine(arch):
        base = f"https://dl-cdn.alpinelinux.org/alpine/v{branch}/main/{arch}/"
        packages = {name: v for name, (v, _) in pins[arch].items()}
        packages.update({"ca-certificates": ca, "ca-certificates-bundle": ca})
        current = apk_versions(fetch_bytes(base + "APKINDEX.tar.gz"), packages)
        for name, pin in packages.items():
            if current[name] != pin:
                changes.append(f"Alpine {arch} {name}: pinned {pin}, repository {current[name]}; review availability/update")
        # Index drift is informational. A missing or changed exact overlay
        # file is a reproducibility failure, not merely a newer version.
        for name, (pin, digest) in pins[arch].items():
            if current[name] != pin:
                operation = lambda: require(hashlib.sha256(fetch_bytes(base + f"{name}-{pin}.apk")).hexdigest() == digest,
                                            "locked Alpine APK bytes changed")
                if unavailable is None:
                    operation()
                else:
                    collect(f"Locked Alpine APK {arch} {name}", operation, unavailable)

    operations = [("Go builder manifest", compare_base)] + [
        (f"Alpine {arch} index", lambda arch=arch: compare_alpine(arch)) for arch in builder_pins.ARCHES]
    for label, operation in operations:
        if unavailable is None:
            operation()
        else:
            collect(label, operation, unavailable)
    return changes


def collect(label, operation, unavailable):
    """One unavailable upstream does not suppress independent checks."""
    try:
        return operation()
    except (ValueError, KeyError, TypeError, OSError, tarfile.TarError, subprocess.SubprocessError) as error:
        unavailable.append(label)
        print(f"- Unavailable: {label} ({type(error).__name__})")
        return None


def inventory_status(ids, official, unavailable):
    # Routine version drift is actionable maintenance, not a failed scan.
    return 1 if ids or official or unavailable else 0


def main(probe):
    sqlite = sqlite_version(Path(probe).read_text())
    print(f"# Dependency maintenance inventory\n\nEmbedded SQLite: `{sqlite}` (native probe).")
    for name in ("modernc.org/sqlite", "modernc.org/libc"):
        actual = module(".", name)
        print(f"- `{name}`: `{actual}` (shared application and probe module graph)")
    cpe = f"cpe:2.3:a:sqlite:sqlite:{sqlite}:*:*:*:*:*:*:*"
    query = urllib.parse.urlencode({"cpeName": cpe, "resultsPerPage": 2000})
    unavailable = []
    ids = collect("NVD SQLite query", lambda: cve_ids(fetch("https://services.nvd.nist.gov/rest/json/cves/2.0?" + query + "&isVulnerable")), unavailable)
    official = collect("SQLite upstream advisories", lambda: upstream_cves(fetch_bytes("https://www.sqlite.org/cves.html"), sqlite), unavailable)
    for label, matches in (("NVD CPE matches", ids), ("SQLite upstream entries", official)):
        print(label + " requiring applicability review:", "unavailable" if matches is None else ", ".join(matches) or "none returned")
    changes = []
    dockerfile = Path("Dockerfile").read_text()
    overlay = Path("tools/patch-builder.sh").read_text()
    validate = Path(".github/workflows/validate.yaml").read_text()
    pinned_go = pinned(r"golang:(\d+\.\d+\.\d+)-alpine@", dockerfile)
    require(pinned(r"go-version: '(\d+\.\d+\.\d+)'", validate) == pinned_go
            and pinned(r"go-version: '(\d+\.\d+\.\d+)'", Path(".github/workflows/maintenance.yaml").read_text()) == pinned_go
            and subprocess.check_output(["go", "env", "GOVERSION"], text=True, timeout=30).strip() == "go"+pinned_go,
            "Go toolchain pins diverge")
    def supported_go():
        supported = [version(x["version"], r"go\d+\.\d+\.\d+")[2:] for x in fetch("https://go.dev/dl/?mode=json") if x["stable"] is True]
        require(supported, "no supported Go patch versions returned")
        return supported
    supported = collect("Go supported releases", supported_go, unavailable)
    if supported is not None:
        print("\n- Supported Go releases:", ", ".join(supported))
        same_family = [v for v in supported if numeric(v)[:2] == numeric(pinned_go)[:2]]
        if not same_family or numeric(max(same_family, key=numeric)) > numeric(pinned_go):
            changes.append("Go supported patch/family drift; synchronize toolchain pins")
    comparisons = [
        ("Oat", pinned(r"MIT, v(\d+\.\d+\.\d+)", Path("THIRD_PARTY_NOTICES.md").read_text()), lambda: version(fetch("https://registry.npmjs.org/@knadh%2foat/latest")["version"])),
        ("BuildKit", pinned(r"moby/buildkit:(v\d+\.\d+\.\d+)@", validate), lambda: release("moby/buildkit")),
        ("Trivy", pinned(r"trivy/releases/download/(v\d+\.\d+\.\d+)/", validate), lambda: release("aquasecurity/trivy")),
        ("govulncheck", pinned(r"govulncheck@(v\d+\.\d+\.\d+)", validate), lambda: version(fetch("https://proxy.golang.org/golang.org/x/vuln/@latest")["Version"])),
        ("Skopeo", pinned(r"skopeo version (\d+\.\d+\.\d+)", validate), lambda: release("containers/skopeo"))]
    for label, old, operation in comparisons:
        new = collect(label, operation, unavailable)
        if new is not None:
            print(f"- {label}: pinned {old}, upstream {new}")
            if numeric(new) > numeric(old):
                changes.append(f"{label} update available: {old} -> {new}")
    changes.extend(builder_drift(dockerfile, overlay, Path("tools/builder-apks.lock").read_text(), unavailable))
    def upstream_head():
        branch = gh("repos/lucasroesler/podstash")["default_branch"]
        require(re.fullmatch(r"[A-Za-z0-9_.-]+", branch), "unexpected upstream branch")
        sha = gh(f"repos/lucasroesler/podstash/commits/{branch}")["sha"]
        require(re.fullmatch(r"[a-f0-9]{40}", sha), "invalid upstream head")
        return sha
    sha = collect("Podstash upstream head", upstream_head, unavailable)
    if sha is not None:
        print(f"- Podstash upstream head: `{sha}` (monthly maintainer review of applicable changes)")
    for change in changes:
        print("- Review:", change)
    print("\nNo pins are modified automatically; matches and drift require maintainer triage, not a reachability conclusion.")
    print("\nInventory classification:", "incomplete" if unavailable else "advisory review" if ids or official else "routine drift" if changes else "no alerts")
    return inventory_status(ids, official, unavailable)


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1]))
    except (ValueError, KeyError, TypeError, OSError, tarfile.TarError, subprocess.SubprocessError) as e:
        print(f"Maintenance inventory incomplete ({type(e).__name__}); inspect public source availability.", file=sys.stderr)
        sys.exit(1)
