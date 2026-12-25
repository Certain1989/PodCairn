#!/usr/bin/env python3
"""Conservatively classify exact event commit trees; never infer from filenames alone."""
import json
import re
import subprocess
import sys

# Stable entry points may change content, but not disappear or change type.
# Only the dedicated, non-runtime guide and screenshot namespaces admit
# additions/deletions (including both endpoints of a rename). No release
# notes, licence/notice inputs, embedded resources or arbitrary file types.
DOCUMENTATION = {
    b"README.md", b"DEVELOPMENT.md", b"AGENTS.md",
    b"docs/maintenance.md", b"docs/operator-guide.md",
}
GUIDE = re.compile(rb"docs/guides/[a-z0-9]+(?:-[a-z0-9]+)*\.md")
SCREENSHOT = re.compile(rb"docs/screenshots/[a-z0-9]+(?:-[a-z0-9]+)*\.png")
# Reserve names associated with legal notices even in documentation namespaces.
LEGAL = re.compile(rb"(?:^|-)(?:licen[cs]es?|notices?|copyright|attribution|copying|legal|third-party)(?:-|\.|$)")
RECORD = re.compile(rb":([0-7]{6}) ([0-7]{6}) ([0-9a-f]{40}) ([0-9a-f]{40}) ([AMD])")
ZERO = b"0" * 40
# Recorded fingerprints of reviewed vendor advisories. Nothing else in that
# file may change on the short route: the native build reads other parts of it.
ADVISORIES = b"tools/build-runtime-review.json"
ADVISORY = re.compile(r"GHSA-(?:[0-9a-z]{4}-){2}[0-9a-z]{4}")
FINGERPRINT = re.compile(r"[0-9a-f]{64}")


def git(*args):
    return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL, timeout=30)


def documentation_change(metadata, path):
    match = RECORD.fullmatch(metadata)
    if not match:
        return False
    old, new, old_sha, new_sha, status = match.groups()
    structural = bool(GUIDE.fullmatch(path) or SCREENSHOT.fullmatch(path))
    if structural and LEGAL.search(path.rsplit(b"/", 1)[-1]):
        return False
    if not structural and path not in DOCUMENTATION:
        return False
    if status == b"M":
        return old == new == b"100644" and old_sha != ZERO and new_sha != ZERO and old_sha != new_sha
    if not structural:
        return False
    if status == b"A":
        return old == b"000000" and new == b"100644" and old_sha == ZERO and new_sha != ZERO
    return old == b"100644" and new == b"000000" and old_sha != ZERO and new_sha == ZERO


def unique(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("duplicate key")
    return result


def split_advisories(data):
    """The advisory fingerprints of a review record, and everything else in it."""
    record = json.loads(data, object_pairs_hook=unique)
    fingerprints = {vendor: entry.pop("advisories") for vendor, entry in record["vendors"].items()}
    for entries in fingerprints.values():
        if type(entries) is not dict or not all(
                ADVISORY.fullmatch(name) and type(value) is str and FINGERPRINT.fullmatch(value)
                for name, value in entries.items()):
            raise ValueError("invalid advisory fingerprint")
    # Text keeps distinctions that Python equality drops, such as 1 and true.
    return fingerprints, json.dumps(record)


def advisory_change(metadata, path):
    match = RECORD.fullmatch(metadata)
    if not match or path != ADVISORIES or match[1] != b"100644" or match[2] != b"100644" or match[5] != b"M":
        return False
    try:
        old, new = (split_advisories(git("cat-file", "blob", sha.decode("ascii"))) for sha in (match[3], match[4]))
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError, AttributeError, RecursionError):
        return False
    return old[1] == new[1] and old[0] != new[0]


def classify(event, base, head):
    if event not in ("push", "pull_request") or not all(
            re.fullmatch(r"[0-9a-f]{40}", sha) and sha != "0" * 40 for sha in (base, head)):
        return "full"
    try:
        if git("rev-parse", "--verify", "HEAD").strip() != head.encode("ascii"):
            return "full"
        # A stale PR, unavailable object or rewritten history is not proof of
        # a documentation-only change. Compare endpoints, not a capped API list.
        git("merge-base", "--is-ancestor", base, head)
        raw = git("diff", "--raw", "--no-abbrev", "--no-renames", "--no-ext-diff",
                  "--no-textconv", "--ignore-submodules=none", "-z", base, head, "--")
    except (OSError, subprocess.SubprocessError):
        return "full"
    if not raw or not raw.endswith(b"\0"):
        return "full"
    fields = raw[:-1].split(b"\0")
    if len(fields) % 2:
        return "full"
    # Only a pull request takes the short route; main is always qualified in full.
    if event == "pull_request" and len(fields) == 2 and advisory_change(*fields):
        return "advisory"
    for metadata, path in zip(fields[::2], fields[1::2]):
        if not documentation_change(metadata, path):
            return "full"
    return "documentation"


if __name__ == "__main__":
    print(classify(*sys.argv[1:]))
