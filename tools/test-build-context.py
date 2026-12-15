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
         "!tools/decoder/ffmpeg.patch", "!tools/decoder/sandbox.h", "!tools/decoder/sandbox-test.c", "!tools/decoder/descriptor-test.c", "!tools/decoder/native-notices.lock", "!tools/decoder/native-inputs.lock", "!tools/decoder/native-inputs.sh", "!tools/decoder/Dockerfile.component"]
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
        component_dockerfile = (ROOT / "tools/decoder/Dockerfile.component").read_text()
        self.assertIn("COPY --from=builder /tmp/podcairn-runtime-passwd /etc/passwd\n", dockerfile)
        self.assertNotIn("COPY --from=builder /etc/passwd", dockerfile)
        self.assertNotIn("decoder-builder", dockerfile)
        copies = [line for line in dockerfile.splitlines() if line.startswith("COPY ") and not line.startswith("COPY --from=")]
        self.assertEqual(copies, ["COPY tools/patch-builder.sh tools/builder-apks.lock tools/builder-fingerprint.sh /tmp/",
                                 "COPY tools/decoder/fetch-apk.sh /tmp/decoder/fetch-apk.sh",
                                 "COPY go.mod go.sum ./",
                                 "COPY main.go ./", "COPY pkg/podcairn/*.go pkg/podcairn/VERSION ./pkg/podcairn/",
                                 "COPY pkg/podcairn/catalogue_v*.sql ./pkg/podcairn/",
                                 "COPY pkg/podcairn/static/ ./pkg/podcairn/static/", "COPY pkg/podcairn/templates/ ./pkg/podcairn/templates/",
                                 "COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/"])
        self.assertIn("FROM builder-base AS decoder-builder", component_dockerfile)
        self.assertIn("RUN --network=none sh tools/decoder/build.sh", component_dockerfile)
        self.assertIn("FROM scratch AS decoder-artifacts", component_dockerfile)

    def test_decoder_recipe_copies_have_stage_inputs(self):
        # Builder-base puts these files in /tmp and removes two of them.
        # Corresponding-source collection uses paths relative to /src instead.
        dockerfile = (ROOT / "tools/decoder/Dockerfile.component").read_text()
        stage = dockerfile.split("FROM builder-base AS decoder-builder\n", 1)[1].split("\nFROM ", 1)[0]
        self.assertIn("WORKDIR /src\n", stage)
        staged = set()
        for line in stage.splitlines():
            if not line.startswith("COPY "):
                continue
            *sources, dest = line.split()[1:]
            for source in sources:
                self.assertTrue(admitted(source), source)
                self.assertTrue((ROOT / source).is_file(), source)
                target = PurePosixPath(dest) / PurePosixPath(source).name if dest.endswith("/") else PurePosixPath(dest)
                staged.add(target.as_posix())
        collected = set()
        for command in re.findall(r"\bcp (tools/[^&]+?) /decoder/corresponding-source/tools/(?:decoder/)?(?= &&|$)", stage):
            collected.update(command.split())
        self.assertTrue({"tools/patch-builder.sh", "tools/builder-apks.lock", "tools/builder-fingerprint.sh"} <= collected)
        self.assertFalse(collected - staged, f"recipe inputs absent from decoder stage: {sorted(collected - staged)}")
        verify = __import__("runpy").run_path(str(ROOT / "tools/decoder/verify-artifacts.py"))
        component = __import__("runpy").run_path(str(ROOT / "tools/decoder/component.py"))
        expected = set(verify["RECIPE"])
        docker_copy = {PurePosixPath(source).name for line in stage.splitlines()
                       if line.startswith("COPY ") for source in line.split()[1:-1]}
        expected_context = {PurePosixPath(name).name for name in expected} | {
            PurePosixPath(name).name for name in verify["BUILDER_RECIPE"]} | {"LICENSE"}
        self.assertEqual(docker_copy, expected_context,
                         "decoder Docker COPY closure differs from recipe and source export inventory")
        exported = {name for name in collected if name.startswith("tools/decoder/")} | {
            "tools/decoder/build.sh", "tools/decoder/ffmpeg.patch", "tools/decoder/sandbox.h"}
        self.assertEqual(exported, {"tools/decoder/" + name for name in expected},
                         "decoder source archive collection differs from verified recipe")
        self.assertEqual({name for name in collected if name.startswith("tools/") and
                          not name.startswith("tools/decoder/")}, set(verify["BUILDER_RECIPE"]),
                         "builder source archive collection differs from verified recipe")
        self.assertIn("tools/decoder/sandbox-test.c", exported)
        self.assertIn("tools/decoder/descriptor-test.c", exported)
        self.assertIn("LICENSE", component["RECIPE_FILES"])
        self.assertIn(".dockerignore", component["RECIPE_FILES"])
        self.assertNotIn("tools/test-build-context.py", component["QUALIFICATION_FILES"])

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

    def test_native_component_workflow_builds_before_app_assembly(self):
        workflow = (ROOT / ".github/workflows/validate.yaml").read_text()
        readback_script = (ROOT / "tools/decoder/verify-component-image.sh").read_text()
        native = workflow.split("  qualification:\n", 1)[1].split("  maintenance-incident:\n", 1)[0]
        candidate = workflow.split("  candidate:\n", 1)[1].split("  image-smoke:\n", 1)[0]
        self.assertIn("arch: amd64", native)
        self.assertIn("arch: arm64", native)
        self.assertIn('bash tools/decoder/qualify-native.sh "$RUNNER_TEMP/native-qualified"', native)
        source_upload = native.index("id: ffmpeg-source-upload")
        redistributable = native.index("Require native redistribution and scan admission")
        native_binary_upload = native.index("name: native-oci-${{ matrix.arch }}")
        self.assertLess(source_upload, redistributable)
        self.assertLess(redistributable, native_binary_upload)
        self.assertIn("component.py create", candidate)
        self.assertIn('--native-producer "$RUNNER_TEMP/native/$arch"', candidate)
        self.assertIn("component.py verify", candidate)
        build_image = candidate.index("build-component-image.sh")
        readback = candidate.index("verify-component-image.sh")
        self.assertIn("name: decoder-components-${{ steps.build.outputs.revision }}", candidate)
        upload = candidate.index("name: decoder-components-${{ steps.build.outputs.revision }}")
        self.assertLess(build_image, readback)
        self.assertLess(readback, upload)
        producer = (ROOT / "tools/decoder/build-component-image.sh").read_text()
        qualifier = (ROOT / "tools/decoder/qualify-native.sh").read_text()
        self.assertIn("--driver docker-container", producer)
        pin = r"--driver-opt image=(moby/buildkit:v[0-9.]+@sha256:[a-f0-9]{64})"
        self.assertEqual(re.findall(pin, producer), re.findall(pin, qualifier))
        self.assertEqual(len(re.findall(pin, producer)), 1)
        self.assertIn('docker buildx build --builder "$builder" --platform "linux/$platform"', producer)
        self.assertIn('docker buildx rm "$builder"', producer)
        self.assertIn('skopeo --override-os linux --override-arch "$platform" copy "oci-archive:$archive" "docker-daemon:$image"', readback_script)
        for consumer in (readback_script, (ROOT / "tools/decoder/build-application.sh").read_text()):
            self.assertIn('docker image save --platform "linux/$platform" "$image_id"', consumer)
            self.assertIn('component-consumer.py extract-image-layer', consumer)
            if consumer == readback_script:
                self.assertIn('component-consumer.py verify-rootfs', consumer)
            else:
                self.assertIn('component-consumer.py stage-rootfs', consumer)
            if consumer == readback_script:
                self.assertNotIn('docker create', consumer)
            self.assertNotIn('docker export', consumer)
        self.assertIn('cmp "$package/podcairn-ffmpeg"', readback_script)
        self.assertIn('diff -r --no-dereference "$package/notices"', readback_script)
        self.assertNotIn("docker push", workflow)
        self.assertNotIn("docker push", readback_script)
        self.assertNotIn("podman push", workflow)

    def test_pre_admission_and_admitted_application_routes_are_separate(self):
        workflow = (ROOT / ".github/workflows/validate.yaml").read_text()
        route = (ROOT / "tools/decoder/qualification-route.py").read_text()
        application = workflow.split("  application-qualification:\n", 1)[1].split("  source-check:\n", 1)[0]
        native = workflow.split("  qualification:\n", 1)[1].split("  maintenance-incident:\n", 1)[0]
        candidate = workflow.split("  candidate:\n", 1)[1].split("  image-smoke:\n", 1)[0]
        check = workflow.split("  check:\n", 1)[1].split("  deep:\n", 1)[0]
        self.assertIn("qualification-route.py --base", workflow)
        self.assertIn('return "pre-admission-component"', route)
        self.assertIn("load_component().identity_digests", route)
        self.assertIn("needs.classify.outputs.qualification-path == 'application'", application)
        self.assertIn('build-application.sh "$ARCH"', application)
        self.assertIn("component-consumer.py resolve", (ROOT / "tools/decoder/build-application.sh").read_text())
        build_step = application.split("Build app from admitted component", 1)[1].split("- uses: actions/upload-artifact", 1)[0]
        self.assertIn('mkdir -p "$RUNNER_TEMP/application-qualified"', build_step)
        self.assertNotIn('mkdir -p "$RUNNER_TEMP/test-decoder"', build_step)
        self.assertNotIn("qualify-native.sh", application)
        self.assertIn("qualification-path == 'pre-admission-component'", native)
        self.assertIn("qualification-path == 'component-refresh'", native)
        self.assertIn("qualification-path == 'application'", candidate)
        self.assertIn("verify-consumed", candidate)
        self.assertIn("--decoder-component admitted", workflow)
        self.assertIn("Pre-admission component construction and candidate checks only", check)
        self.assertNotIn("decoder compilation was skipped", check.split("else", 1)[1])

    def test_local_archive_data_stays_outside_strict_build_context(self):
        taskfile = (ROOT / "Taskfile.yaml").read_text()
        self.assertIn("LOCAL_ARCHIVE_DIR", taskfile)
        self.assertIn('printf "%s/podcairn-dev" "${XDG_STATE_HOME:-$HOME/.local/state}"', taskfile)
        self.assertNotIn("./temp/config", taskfile)
        self.assertNotIn("./temp/media", taskfile)
        self.assertIn("podcairn-dev", (ROOT / "README.md").read_text())
        builder = (ROOT / "tools/decoder/build-application.sh").read_text()
        self.assertNotIn("existing_image", builder)
        self.assertIn("--tag \"$image_tag\" --load", builder)
        self.assertNotIn(r'\"org.', builder)


if __name__ == "__main__":
    unittest.main()
