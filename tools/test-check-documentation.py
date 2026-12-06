"""Local link checking in synthetic disposable Git trees."""
from pathlib import Path
import runpy
import subprocess
import tempfile
import unittest

check = runpy.run_path(str(Path(__file__).with_name("check-documentation.py")))["check"]


class DocumentationLinks(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.git("init", "-q")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.root, check=True, capture_output=True)

    def write(self, name, content):
        p = self.root / name
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content)

    def test_links_and_anchors(self):
        self.write("README.md", "[Guide](docs/guides/storage.md#file-layout)\n"
                   "[Repeated](docs/guides/storage.md#file-layout-1)\n"
                   "<img src='docs/screenshots/overview.png'>\n"
                   "[old]: docs/guides/storage.md#old\n"
                   "[External](https://example.invalid/missing)\n"
                   "```md\n[Example](missing.md)\n```\n"
                   "[Directory](docs/guides/)\n")
        self.write("docs/guides/storage.md", "# File layout\n## File layout\n<a id='old'></a>\n[Home](../../README.md)\n")
        self.write("docs/screenshots/overview.png", "synthetic asset")
        self.git("add", "-A")
        self.assertEqual(check(self.root), (6, []))

    def test_missing_renamed_and_untracked(self):
        self.write("README.md", "[Missing](old.md)\n[Anchor](guide.md#gone)\n[Outside](../private.md)\n[Untracked](local.md)\n")
        self.write("guide.md", "# New\n")
        self.git("add", "-A")
        self.write("local.md", "not tracked")
        count, errors = check(self.root)
        self.assertEqual(count, 4)
        self.assertEqual(len(errors), 4)
        self.assertTrue(any("missing Markdown anchor" in e for e in errors))

    def test_reference_definitions_in_containers(self):
        target = "docs/guides/storage.md"
        definitions = (
            f"> [ref]: {target}",
            f"- [ref]: {target}",
            f"> 1. [ref]:\n>    {target}",
            f"- Note\n\n  [ref]: {target}",
        )
        for definition in definitions:
            with self.subTest(definition=definition):
                self.write("README.md", f"[Guide][ref]\n\n{definition}\n")
                self.write(target, "# Storage\n")
                self.git("add", "-A")
                self.assertEqual(check(self.root), (1, []))
                (self.root / target).unlink()
                self.git("add", "-A")
                count, errors = check(self.root)
                self.assertEqual(count, 1)
                self.assertEqual(len(errors), 1)
                self.assertIn(target, errors[0])

    def test_literal_examples_and_live_links(self):
        self.write("guide.md", "# Use `config`\n")
        self.write("README.md", r"Use `[example](missing.md)` to illustrate Markdown." "\n"
                   r"\[example](missing.md) and [example\](missing.md)." "\n"
                   "<!-- [example](missing.md)\n```\n<a id='false-anchor'></a> -->\n"
                   "```md\n<!-- [example](missing.md)\n```\n"
                   "Use `` `[example](missing.md)` `` and `<img src='missing.png'>`.\n"
                   "[Live](guide.md#use-config) [nested [label [inner]]](guide.md)\n"
                   "[Multi\nline](guide.md) [`Code label`](guide.md)\n"
                   r"\\[Live after escaped slash](guide.md)" "\n")
        self.git("add", "-A")
        self.assertEqual(check(self.root), (5, []))
        with (self.root / "README.md").open("a") as output:
            output.write("[Actual missing](missing.md)\n[False anchor](#false-anchor)\n")
        self.git("add", "-A")
        count, errors = check(self.root)
        self.assertEqual(count, 7)
        self.assertEqual(len(errors), 2)
        self.assertTrue(any("missing.md" in e for e in errors))
        self.assertTrue(any("false-anchor" in e for e in errors))

    def test_symlink_is_not_local_document(self):
        self.write("README.md", "[Alias](alias.md)\n")
        (self.root / "alias.md").symlink_to("README.md")
        self.git("add", "-A")
        self.assertEqual(len(check(self.root)[1]), 1)


if __name__ == "__main__":
    unittest.main()
