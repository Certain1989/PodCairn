#!/usr/bin/env python3
"""Check repository-local Markdown links/anchors and HTML href/src, offline.

Uses the tracked file inventory, not generated/untracked content. Supports the
repository's inline links, reference definitions, ATX headings, explicit HTML
anchors and fenced code blocks. Not a general Markdown renderer or URL checker.
"""
from collections import Counter
from html import unescape
from html.parser import HTMLParser
from pathlib import Path
import posixpath
import re
import subprocess
import sys
from urllib.parse import unquote, urlsplit

LINK = re.compile(r"\]\(\s*(?:<([^>\n]+)>|([^\s)]+))")
DEFINITION = re.compile(r"^\s{0,3}\[[^\]\n]+\]:\s*(?:<([^>\n]+)>|([^\s]+))", re.M)
HEADING = re.compile(r"^\s{0,3}#{1,6}\s+(.+?)\s*#*\s*$", re.M)
FENCE = re.compile(r"^\s{0,3}(`{3,}|~{3,})(.*)$")


class Markup(HTMLParser):
    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.links = []
        self.anchors = set()

    def handle_starttag(self, tag, attrs):
        for key, value in attrs:
            if value and key in ("href", "src"):
                self.links.append(value)
            if value and (key == "id" or (tag == "a" and key == "name")):
                self.anchors.add(value)


def prose(text):
    marker = None
    lines = []
    for line in text.splitlines():
        match = FENCE.match(line)
        if marker:
            if match and match[1][0] == marker[0] and len(match[1]) >= len(marker) and not match[2].strip():
                marker = None
        elif match:
            marker = match[1]
        else:
            lines.append(line)
    return "\n".join(lines)


def slug(text):
    text = re.sub(r"\[([^]]+)\]\([^)]*\)", r"\1", text)
    text = unescape(re.sub(r"<[^>]+>", "", text)).lower()
    return re.sub(r"[^\w -]", "", text).replace(" ", "-")


def references(text):
    body = prose(text)
    markup = Markup()
    markup.feed(body)
    links = markup.links + [m[0] or m[1] for pattern in (LINK, DEFINITION) for m in pattern.findall(body)]
    anchors = set(markup.anchors)
    counts = Counter()
    for heading in HEADING.findall(body):
        base = slug(heading)
        n = counts[base]
        candidate = base if n == 0 else f"{base}-{n}"
        while candidate in anchors:
            n += 1
            candidate = f"{base}-{n}"
        counts[base] = n + 1
        anchors.add(candidate)
    return links, anchors


def check(root):
    records = subprocess.check_output(["git", "ls-files", "-s", "-z"], cwd=root).split(b"\0")
    files = {}
    for record in filter(None, records):
        metadata, path = record.split(b"\t", 1)
        mode, _, stage = metadata.split()
        if stage != b"0":
            raise ValueError("unmerged documentation inventory")
        files[path.decode("utf-8")] = mode
    dirs = {str(parent) for path in files for parent in Path(path).parents}
    documents = {p: references((root / p).read_text(encoding="utf-8"))
                 for p, mode in files.items() if p.lower().endswith(".md") and mode == b"100644"}
    errors = []
    checked = 0
    for source, (links, _) in documents.items():
        for link in links:
            # External URLs are never fetched; exact external history is separate.
            url = urlsplit(unescape(link))
            if url.scheme or url.netloc:
                continue
            checked += 1
            path = unquote(url.path)
            fragment = unquote(url.fragment)
            target = (posixpath.normpath(posixpath.join(posixpath.dirname(source), path))
                      if path and not path.startswith("/") else posixpath.normpath(path.lstrip("/")) if path else source)
            if target not in dirs and (files.get(target) != b"100644"
                                       or not (root / target).is_file() or (root / target).is_symlink()):
                errors.append(f"{source}: missing or non-regular local target {link!r}")
            elif fragment and target in documents and fragment not in documents[target][1]:
                errors.append(f"{source}: missing Markdown anchor {link!r}")
            elif fragment and target in dirs:
                errors.append(f"{source}: anchor on directory {link!r}")
    return checked, errors


if __name__ == "__main__":
    root = Path(__file__).resolve().parents[1]
    try:
        checked, errors = check(root)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        sys.exit(f"Documentation check failed: {error}")
    for error in errors:
        print(error, file=sys.stderr)
    print(f"Checked {checked} local documentation references; {len(errors)} errors")
    sys.exit(bool(errors))
