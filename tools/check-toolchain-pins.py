#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Single authoritative toolchain, scanner and runner pins, checked offline.

tools/toolchain-pins.json is the only place a version is decided. Scripts read
it where they can. Every remaining literal (workflow YAML, Dockerfiles, review
records, documentation) must equal the manifest: an upgrade edits the manifest
and this check names each stale literal, or rewrites them with --update.

Usage: check-toolchain-pins.py [ROOT]
       check-toolchain-pins.py --get KEY [ROOT]
       check-toolchain-pins.py --update OLD-MANIFEST [ROOT]
"""
from pathlib import Path
import json
import re
import subprocess
import sys

MANIFEST = "tools/toolchain-pins.json"
ARCHES = ("amd64", "arm64")
SEMVER = r"[0-9]+\.[0-9]+\.[0-9]+"
DIGEST = r"[0-9a-f]{64}"
# Historical records, synthetic tests and frozen advisory history mention
# other versions on purpose and are not pins.
EXEMPT = (re.compile(r"(^|/)test-[^/]*$|_test\.go$|^docs/releases/|^tools/debian-vendor-history\.json$"),)
# The synthetic fixture generator names its own, separately qualified encoder.
EXEMPT_FAMILY = {("ffmpeg", "tools/generate-media-fixtures.py")}
# (manifest key, value transform, pattern). Group 1 of every match must equal
# the transformed manifest value.
PATTERNS = (
    ("go", None, r"\bgo(" + SEMVER + r")\b"),
    ("go", None, r"golang:(" + SEMVER + r")-"),
    ("go", None, r"go-version: '(" + SEMVER + r")'"),
    ("go", None, r"\bGo (" + SEMVER + r")\b"),
    ("go", None, r"Go toolchain is (" + SEMVER + r")\b"),
    ("govulncheck", None, r"govulncheck@(v" + SEMVER + r")"),
    ("govulncheck", None, r'^SCANNER = "(v' + SEMVER + r')"$'),
    ("govulncheck", None, r'go_scanner"\] == "(v' + SEMVER + r')"'),
    ("trivy", None, r"trivy/releases/download/(v" + SEMVER + r")/"),
    ("trivy", "plain", r"trivy_(" + SEMVER + r")_"),
    ("trivy", None, r'image_scanner"\] == "(v' + SEMVER + r')"'),
    ("buildkit", None, r"moby/buildkit:(v" + SEMVER + r"@sha256:[0-9a-f]{64})"),
    ("ffmpeg", None, r"ffmpeg-([0-9]+\.[0-9]+(?:\.[0-9]+)?)\.tar"),
    ("ffmpeg", None, r"\bFFmpeg ([0-9]+\.[0-9]+(?:\.[0-9]+)?)\b"),
    ("gcc_major", None, r"\bgcc-([0-9]+)\b"),
    ("gcc_major", None, r"\blibgcc-([0-9]+)-dev\b"),
    ("glibc", None, r"\b(2\.[0-9]+-[0-9]+\+deb[0-9]+u[0-9]+)\b"),
    ("runners.native_arm64", None, r"\b(ubuntu-[0-9]+\.[0-9]+-arm)\b"),
    ("runners.native_amd64|runners.standard", None, r"\b(ubuntu-[0-9]+\.[0-9]+)\b(?!-arm)"),
)
# Every family keeps at least these consumers, so a pin cannot silently
# disappear from the place that actually enforces it.
REQUIRED = {
    "go": (".github/workflows/validate.yaml", ".github/workflows/maintenance.yaml", "Dockerfile",
           "tools/debian-inputs.json"),
    "govulncheck": (".github/workflows/validate.yaml", "tools/go-vulndb.py", "tools/release-scan-evidence.py"),
    "trivy": ("tools/release-scan-evidence.py",),
    "buildkit": ("tools/decoder/qualify-native.sh",),
    "ffmpeg": ("tools/decoder/fetch-source.sh", "tools/decoder/verify-artifacts.py"),
    "gcc_major": ("tools/normal-native-inputs.py", "tools/release-sbom.py"),
    "glibc": ("tools/debian-security.py", "tools/debian-glibc-review.json"),
    "runners.native_arm64": (".github/workflows/validate.yaml", "tools/prepare-release.py"),
}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def load(text):
    pins = json.loads(text)
    require(type(pins) is dict and set(pins) == {
        "buildkit", "ffmpeg", "gcc_major", "glibc", "go", "go_sdk_sha256", "govulncheck",
        "runners", "trivy", "trivy_sha256"}, "toolchain manifest keys differ")
    for key, pattern in (("go", SEMVER), ("govulncheck", "v" + SEMVER), ("trivy", "v" + SEMVER),
                         ("buildkit", "v" + SEMVER + "@sha256:" + DIGEST),
                         ("ffmpeg", r"[0-9]+\.[0-9]+(?:\.[0-9]+)?"), ("gcc_major", r"[0-9]+"),
                         ("glibc", r"2\.[0-9]+-[0-9]+\+deb[0-9]+u[0-9]+")):
        require(type(pins[key]) is str and re.fullmatch(pattern, pins[key]), "invalid " + key + " pin")
    for key in ("go_sdk_sha256", "trivy_sha256"):
        require(type(pins[key]) is dict and set(pins[key]) == set(ARCHES)
                and all(type(v) is str and re.fullmatch(DIGEST, v) for v in pins[key].values()),
                "invalid " + key + " pin")
    runners = pins["runners"]
    require(type(runners) is dict and set(runners) == {"native_amd64", "native_arm64", "standard"}
            and all(type(v) is str and re.fullmatch(r"ubuntu-[0-9]+\.[0-9]+(-arm)?", v) for v in runners.values())
            and runners["native_arm64"] == runners["native_amd64"] + "-arm"
            and not runners["standard"].endswith("-arm"), "invalid runner pins")
    return pins


def lookup(pins, key):
    value = pins
    for part in key.split("."):
        require(type(value) is dict and part in value, "unknown pin " + key)
        value = value[part]
    return value


def expected(pins, key, transform):
    values = {lookup(pins, name) for name in key.split("|")}
    return {value[1:] for value in values} if transform == "plain" else values


def findings(pins, sources):
    """Return (stale literals, consumers seen per family)."""
    stale, seen = [], {}
    for path, text in sorted(sources.items()):
        if path == MANIFEST or any(rule.search(path) for rule in EXEMPT):
            continue
        for key, transform, pattern in PATTERNS:
            if (key, path) in EXEMPT_FAMILY:
                continue
            allowed = expected(pins, key, transform)
            for match in re.finditer(pattern, text, re.M):
                seen.setdefault(key, set()).add(path)
                if match.group(1) not in allowed:
                    line = text.count("\n", 0, match.start()) + 1
                    stale.append((path, line, key, match.group(1), sorted(allowed)))
    return stale, seen


def check(pins_text, sources):
    pins = load(pins_text)
    stale, seen = findings(pins, sources)
    require(not stale, "stale toolchain literals: " + "; ".join(
        f"{path}:{line} {key}={value} (manifest {', '.join(allowed)})" for path, line, key, value, allowed in stale))
    for key, paths in REQUIRED.items():
        missing = [path for path in paths if path not in seen.get(key, set())]
        require(not missing, f"missing {key} pin consumer: {', '.join(missing)}")
    return {key: pins[key] for key in ("go", "govulncheck", "trivy", "ffmpeg", "gcc_major", "glibc")}


def tracked(root):
    names = subprocess.check_output(["git", "-C", str(root), "ls-files", "-z"], timeout=30).split(b"\0")
    sources = {}
    for name in filter(None, names):
        path = root / name.decode()
        if path.is_file() and not path.is_symlink():
            try:
                sources[name.decode()] = path.read_text(encoding="utf-8")
            except UnicodeDecodeError:
                continue
    return sources


def update(old_text, root):
    """Rewrite every literal of each changed pin to the current manifest."""
    old, new = load(old_text), load((root / MANIFEST).read_text())
    changes = {}
    for key, transform, _ in PATTERNS:
        for name in key.split("|"):
            before, after = lookup(old, name), lookup(new, name)
            if before != after:
                if transform == "plain":
                    before, after = before[1:], after[1:]
                changes[before] = after
    sources = tracked(root)
    for path, text in sources.items():
        if path == MANIFEST or any(rule.search(path) for rule in EXEMPT):
            continue
        updated = text
        for key, transform, pattern in PATTERNS:
            if (key, path) in EXEMPT_FAMILY:
                continue
            updated = re.sub(pattern, lambda m: m.group(0).replace(m.group(1), changes.get(m.group(1), m.group(1))),
                             updated, flags=re.M)
        if updated != text:
            (root / path).write_text(updated, encoding="utf-8")
            print("updated", path)


def main(argv):
    if argv[:1] == ["--get"]:
        require(len(argv) in (2, 3), "usage: --get KEY [ROOT]")
        root = Path(argv[2]) if len(argv) == 3 else Path(__file__).resolve().parents[1]
        value = lookup(load((root / MANIFEST).read_text()), argv[1])
        require(type(value) is str, "pin is not a scalar")
        print(value)
        return
    if argv[:1] == ["--update"]:
        require(len(argv) in (2, 3), "usage: --update OLD-MANIFEST [ROOT]")
        root = Path(argv[2]) if len(argv) == 3 else Path(__file__).resolve().parents[1]
        update(Path(argv[1]).read_text(), root)
        argv = [str(root)]
    root = Path(argv[0]) if argv else Path(__file__).resolve().parents[1]
    result = check((root / MANIFEST).read_text(), tracked(root))
    print("Toolchain literals agree with the manifest: " + ", ".join(f"{k}={v}" for k, v in result.items()))


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        print("Toolchain pin consistency failed: " + str(error), file=sys.stderr)
        raise SystemExit(1) from None
