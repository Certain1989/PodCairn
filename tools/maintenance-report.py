#!/usr/bin/env python3
"""Read-only maintenance inventory; upstream responses never become commands.

A CVE match is a triage signal, not a reachable-vulnerability finding. Absence
from NVD is not proof of safety; consult SQLite's own CVE list as well.
"""
import json
from html.parser import HTMLParser
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.parse
import urllib.request


LIMIT = 8 * 1024 * 1024


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def fetch_bytes(url):
    # Public advisory endpoints occasionally return transient 503 responses.
    # Keep recovery bounded while giving a short outage time to clear; all
    # content identity and size checks still run on the successful response.
    for attempt in range(5):
        try:
            with urllib.request.urlopen(urllib.request.Request(url, headers={"User-Agent": "PodCairn-maintenance"}), timeout=15) as response:
                data = response.read(LIMIT + 1)
            require(len(data) <= LIMIT, "upstream response too large")
            return data
        except OSError:
            if attempt == 4:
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


def pinned(pattern, source):
    matches = set(re.findall(pattern, source, re.M))
    require(len(matches) == 1, "missing or inconsistent dependency pin")
    return matches.pop()


def ffmpeg_version(value):
    value = version(value, r"\d+\.\d+(?:\.\d+)?")
    return tuple(map(int, (value + (".0" if value.count(".") == 1 else "")).split(".")))


def ffmpeg_releases(html):
    # Only ordinary final release source archives, never snapshots or prereleases.
    matches = set(re.findall(r'href="ffmpeg-(\d+\.\d+(?:\.\d+)?)\.tar\.xz"', html.decode("utf-8")))
    require(matches, "FFmpeg release inventory unavailable or changed")
    return max(matches, key=ffmpeg_version)


def combine_advisories(*inventories):
    found = sorted({item for inventory in inventories if inventory is not None for item in inventory})
    return found if found or all(inventory is not None for inventory in inventories) else None


def collect(label, operation, unavailable):
    """One unavailable upstream does not suppress independent checks."""
    try:
        return operation()
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as error:
        unavailable.append(label)
        print(f"- Unavailable: {label} ({type(error).__name__})")
        return None


def inventory_status(ids, official, unavailable):
    # Routine version drift is actionable maintenance, not a failed scan.
    return 1 if ids or official or unavailable else 0


def classifications(ids, official, unavailable, changes):
    advisory = "fail" if ids or official else "unknown" if ids is None or official is None else "pass"
    return {"advisory": advisory, "availability": "fail" if unavailable else "pass",
            "drift": "review" if changes else "none"}


def nvd_records(cpe):
    # The version-specific query is usually small. Follow every advertised
    # page, retain complete records for applicability identity, and fail closed
    # on inconsistent or excessively large responses.
    start, total, records, seen = 0, None, [], set()
    while True:
        query = urllib.parse.urlencode({"cpeName": cpe, "resultsPerPage": 2000, "startIndex": start})
        page = fetch("https://services.nvd.nist.gov/rest/json/cves/2.0?" + query + "&isVulnerable")
        entries = page["vulnerabilities"]
        require(type(page["totalResults"]) is int and 0 <= page["totalResults"] <= 20000
                and page["startIndex"] == start and type(entries) is list, "invalid NVD page")
        if total is None:
            total = page["totalResults"]
        require(page["totalResults"] == total and start + len(entries) <= total, "NVD inventory changed during retrieval")
        for entry in entries:
            require(type(entry) is dict and type(entry.get("cve")) is dict
                    and type(entry["cve"].get("id")) is str,
                    "incomplete NVD advisory record")
            cve = entry["cve"]
            ident = cve["id"]
            require(re.fullmatch(r"CVE-\d{4}-\d{4,}", ident) and ident not in seen, "duplicate or invalid NVD entry")
            seen.add(ident)
            require(type(cve) is dict and type(cve.get("vulnStatus")) is str
                    and type(cve.get("descriptions")) is list
                    and type(cve.get("configurations")) is list
                    and type(cve.get("references")) is list,
                    "incomplete NVD advisory record")
            records.append(cve)
        start += len(entries)
        if start == total:
            return records
        require(entries, "incomplete NVD page")


def nvd_matches(cpe):
    return sorted(item["id"] for item in nvd_records(cpe)
                  if item.get("vulnStatus") != "Rejected")


def main(probe, output=None):
    unavailable, changes = [], []
    print("# Dependency maintenance inventory")
    sqlite = collect("Native SQLite probe", lambda: sqlite_version(Path(probe).read_text()), unavailable)
    if sqlite is not None:
        print(f"\nEmbedded SQLite: `{sqlite}` (native probe).")
    for name in ("modernc.org/sqlite", "modernc.org/libc"):
        actual = collect(name + " locked version", lambda name=name: module(".", name), unavailable)
        if actual is not None:
            print(f"- `{name}`: `{actual}` (shared application and probe module graph)")
    ids = official = None
    if sqlite is not None:
        cpe = f"cpe:2.3:a:sqlite:sqlite:{sqlite}:*:*:*:*:*:*:*"
        ids = collect("NVD SQLite query", lambda: nvd_matches(cpe), unavailable)
        official = collect("SQLite upstream advisories", lambda: upstream_cves(fetch_bytes("https://www.sqlite.org/cves.html"), sqlite), unavailable)
    for label, matches in (("NVD CPE matches", ids), ("SQLite upstream entries", official)):
        print(label + " requiring applicability review:", "unavailable" if matches is None else ", ".join(matches) or "none returned")
    dockerfile = Path("Dockerfile").read_text()
    validate = Path(".github/workflows/validate.yaml").read_text()
    def go_pin():
        pin = pinned(r'go env GOVERSION\)"\s*=\s*go(\d+\.\d+\.\d+)', dockerfile)
        require(pinned(r"go-version: '(\d+\.\d+\.\d+)'", validate) == pin
                and pinned(r"go-version: '(\d+\.\d+\.\d+)'", Path(".github/workflows/maintenance.yaml").read_text()) == pin
                and subprocess.check_output(["go", "env", "GOVERSION"], text=True, timeout=30).strip() == "go"+pin,
                "Go toolchain pins diverge")
        return pin
    pinned_go = collect("Go toolchain pin agreement", go_pin, unavailable)
    def supported_go():
        supported = [version(x["version"], r"go\d+\.\d+\.\d+")[2:] for x in fetch("https://go.dev/dl/?mode=json") if x["stable"] is True]
        require(supported, "no supported Go patch versions returned")
        return supported
    supported = collect("Go supported releases", supported_go, unavailable)
    if supported is not None:
        print("\n- Supported Go releases:", ", ".join(supported))
        if pinned_go is not None:
            same_family = [v for v in supported if numeric(v)[:2] == numeric(pinned_go)[:2]]
            if not same_family or numeric(max(same_family, key=numeric)) > numeric(pinned_go):
                changes.append("Go supported patch/family drift; synchronize toolchain pins")
    def transport():
        floor = pinned(r"^MIN_SKOPEO_VERSION=(\d+\.\d+\.\d+)$", Path("tools/oci-transport.sh").read_text())
        actual = pinned(r"^skopeo version (\d+\.\d+\.\d+)$", subprocess.check_output(["skopeo", "--version"], text=True, timeout=30))
        require(numeric(actual) >= numeric(floor), "runner transport below feature floor")
        return actual
    comparisons = [
        ("Oat", lambda: pinned(r"MIT, v(\d+\.\d+\.\d+)", Path("THIRD_PARTY_NOTICES.md").read_text()), lambda: version(fetch("https://registry.npmjs.org/@knadh%2foat/latest")["version"])),
        ("BuildKit", lambda: pinned(r"moby/buildkit:(v\d+\.\d+\.\d+)@", "\n".join(
            Path(script).read_text() for script in ("tools/decoder/qualify-native.sh", "tools/debian-probe.sh"))),
         lambda: release("moby/buildkit")),
        ("Trivy", lambda: pinned(r"trivy/releases/download/(v\d+\.\d+\.\d+)/", validate), lambda: release("aquasecurity/trivy")),
        ("govulncheck", lambda: pinned(r"govulncheck@(v\d+\.\d+\.\d+)", validate), lambda: version(fetch("https://proxy.golang.org/golang.org/x/vuln/@latest")["Version"])),
        ("Skopeo", transport, lambda: release("containers/skopeo"))]
    for label, current, operation in comparisons:
        old = collect(label + " local version", current, unavailable)
        new = collect(label + " upstream version", operation, unavailable)
        if old is not None and new is not None:
            print(f"- {label}: current {old}, upstream {new}")
            if numeric(new) > numeric(old):
                changes.append(f"{label} update available: {old} -> {new}")
    decoder = collect("FFmpeg source version pin", lambda: pinned(r"/releases/ffmpeg-(\d+\.\d+(?:\.\d+)?)\.tar\.xz", Path("tools/decoder/fetch-source.sh").read_text()), unavailable)
    latest_decoder = collect("FFmpeg upstream releases", lambda: ffmpeg_releases(fetch_bytes("https://ffmpeg.org/releases/")), unavailable)
    decoder_ids = None
    if decoder is not None:
        print(f"- FFmpeg: pinned {decoder}, upstream {latest_decoder or 'unavailable'}")
        if latest_decoder is not None and ffmpeg_version(latest_decoder) > ffmpeg_version(decoder):
            changes.append(f"FFmpeg release available: {decoder} -> {latest_decoder}")
        decoder_ids = collect("NVD FFmpeg query", lambda: nvd_matches(f"cpe:2.3:a:ffmpeg:ffmpeg:{decoder}:*:*:*:*:*:*:*"), unavailable)
    print("FFmpeg NVD CPE matches requiring applicability review:", "unavailable" if decoder_ids is None else ", ".join(decoder_ids) or "none returned")
    ids = combine_advisories(ids, decoder_ids)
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
    state = classifications(ids, official, unavailable, changes)
    print("\nNo pins are modified automatically; matches and drift require maintainer triage, not a reachability conclusion.")
    print("Inventory classification:", ", ".join(f"{key}={value}" for key, value in state.items()))
    if output is not None:
        with Path(output).open("a") as f:
            for key, value in state.items():
                f.write(f"{key}={value}\n")
        return 0  # separate qualification jobs enforce the two actionable states
    return inventory_status(ids, official, unavailable)


if __name__ == "__main__":
    try:
        sys.exit(main(*sys.argv[1:]))
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as e:
        print(f"Maintenance inventory incomplete ({type(e).__name__}); inspect public source availability.", file=sys.stderr)
        sys.exit(1)
