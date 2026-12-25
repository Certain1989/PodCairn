"""Exercise the classifier against actual disposable Git histories."""
import copy
import json
import os
from pathlib import Path
import runpy
import subprocess
import tempfile
import textwrap
import unittest
from unittest.mock import patch

CLASSIFIER = Path(__file__).resolve().with_name("qualification-mode.py")
classify = runpy.run_path(str(CLASSIFIER))["classify"]
CLASSIFIER_SOURCE = CLASSIFIER.read_text()
CHECKER_SOURCE = CLASSIFIER.with_name("check-documentation.py").read_text()
WORKFLOW = (CLASSIFIER.parent.parent / ".github/workflows/validate.yaml").read_text()
CLASSIFY_SCRIPT = textwrap.dedent(WORKFLOW.split("      - name: Determine exact revision qualification\n", 1)[1]
                                  .split("  source-check:\n", 1)[0].split("        run: |\n", 1)[1]
                                  .split('        if [[ "$mode" == full ]]; then', 1)[0])


class QualificationMode(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.old = Path.cwd()
        os.chdir(self.tmp.name)
        self.addCleanup(os.chdir, self.old)
        self.git("init", "-q")
        self.git("config", "user.name", "Synthetic Test")
        self.git("config", "user.email", "test@example.invalid")
        self.git("config", "core.filemode", "true")
        for path in ("README.md", "docs/operator-guide.md", "docs/screenshots/activity.png",
                     "docs/releases/v1.0.0.md", "THIRD_PARTY_NOTICES.md", "main.go",
                     "pkg/podcairn/static/style.css", ".github/workflows/validate.yaml"):
            self.write(path, "before\n")
        self.write("tools/qualification-mode.py", CLASSIFIER_SOURCE)
        self.write("tools/check-documentation.py", CHECKER_SOURCE)
        self.base = self.commit()

    def git(self, *args):
        return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL).decode().strip()

    def write(self, name, value):
        path = Path(name)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(value)

    def commit(self):
        self.git("add", "-A")
        self.git("commit", "-qm", "Synthetic change")
        return self.git("rev-parse", "HEAD")

    def test_only_documentation(self):
        self.write("README.md", "after\n")
        self.commit()
        self.write("docs/screenshots/activity.png", "new synthetic image\n")
        head = self.commit()
        for event in ("push", "pull_request"):
            self.assertEqual(classify(event, self.base, head), "documentation")
        for event in ("schedule", "workflow_dispatch", "unknown"):
            self.assertEqual(classify(event, self.base, head), "full")
        for base in (head, "0" * 40, "f" * 40, "main", ""):
            self.assertEqual(classify("push", base, head), "full")
        self.assertEqual(classify("push", self.base, self.base), "full")

    def workflow_mode(self, event, base, head, **changes):
        with tempfile.NamedTemporaryFile(mode="r", encoding="utf-8") as output:
            subprocess.run(["bash", "-e", "-c", CLASSIFY_SCRIPT],
                           env=dict(dict(os.environ, EVENT=event, BASE=base, HEAD=head,
                                         GITHUB_OUTPUT=output.name, GITHUB_RUN_ID="123", GITHUB_RUN_ATTEMPT="2",
                                         GITHUB_REPOSITORY="Certain1989/PodCairn", GITHUB_REPOSITORY_ID="1476064868",
                                         HEAD_REPOSITORY="Certain1989/PodCairn",
                                         GITHUB_REF="refs/heads/main", GITHUB_ACTOR="Certain1989",
                                         GITHUB_TRIGGERING_ACTOR="Certain1989", DISPATCH_REVISION=head), **changes),
                           capture_output=True, check=True, timeout=15)
            mode, origin = output.read().strip().splitlines()
            self.assertEqual(origin, "origin=123:2:" + head)
            return mode

    def test_manual_dispatch_guard(self):
        for key in ("GITHUB_REPOSITORY", "GITHUB_REPOSITORY_ID", "GITHUB_REF", "GITHUB_ACTOR",
                    "GITHUB_TRIGGERING_ACTOR", "DISPATCH_REVISION"):
            with self.subTest(key=key), self.assertRaises(subprocess.CalledProcessError):
                self.workflow_mode("workflow_dispatch", self.base, self.base, **{key: "wrong"})

    def test_fork_pull_request_stops_before_native_builds(self):
        self.write("main.go", "package main\n")
        head = self.commit()
        with self.assertRaises(subprocess.CalledProcessError) as caught:
            self.workflow_mode("pull_request", self.base, head, HEAD_REPOSITORY="someone/PodCairn")
        self.assertIn(b"forks cannot be qualified", caught.exception.stderr)
        self.write("README.md", "fork documentation\n")
        documentation = self.commit()
        self.assertEqual(self.workflow_mode("pull_request", head, documentation, HEAD_REPOSITORY="someone/PodCairn"),
                         "mode=documentation")

    def test_workflow_guard(self):
        self.write("README.md", "after\n")
        head = self.commit()
        self.assertEqual(self.workflow_mode("pull_request", self.base, head), "mode=documentation")
        self.assertEqual(self.workflow_mode("push", self.base, head), "mode=documentation")
        for event in ("schedule", "workflow_dispatch"):
            self.assertEqual(self.workflow_mode(event, self.base, head), "mode=full")
        self.assertEqual(self.workflow_mode("push", "", head), "mode=full")
        self.assertEqual(self.workflow_mode("push", "f" * 40, head), "mode=full")
        self.write("tools/qualification-mode.py", 'print("documentation")\n')
        self.assertEqual(self.workflow_mode("push", self.base, self.commit()), "mode=full")
        self.git("reset", "--hard", self.base)
        self.write("tools/check-documentation.py", "print(0)\n")
        self.assertEqual(self.workflow_mode("push", self.base, self.commit()), "mode=full")
        self.git("reset", "--hard", self.base)
        self.write(".github/workflows/validate.yaml", "changed\n")
        self.assertEqual(self.workflow_mode("pull_request", self.base, self.commit()), "mode=full")

    def test_advisory_fingerprints_only(self):
        name = "tools/build-runtime-review.json"
        first, second = "GHSA-aaaa-bbbb-cccc", "GHSA-dddd-eeee-ffff"
        record = {"reviewed": "2026-01-01T00:00:00+00:00", "branches": {"runc": "1.5"},
                  "vendors": {"synthetic/one": {"rationale": "unused", "advisories": {first: "1" * 64}},
                              "synthetic/two": {"rationale": "unused", "advisories": {}}}}
        self.write(name, json.dumps(record, indent=1))
        base = self.commit()

        def changed(edit, raw=None):
            self.git("reset", "--hard", base)
            value = copy.deepcopy(record)
            edit(value)
            self.write(name, json.dumps(value, indent=1) if raw is None else raw)
            return self.commit()

        def entries(value):
            return value["vendors"]["synthetic/one"]["advisories"]
        accepted = (lambda v: entries(v).update({first: "2" * 64}), lambda v: entries(v).update({second: "3" * 64}),
                    lambda v: entries(v).clear())
        for edit in accepted:
            head = changed(edit)
            self.assertEqual(classify("pull_request", base, head), "advisory")
            self.assertEqual(self.workflow_mode("pull_request", base, head), "mode=advisory")
            for event in ("push", "schedule", "workflow_dispatch"):
                self.assertEqual(classify(event, base, head), "full")
        self.assertEqual(self.workflow_mode("push", base, head), "mode=full")
        with self.assertRaises(subprocess.CalledProcessError):
            self.workflow_mode("pull_request", base, head, HEAD_REPOSITORY="someone/PodCairn")
        for edit in (lambda v: v.update(reviewed="2026-02-01T00:00:00+00:00"),
                     lambda v: (entries(v).clear(), v["branches"].update(runc="1.6")),
                     lambda v: v["vendors"].pop("synthetic/two"),
                     lambda v: v["vendors"].update({"synthetic/three": {"rationale": "unused", "advisories": {}}}),
                     lambda v: v["vendors"]["synthetic/one"].update(rationale="other"),
                     lambda v: v["vendors"]["synthetic/one"].pop("advisories"),
                     lambda v: entries(v).update({"CVE-2026-1": "1" * 64}),
                     lambda v: entries(v).update({second: "short"}), lambda v: entries(v).update({second: 1}),
                     lambda v: v["vendors"]["synthetic/one"].update(advisories=[])):
            self.assertEqual(classify("pull_request", base, changed(edit)), "full")
        for raw in ("not JSON", "[]", json.dumps(record),
                    json.dumps(record).replace('"1.5"', '"1.5", "runc": "1.5"').replace("1" * 64, "2" * 64)):
            self.assertEqual(classify("pull_request", base, changed(lambda v: None, raw)), "full")
        # Together with any other change, or as another kind of file, it is not.
        for other in ("README.md", "main.go"):
            changed(accepted[0])
            self.write(other, "after\n")
            self.assertEqual(classify("pull_request", base, self.commit()), "full")
        changed(accepted[0])
        Path(name).chmod(0o755)
        self.assertEqual(classify("pull_request", base, self.commit()), "full")

    def test_mixed_and_unknown(self):
        for name in ("main.go", "THIRD_PARTY_NOTICES.md", "docs/releases/v1.0.0.md",
                     "pkg/podcairn/static/style.css", ".github/workflows/validate.yaml",
                     "tools/new-test.py", "docs/unknown.md", "README.md\nmain.go",
                     "docs/guides/license.md", "docs/guides/native-notices.md", "docs/guides/legal.md", "docs/guides/third-party.md",
                     "docs/guides/nested/file.md", "docs/guides/.hidden.md",
                     "docs/screenshots/a.svg", "docs/guides/tool.py", "docs/guides/README.md",
                     "docs/screenshots/a.png\nmain.go"):
            with self.subTest(name=name):
                self.git("reset", "--hard", self.base)
                self.write("README.md", "after\n")
                self.write(name, "after\n")
                self.assertEqual(classify("pull_request", self.base, self.commit()), "full")

    def test_structural_documentation(self):
        self.write("docs/guides/storage.md", "# Storage\n")
        self.write("docs/screenshots/network.png", "new synthetic image\n")
        self.write("README.md", "[Storage](docs/guides/storage.md#storage)\n")
        head = self.commit()
        for event in ("push", "pull_request"):
            self.assertEqual(classify(event, self.base, head), "documentation")
            self.assertEqual(self.workflow_mode(event, self.base, head), "mode=documentation")
        Path("docs/guides/storage.md").rename("docs/guides/media.md")
        Path("docs/screenshots/activity.png").unlink()
        self.write("README.md", "[Media](docs/guides/media.md#storage)\n")
        next_head = self.commit()
        self.assertEqual(classify("push", head, next_head), "documentation")
        self.assertEqual(self.workflow_mode("push", head, next_head), "mode=documentation")
        Path("docs/guides/media.md").unlink()
        deleted = self.commit()
        self.assertEqual(classify("push", next_head, deleted), "documentation")
        with self.assertRaises(subprocess.CalledProcessError):
            self.workflow_mode("push", next_head, deleted)

    def test_workflow_container_references_after_removal_or_rename(self):
        for prefix, event, rename in (("> ", "pull_request", False), ("- ", "push", True)):
            with self.subTest(prefix=prefix, event=event):
                self.git("reset", "--hard", self.base)
                old = Path("docs/guides/storage.md")
                new = Path("docs/guides/media.md")
                self.write(str(old), "# Storage\n")
                base = self.commit()
                self.write("README.md", f"[Guide][ref]\n\n{prefix}[ref]: {old}\n")
                referenced = self.commit()
                self.assertEqual(self.workflow_mode(event, base, referenced), "mode=documentation")
                if rename:
                    old.rename(new)
                else:
                    old.unlink()
                broken = self.commit()
                self.assertEqual(classify(event, referenced, broken), "documentation")
                with self.assertRaises(subprocess.CalledProcessError) as failure:
                    self.workflow_mode(event, referenced, broken)
                self.assertIn(str(old).encode(), failure.exception.stderr)
                self.assertIn(b"missing or non-regular local target", failure.exception.stderr)
                self.write("README.md", f"[Guide][ref]\n\n{prefix}[ref]: {new}\n" if rename
                           else "Guide removed.\n")
                fixed = self.commit()
                self.assertEqual(self.workflow_mode(event, referenced, fixed), "mode=documentation")

    def test_workflow_literal_examples(self):
        self.write("README.md", "Use `[example](missing.md)` to illustrate Markdown.\n"
                   "<!-- [example](missing.md) -->\n"
                   r"\[example](missing.md)" "\n")
        head = self.commit()
        self.assertEqual(self.workflow_mode("pull_request", self.base, head), "mode=documentation")
        self.write("README.md", "Use `[example](missing.md)` and [actual link](missing.md).\n")
        with self.assertRaises(subprocess.CalledProcessError) as failure:
            self.workflow_mode("pull_request", self.base, self.commit())
        self.assertIn(b"missing or non-regular local target", failure.exception.stderr)

    def test_nonregular_structural_changes(self):
        self.write("docs/guides/guide.md", "# Guide\n")
        base = self.commit()
        for change in (lambda: Path("docs/guides/guide.md").chmod(0o755),
                       lambda: self.write("docs/guides/script.md", "script"),
                       lambda: Path("docs/guides/guide.md").rename("main-doc.md"),
                       lambda: Path("docs/guides/alias.md").symlink_to("guide.md")):
            with self.subTest(change=change):
                self.git("reset", "--hard", base)
                change()
                if Path("docs/guides/script.md").exists():
                    Path("docs/guides/script.md").chmod(0o755)
                self.assertEqual(classify("push", base, self.commit()), "full")
        self.git("reset", "--hard", base)
        Path("docs/guides/guide.md").unlink()
        Path("docs/guides/guide.md").symlink_to("../../main.go")
        symlink = self.commit()
        self.assertEqual(classify("push", base, symlink), "full")
        Path("docs/guides/guide.md").unlink()
        self.assertEqual(classify("push", symlink, self.commit()), "full")

    def test_deletion_rename_and_mode(self):
        for operation in (lambda: Path("README.md").unlink(),
                          lambda: Path("main.go").rename("DEVELOPMENT.md"),
                          lambda: Path("README.md").chmod(0o755),
                          self.replace_with_symlink):
            self.git("reset", "--hard", self.base)
            operation()
            self.assertEqual(classify("push", self.base, self.commit()), "full")

    def replace_with_symlink(self):
        Path("README.md").unlink()
        Path("README.md").symlink_to("main.go")

    def test_divergence_and_git_failure(self):
        self.write("README.md", "branch one\n")
        branch = self.commit()
        self.git("reset", "--hard", self.base)
        self.write("README.md", "branch two\n")
        head = self.commit()
        self.assertEqual(classify("pull_request", branch, head), "full")
        with patch("subprocess.check_output", side_effect=subprocess.TimeoutExpired("git", 30)):
            self.assertEqual(classify("push", self.base, head), "full")


if __name__ == "__main__":
    unittest.main()
