#!/usr/bin/env python3
"""Check repository-local Markdown links/anchors and HTML href/src, offline.

Uses the tracked file inventory, not generated/untracked content. Supports the
repository's inline links, reference definitions (including ordinary quote/list
containers), ATX headings and explicit HTML anchors. Ignores top-level fenced
examples, single-line code spans, closed HTML comments and escaped brackets.
Use fenced blocks for multiline examples. Not a general Markdown renderer or
external URL checker.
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

LINK = re.compile(r"\(\s*(?:<([^>\n]+)>|([^\s)]+))")
BRACKET = re.compile(r"\[|\]|\n[ \t]*\n")
DEFINITION = re.compile(r"^[ \t]*\[[^\]\n]+\]:\s*(?:<([^>\n]+)>|([^\s]+))", re.M)
CONTAINER = re.compile(r"^[ \t]*(?:>[ \t]?|(?:[-+*]|[0-9]{1,9}[.)])[ \t]+)")
LITERAL = re.compile(r"^ {0,3}(?:(?P<ticks>`{3,})(?!`)[^`\n]*|(?P<tildes>~{3,})(?!~)[^\n]*)$"
                     r"|<!--|`+|\\[\\`\[\]]", re.M)
HEADING = re.compile(r"^\s{0,3}#{1,6}\s+(.+?)\s*#*\s*$", re.M)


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


def without_containers(line):
    """Expose ordinary quote/list reference definitions and continuation lines."""
    while match := CONTAINER.match(line):
        line = line[match.end():]
    return line


def literal_views(body):
    """Mask literal examples for links; retain code text in heading slugs."""
    links = list(body)
    headings = list(body)
    offset = 0
    while match := LITERAL.search(body, offset):
        start, end = match.span()
        token = match[0]
        fence = match["ticks"] or match["tildes"]
        if fence:
            closing = re.compile(r"^ {0,3}" + fence[0] + r"{" + str(len(fence)) + r",}[ \t]*$", re.M)
            close = closing.search(body, end)
            end = close.end() if close else len(body)
        elif token == "<!--":
            close = body.find("-->", end)
            if close == -1:
                offset = end
                continue
            end = close + 3
        elif token.startswith("`"):
            # Never hide a later paragraph because a code delimiter is unmatched.
            line_end = body.find("\n", end)
            if line_end == -1:
                line_end = len(body)
            closing = re.search(r"(?<!`)" + token + r"(?!`)", body[end:line_end])
            if closing is None:
                offset = end
                continue
            end += closing.end()
        masked = ["\n" if char == "\n" else " " for char in body[start:end]]
        links[start:end] = masked
        if fence or token == "<!--":
            headings[start:end] = masked
        offset = end
    return "".join(links), "".join(headings)


def inline_links(body):
    """Require an opening bracket, including nested or multiline labels."""
    depth = 0
    for match in BRACKET.finditer(body):
        if match[0] == "[":
            depth += 1
        elif match[0] == "]":
            if depth:
                depth -= 1
                if target := LINK.match(body, match.end()):
                    yield target[1] or target[2]
        else:
            depth = 0


def slug(text):
    text = re.sub(r"\[([^]]+)\]\([^)]*\)", r"\1", text)
    text = unescape(re.sub(r"<[^>]+>", "", text)).lower()
    return re.sub(r"[^\w -]", "", text).replace(" ", "-")


def references(text):
    body, headings = literal_views(text)
    markup = Markup()
    markup.feed(body)
    definitions = "\n".join(without_containers(line) for line in body.splitlines())
    links = markup.links + list(inline_links(body))
    links += [m[0] or m[1] for m in DEFINITION.findall(definitions)]
    anchors = set(markup.anchors)
    counts = Counter()
    for heading in HEADING.findall(headings):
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
