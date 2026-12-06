#!/usr/bin/env python3
"""Conservatively classify exact event commit trees; never infer from filenames alone."""
import re
import subprocess
import sys

# Release notes, bundled notices, build inputs, tests and unknown paths are
# intentionally excluded. New/deleted paths and mode changes require full CI.
DOCUMENTATION = {
    b"README.md", b"DEVELOPMENT.md", b"AGENTS.md", b"CLAUDE.md",
    b"docs/maintenance.md", b"docs/operator-guide.md",
    b"docs/screenshots/activity.png", b"docs/screenshots/archive-explorer.png",
    b"docs/screenshots/associated-material.png", b"docs/screenshots/catalogue-backups.png",
    b"docs/screenshots/catalogue.png", b"docs/screenshots/private-rss.png",
}


def git(*args):
    return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL, timeout=30)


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
    for metadata, path in zip(fields[::2], fields[1::2]):
        if path not in DOCUMENTATION or not re.fullmatch(
                rb":100644 100644 [0-9a-f]{40} [0-9a-f]{40} M", metadata):
            return "full"
    return "documentation"


if __name__ == "__main__":
    print(classify(*sys.argv[1:]))
