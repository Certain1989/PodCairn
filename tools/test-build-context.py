"""Check the narrow production Docker inputs and tracked go:embed inventory."""
from pathlib import Path, PurePosixPath
import re
import subprocess
import unittest

ROOT = Path(__file__).resolve().parents[1]
PREFIX = "pkg/podcairn/"
# These are the only top-level files and directories admitted to the context.
RULES = ["**", "!Dockerfile", "!go.mod", "!go.sum", "!main.go", "!LICENSE",
         "!THIRD_PARTY_NOTICES.md", "!pkg/", "!pkg/podcairn/", "!pkg/podcairn/*.go",
         "!pkg/podcairn/VERSION", "!pkg/podcairn/catalogue_v*.sql", "pkg/podcairn/*_test.go",
         "!pkg/podcairn/static/", "!pkg/podcairn/static/**", "!pkg/podcairn/templates/",
         "!pkg/podcairn/templates/**", "!tools/", "tools/**", "!tools/patch-builder.sh", "!tools/builder-apks.lock", "!tools/builder-fingerprint.sh",
         "!tools/decoder/", "!tools/decoder/apks.lock", "!tools/decoder/lock.awk",
         "!tools/decoder/provision.sh", "!tools/decoder/fetch-apk.sh", "!tools/decoder/fetch-source.sh", "!tools/decoder/build.sh",
         "!tools/decoder/ffmpeg.patch", "!tools/decoder/sandbox.h", "!tools/decoder/sandbox-test.c", "!tools/decoder/descriptor-test.c", "!tools/decoder/native-notices.lock", "!tools/decoder/native-inputs.lock", "!tools/decoder/native-inputs.sh"]
TOP = {rule[1:] for rule in RULES if rule.startswith("!") and not rule.endswith("/") and "*" not in rule}
SCHEMA = re.compile(r"catalogue_v[0-9]+\.sql\Z")


def admitted(path):
    if path in TOP:
        return True
    if not path.startswith(PREFIX):
        return False
    relative = path[len(PREFIX):]
    if "/" not in relative:
        return (relative.endswith(".go") and not relative.endswith("_test.go")) or bool(SCHEMA.fullmatch(relative))
    return relative.startswith(("static/", "templates/"))


def check_embeds(patterns, files):
    schemas = set()
    for pattern in patterns:
        if SCHEMA.fullmatch(pattern):
            schemas.add(pattern)
        elif pattern not in ("VERSION", "static/*", "templates/*"):
            raise ValueError(f"new go:embed pattern needs production-context review: {pattern}")
        if pattern.endswith("/*"):
            if not any(path.startswith(pattern[:-1]) and "/" not in path[len(pattern)-1:] for path in files):
                raise ValueError(f"missing embedded directory input: {pattern}")
        elif pattern not in files:
            raise ValueError(f"missing embedded file: {pattern}")
    if schemas != {path for path in files if SCHEMA.fullmatch(path)}:
        raise ValueError("unreferenced or missing schema input")


class Context(unittest.TestCase):
    def test_exact_rules_and_copy(self):
        rules = [line.strip() for line in (ROOT / ".dockerignore").read_text().splitlines()
                 if line.strip() and not line.startswith("#")]
        self.assertEqual(rules, RULES)
        dockerfile = (ROOT / "Dockerfile").read_text()
        self.assertIn("COPY --from=builder /tmp/podcairn-runtime-passwd /etc/passwd\n", dockerfile)
        self.assertNotIn("COPY --from=builder /etc/passwd", dockerfile)
        copies = [line for line in dockerfile.splitlines() if line.startswith("COPY ") and not line.startswith("COPY --from=")]
        self.assertEqual(copies, ["COPY tools/patch-builder.sh tools/builder-apks.lock tools/builder-fingerprint.sh /tmp/", "COPY tools/decoder/fetch-apk.sh /tmp/decoder/fetch-apk.sh", "COPY LICENSE ./",
                                 "COPY tools/decoder/apks.lock tools/decoder/lock.awk tools/decoder/provision.sh tools/decoder/fetch-apk.sh tools/decoder/fetch-source.sh tools/decoder/build.sh tools/decoder/ffmpeg.patch tools/decoder/sandbox.h tools/decoder/sandbox-test.c tools/decoder/descriptor-test.c tools/decoder/native-notices.lock tools/decoder/native-inputs.lock tools/decoder/native-inputs.sh ./tools/decoder/",
                                 "COPY go.mod go.sum ./",
                                 "COPY main.go ./", "COPY pkg/podcairn/*.go pkg/podcairn/VERSION ./pkg/podcairn/",
                                 "COPY pkg/podcairn/catalogue_v*.sql ./pkg/podcairn/",
                                 "COPY pkg/podcairn/static/ ./pkg/podcairn/static/", "COPY pkg/podcairn/templates/ ./pkg/podcairn/templates/",
                                 "COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/"])

    def test_tracked_embeds(self):
        records = subprocess.check_output(["git", "ls-files", "-s", "-z"], cwd=ROOT).decode().split("\0")
        files = set()
        patterns = []
        for record in filter(None, records):
            meta, path = record.split("\t", 1)
            mode, _, stage = meta.split()
            self.assertEqual(stage, "0")
            if path.startswith(PREFIX + "catalogue_v") and path.endswith(".sql"):
                self.assertTrue(SCHEMA.fullmatch(PurePosixPath(path).name), f"unexpected schema filename {path}")
            if not admitted(path):
                continue
            self.assertEqual(mode, "100644", f"unexpected production input type {path}")
            if path.startswith(PREFIX):
                relative = path[len(PREFIX):]
                files.add(relative)
                if relative.endswith(".go") and "/" not in relative:
                    patterns.extend(re.findall(r"^//go:embed (.+)$", (ROOT / path).read_text(), re.M))
        check_embeds(patterns, files)
        self.assertTrue({"VERSION", "static/*", "templates/*"} <= set(patterns))

    def test_positive_future_schema_and_exclusions(self):
        for name in ("catalogue_v14.sql", "catalogue_v100.sql", "VERSION", "static/a.js", "templates/a.html", "archive.go"):
            self.assertTrue(admitted(PREFIX + name))
        for name in ("catalogue_test.go", "testdata/audio.mp3", "fixture.sql", "catalogue_v-private.sql", "config.sqlite", "private.xml"):
            self.assertFalse(admitted(PREFIX + name))
        for path in (".git/config", "docs/private.md", "tools/test.go", "media/episode.mp3", "config/private.json"):
            self.assertFalse(admitted(path))
        check_embeds(["catalogue_v100.sql"], {"catalogue_v100.sql"})
        for patterns, files in ((["catalogue_v100.sql"], set()), ([], {"catalogue_v100.sql"}), (["testdata/*"], {"testdata/a"})):
            with self.assertRaises(ValueError):
                check_embeds(patterns, files)


if __name__ == "__main__":
    unittest.main()
