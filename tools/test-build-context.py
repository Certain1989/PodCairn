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
         "!pkg/podcairn/templates/**", "!tools/", "tools/**", "!tools/decoder/",
         "!tools/decoder/build.sh", "!tools/decoder/ffmpeg.patch", "!tools/decoder/sandbox.h",
         "!tools/decoder/sandbox-test.c", "!tools/decoder/descriptor-test.c",
         "!tools/decoder/relink-glibc.sh", "!tools/decoder/RECIPIENT-REBUILD.md",
         "!tools/debian-inputs.json", "!tools/debian-inputs.py", "!tools/debian-inventory.py",
         "!tools/debian-provision.sh", "!tools/debian-link-inputs.sh", "!tools/debian-source-material.sh"]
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
        self.assertIn("FROM debian-builder AS builder\n", dockerfile)
        copies = [line for line in dockerfile.splitlines() if line.startswith("COPY ") and not line.startswith("COPY --from=")]
        self.assertEqual(copies, ["COPY tools/debian-provision.sh /debian-provision.sh",
                                 "COPY go.mod go.sum ./",
                                 "COPY main.go ./", "COPY pkg/podcairn/*.go pkg/podcairn/VERSION ./pkg/podcairn/",
                                 "COPY pkg/podcairn/catalogue_v*.sql ./pkg/podcairn/",
                                 "COPY pkg/podcairn/static/ ./pkg/podcairn/static/", "COPY pkg/podcairn/templates/ ./pkg/podcairn/templates/",
                                 "COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/",
                                 "COPY --chmod=0555 --from=decoder-runtime /podcairn-ffmpeg /podcairn-ffmpeg"])

    def test_admitted_tools_are_exactly_the_copied_build_inputs(self):
        copied = set()
        for file in ("Dockerfile", "tools/decoder/Dockerfile.native"):
            for line in (ROOT / file).read_text().splitlines():
                if line.startswith("COPY ") and not line.startswith("COPY --from="):
                    for source in line.split()[1:-1]:
                        if source.startswith("tools/"):
                            self.assertTrue(admitted(source), source)
                            self.assertTrue((ROOT / source).is_file(), source)
                            copied.add(source)
        self.assertEqual(copied, {path for path in TOP if path.startswith("tools/")})

    def test_debian_stages_share_authenticated_inputs(self):
        for file, role in (("Dockerfile", "go"), ("tools/decoder/Dockerfile.native", "native")):
            text = (ROOT / file).read_text()
            self.assertIn("COPY --from=debian-inputs /snapshot.sources /inrelease.sha256 /keyring.sha256 /inputs/", text)
            self.assertIn(f"RUN --mount=type=secret,id=snapshot-ca,required=true,mode=0444 bash /debian-provision.sh fetch {role}", text)
            self.assertIn(f"RUN --network=none bash /debian-provision.sh install {role}", text)
        dockerfile = (ROOT / "Dockerfile").read_text()
        self.assertIn("FROM ${DEBIAN_GO_BASE} AS debian-sdk\nFROM ${DEBIAN_BASE} AS debian-builder\n", dockerfile)
        self.assertIn("COPY --from=debian-sdk /usr/local/go/ /usr/local/go/\n", dockerfile)
        self.assertNotIn("FROM ${DEBIAN_GO_BASE} AS debian-builder", dockerfile)
        self.assertEqual([line for line in dockerfile.splitlines() if line.startswith("COPY --from=debian-sdk ")],
                         ["COPY --from=debian-sdk /usr/local/go/ /usr/local/go/"])
        self.assertIn("GOVCS=*:off", dockerfile)
        native = (ROOT / "tools/decoder/Dockerfile.native").read_text()
        self.assertIn("/decoder --static-pie", native)
        self.assertIn("FROM scratch AS debian-decoder-artifacts", native)
        self.assertIn("RUN --network=none bash tools/debian-source-material.sh", native)
        local = (ROOT / "tools/decoder/qualify-native.sh").read_text()
        self.assertIn("--target debian-decoder-artifacts", local)
        self.assertFalse((ROOT / "tools/debian-probe.sh").exists())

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

    def test_native_artifact_flows_to_application_in_same_run(self):
        workflow = (ROOT / ".github/workflows/validate.yaml").read_text()
        producer = workflow.split("  native-amd64:\n", 1)[1].split("\n  native-arm64:", 1)[0]
        arm = workflow.split("  native-arm64:\n", 1)[1].split("\n  qualification:", 1)[0]
        admission = workflow.split("  qualification:\n", 1)[1].split("\n  weekly-security:", 1)[0]
        candidate = workflow.split("  candidate:\n", 1)[1].split("\n  image-smoke:", 1)[0]
        self.assertIn("ARCH: amd64", producer)
        self.assertIn("ARCH: arm64", arm)
        self.assertIn("steps: *native-steps", arm)
        self.assertIn("tools/normal-build-workspace.py", producer)
        self.assertLess(producer.index("actions/download-artifact@"), producer.index("normal-build-workspace.py"))
        self.assertIn("needs: [classify, native-amd64, native-arm64]", admission)
        self.assertIn("tools/native-controller.py", admission)
        self.assertIn("tools/native-assembly.py", candidate)
        self.assertIn("needs.qualification.outputs.authority-digest", candidate)
        self.assertIn("candidate-oci-${{ steps.build.outputs.revision }}", candidate)
        for obsolete in ("application-qualification:", "qualification-route.py", "component_refresh",
                         "application-handoff.py", "decoder-components-"):
            self.assertNotIn(obsolete, workflow)
        self.assertNotIn("docker push", workflow)

    def test_local_archive_data_stays_outside_strict_build_context(self):
        taskfile = (ROOT / "Taskfile.yaml").read_text()
        self.assertIn("LOCAL_ARCHIVE_DIR", taskfile)
        self.assertIn('printf "%s/podcairn-dev" "${XDG_STATE_HOME:-$HOME/.local/state}"', taskfile)
        self.assertNotIn("./temp/config", taskfile)
        self.assertNotIn("./temp/media", taskfile)
        # Any page may say so: moving the text is a documentation change only.
        pages = [ROOT / "README.md", ROOT / "DEVELOPMENT.md", *sorted((ROOT / "docs").rglob("*.md"))]
        self.assertTrue(any("podcairn-dev" in page.read_text() for page in pages))
        builder = (ROOT / "tools/decoder/build-local.sh").read_text()
        self.assertIn("qualify-native.sh", builder)
        self.assertIn("refusing to overwrite", builder)
        self.assertIn("fetch-source.sh", builder)



class DecoderNotice(unittest.TestCase):
    def test_notice_describes_the_shipped_native_route(self):
        import runpy
        root = Path(__file__).resolve().parent
        notices = (root.parent / "THIRD_PARTY_NOTICES.md").read_text(encoding="utf-8")
        section = notices.split("## Standalone audio validation executable", 1)[1].split("\n## ", 1)[0]
        layer = runpy.run_path(str(root / "runtime-layer.py"))
        self.assertNotIn("musl", section)
        self.assertIn("glibc", section)
        self.assertIn("ffmpeg-<arch>-source.tar.gz", section)
        for name in layer["PROOF"]["DEBIAN_NOTICES"]:
            shown = name.removesuffix(".copyright")
            self.assertIn(shown, section, name)


if __name__ == "__main__":
    unittest.main()
