#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic routing tests for native component versus app-only qualification."""
import importlib.util
import json
import shutil
import subprocess
import sys
from pathlib import Path
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("qualification_route", HERE / "qualification-route.py")
route_module = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(route_module)


def write_lock(path, repository=None, amd64=None, arm64=None):
    value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 2 if repository else 1,
             "repository": repository, "components": {"amd64": amd64, "arm64": arm64}}
    path.write_bytes(json.dumps(value, ensure_ascii=True, separators=(",", ":"), sort_keys=True).encode() + b"\n")


class RouteTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.lock = Path(self.temp.name) / "components.lock.json"

    def tearDown(self):
        self.temp.cleanup()

    def admitted(self):
        component = route_module.load_component()
        identities = component.identity_digests(component.recipe_identity(), component.qualification_identity())
        write_lock(self.lock, "ghcr.io/certain1989/decoder-components",
                   {"digest": "sha256:" + "a" * 64, "manifest_sha256": "b" * 64, **identities},
                   {"digest": "sha256:" + "c" * 64, "manifest_sha256": "d" * 64, **identities})

    def test_empty_production_lock_routes_to_pre_admission_component_qualification(self):
        write_lock(self.lock)
        self.assertEqual(route_module.route(self.lock, ["pkg/podcairn/server.go"]),
                         "pre-admission-component")

    def test_admitted_component_and_app_only_change_skip_component_rebuild(self):
        self.admitted()
        self.assertEqual(route_module.route(self.lock, ["pkg/podcairn/server.go"]), "application")

    def test_stale_admitted_recipe_identity_routes_to_fresh_component_qualification(self):
        self.admitted()
        value = json.loads(self.lock.read_text())
        value["components"]["amd64"]["recipe_sha256"] = "1" * 64
        self.lock.write_text(json.dumps(value, ensure_ascii=True, separators=(",", ":"), sort_keys=True) + "\n")
        self.assertEqual(route_module.route(self.lock, ["tools/decoder/ffmpeg.patch"]), "component-refresh")

    def test_recipe_path_change_with_matching_new_pins_uses_admitted_route(self):
        self.admitted()
        self.assertEqual(route_module.route(self.lock, ["tools/decoder/ffmpeg.patch"]), "application")

    def test_policy_change_followed_by_app_only_change_requires_refresh_until_requalified(self):
        self.admitted()
        value = json.loads(self.lock.read_text())
        for pin in value["components"].values():
            pin["qualification_policy_sha256"] = "1" * 64
        self.lock.write_text(json.dumps(value, ensure_ascii=True, separators=(",", ":"), sort_keys=True) + "\n")
        self.assertEqual(route_module.route(self.lock, ["pkg/podcairn/server.go"]), "component-refresh")
        self.admitted()
        self.assertEqual(route_module.route(self.lock, ["pkg/podcairn/server.go"], event="workflow_dispatch"), "application")

    def test_monthly_reconstruction_routes_to_component_qualification(self):
        self.admitted()
        self.assertEqual(route_module.route(self.lock, [], event="schedule", schedule="17 5 1 * *"),
                         "component-refresh")

    def test_weekly_schedule_does_not_infer_app_only_without_event_diff(self):
        self.admitted()
        self.assertEqual(route_module.route(self.lock, [], event="schedule", schedule="17 5 * * 1"),
                         "application")

    def test_cli_with_real_git_history(self):
        root = Path(self.temp.name) / "repo"
        scripts = root / "tools/decoder"
        scripts.mkdir(parents=True)
        source_component = route_module.load_component()
        for name in set(source_component.RECIPE_FILES) | set(source_component.QUALIFICATION_FILES) | {
                source_component.WORKFLOW_PATH, "tools/decoder/qualification-route.py",
                "tools/decoder/component-consumer.py", "tools/decoder/component.py"}:
            target = root / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(HERE.parents[1] / name, target)
        for source in (HERE.parents[1] / "pkg/podcairn/testdata").rglob("*"):
            if source.is_file():
                target = root / source.relative_to(HERE.parents[1])
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(source, target)
        def git(*args):
            return subprocess.check_output(["git", "-C", str(root), *args], text=True, timeout=10).strip()
        git("init", "-q")
        git("config", "user.name", "Synthetic test")
        git("config", "user.email", "test@example.invalid")
        (root / "app.txt").write_text("base")
        git("add", ".")
        git("commit", "-qm", "base")
        base = git("rev-parse", "HEAD")
        (root / "app.txt").write_text("changed")
        git("commit", "-qam", "application")
        head = git("rev-parse", "HEAD")
        def run(*extra, before=base):
            return subprocess.run([sys.executable, "-B", str(scripts / "qualification-route.py"),
                                   "--base", before, "--head", head, "--lock", str(self.lock), *extra],
                                  capture_output=True, text=True, timeout=10)
        write_lock(self.lock)
        self.assertEqual(run().stdout.strip(), "pre-admission-component")
        self.assertEqual(run(before="").stdout.strip(), "pre-admission-component")
        self.admitted()
        self.assertEqual(run().stdout.strip(), "application")
        self.assertEqual(run("--event", "workflow_dispatch", before="").stdout.strip(), "application")
        self.assertEqual(run("--event", "workflow_dispatch", "--refresh-component", before="").stdout.strip(), "component-refresh")
        self.assertEqual(run(before="").stdout.strip(), "component-refresh")
        self.lock.write_text("{}\n")
        self.assertNotEqual(run().returncode, 0)
        self.assertNotEqual(run(before="").returncode, 0)

    def test_partial_or_malformed_admission_fails_instead_of_falling_back(self):
        write_lock(self.lock, "ghcr.io/certain1989/decoder-components",
                   {"digest": "sha256:" + "a" * 64, "manifest_sha256": "b" * 64,
                    "recipe_sha256": "e" * 64, "qualification_policy_sha256": "f" * 64}, None)
        with self.assertRaisesRegex(ValueError, "component pins must bind recipe and qualification policy identities"):
            route_module.route(self.lock, ["pkg/podcairn/server.go"])
        self.lock.write_text("{}\n")
        with self.assertRaises(ValueError):
            route_module.route(self.lock, [])


if __name__ == "__main__":
    unittest.main(verbosity=2)
