#!/usr/bin/env python3
"""Read-only maintenance inventory; upstream responses never become commands.

A CVE match is a triage signal, not a reachable-vulnerability finding. Absence
from NVD is not proof of safety; consult SQLite's own CVE list as well.
"""
import json
from pathlib import Path
import re
import subprocess
import sys
import urllib.parse
import urllib.request

LIMIT = 8 * 1024 * 1024


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def fetch(url):
    with urllib.request.urlopen(urllib.request.Request(url, headers={"User-Agent": "PodCairn-maintenance"}), timeout=30) as response:
        data = response.read(LIMIT + 1)
    require(len(data) <= LIMIT, "upstream response too large")
    return json.loads(data)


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


def main(probe):
    sqlite = sqlite_version(Path(probe).read_text())
    print(f"# Dependency maintenance inventory\n\nEmbedded SQLite: `{sqlite}` (native probe).")
    for name in ("modernc.org/sqlite", "modernc.org/libc"):
        actual = module(".", name)
        require(actual == module("tools/dependency-probe", name), "application/probe module versions diverge")
        print(f"- `{name}`: `{actual}` (application and probe)")
    cpe = f"cpe:2.3:a:sqlite:sqlite:{sqlite}:*:*:*:*:*:*:*"
    query = urllib.parse.urlencode({"cpeName": cpe, "resultsPerPage": 2000})
    ids = cve_ids(fetch("https://services.nvd.nist.gov/rest/json/cves/2.0?" + query + "&isVulnerable"))
    print("\nNVD CPE matches requiring applicability review:", ", ".join(ids) or "none returned")
    print("\nAlso review https://www.sqlite.org/cves.html; CPE coverage and reachability are not guaranteed.")
    go = fetch("https://go.dev/dl/?mode=json")
    supported = [version(x["version"], r"go\d+\.\d+\.\d+") for x in go if x["stable"] is True]
    require(supported, "no supported Go patch versions returned")
    print("\n- Supported Go releases:", ", ".join(supported))
    print("- Oat published version:", version(fetch("https://registry.npmjs.org/@knadh%2foat/latest")["version"]))
    for repo in ("moby/buildkit", "aquasecurity/trivy"):
        print(f"- {repo} latest stable release: {release(repo)}")
    print("- govulncheck module latest:", version(fetch("https://proxy.golang.org/golang.org/x/vuln/@latest")["Version"]))
    upstream = gh("repos/lucasroesler/podstash")
    branch = upstream["default_branch"]
    require(re.fullmatch(r"[A-Za-z0-9_.-]+", branch), "unexpected upstream branch")
    sha = gh(f"repos/lucasroesler/podstash/commits/{branch}")["sha"]
    require(re.fullmatch(r"[a-f0-9]{40}", sha), "invalid upstream head")
    print(f"- Podstash upstream head: `{sha}` (review applicable changes independently)")
    print("\nPinned builder and overlay inputs (review alongside weekly builder SBOM, CA digest and image scans):")
    print("```text")
    print(Path("Dockerfile").read_text().splitlines()[1])
    for line in Path("tools/patch-builder.sh").read_text().splitlines():
        if "for package in " in line:
            print(line.strip())
    print("```")
    print("\nReview upstream release changes and pinned Alpine packages; no automatic version changes.")
    return 1 if ids else 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1]))
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as e:
        print(f"Maintenance inventory incomplete ({type(e).__name__}); inspect public source availability.", file=sys.stderr)
        sys.exit(1)
