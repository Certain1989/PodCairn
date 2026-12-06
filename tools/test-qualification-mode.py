"""Exercise the classifier against actual disposable Git histories."""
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
WORKFLOW = (CLASSIFIER.parent.parent / ".github/workflows/validate.yaml").read_text()
CLASSIFY_SCRIPT = textwrap.dedent(WORKFLOW.split("      - name: Determine exact revision qualification\n", 1)[1]
                                  .split("  source-check:\n", 1)[0].split("        run: |\n", 1)[1])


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

    def workflow_mode(self, event, base, head):
        with tempfile.NamedTemporaryFile(mode="r", encoding="utf-8") as output:
            subprocess.run(["bash", "-e", "-c", CLASSIFY_SCRIPT],
                           env=dict(os.environ, EVENT=event, BASE=base, HEAD=head,
                                    GITHUB_OUTPUT=output.name),
                           capture_output=True, check=True, timeout=15)
            return output.read().strip()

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
        self.write(".github/workflows/validate.yaml", "changed\n")
        self.assertEqual(self.workflow_mode("pull_request", self.base, self.commit()), "mode=full")

    def test_mixed_and_unknown(self):
        for name in ("main.go", "THIRD_PARTY_NOTICES.md", "docs/releases/v1.0.0.md",
                     "pkg/podcairn/static/style.css", ".github/workflows/validate.yaml",
                     "tools/new-test.py", "docs/unknown.md", "README.md\nmain.go"):
            with self.subTest(name=name):
                self.git("reset", "--hard", self.base)
                self.write("README.md", "after\n")
                self.write(name, "after\n")
                self.assertEqual(classify("pull_request", self.base, self.commit()), "full")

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
