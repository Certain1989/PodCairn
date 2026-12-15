"""Offline tests of release admission and the no-write/partial-write boundaries."""
import ast
import hashlib
import importlib.util
import json
import io
import os
import re
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import tarfile
import textwrap
import unittest
from datetime import datetime, timezone
from functools import partial
from unittest.mock import patch
import zipfile

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("prepare", HERE / "prepare-release.py")
p = importlib.util.module_from_spec(spec)
spec.loader.exec_module(p)
race_spec = importlib.util.spec_from_file_location("race_shard", HERE / "race-shard.py")
race = importlib.util.module_from_spec(race_spec)
race_spec.loader.exec_module(race)
REV = "1" * 40
TAG = "v1.2.3"
INDEX = "sha256:" + hashlib.sha256(b"synthetic index").hexdigest()
ARCHIVE = "2" * 64
ARGS = (TAG, REV, "123", "1", INDEX, ARCHIVE)
CTX = {"GITHUB_REPOSITORY": p.REPO, "GITHUB_REPOSITORY_ID": str(p.REPO_ID),
       "GITHUB_REF": "refs/heads/main", "GITHUB_SHA": REV,
       "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_ACTOR": "Certain1989",
       "GITHUB_TRIGGERING_ACTOR": "Certain1989", "GITHUB_RUN_ATTEMPT": "1"}
RUN = {"id": 123, "run_attempt": 1, "repository": {"id": p.REPO_ID},
       "head_repository": {"id": p.REPO_ID}, "path": p.WORKFLOW, "event": "push",
       "head_branch": "main", "head_sha": REV, "status": "completed", "conclusion": "success",
       "run_started_at": "2026-01-01T10:00:00Z", "updated_at": "2026-01-01T10:05:00Z"}


def jobs_fixture(route="native"):
    jobs = []
    for i, name in enumerate(sorted(p.ALL_JOBS)):
        skipped = (name in p.APPLICATION_JOBS) if route == "native" else (name in p.NATIVE_JOBS)
        jobs.append({"name": name, "id": i + 1, "run_id": 123, "run_attempt": 1, "head_sha": REV,
                     "status": "completed", "conclusion": "skipped" if skipped else "success",
                     "started_at": "2026-01-01T10:01:00Z", "completed_at": "2026-01-01T10:02:00Z"})
    return jobs


class Admission(unittest.TestCase):
    def test_inputs(self):
        p.inputs(*ARGS)
        for i, value in enumerate(("v1.2.3/../../", "main", "0", "-1", "sha256:bad", "bad")):
            a = list(ARGS)
            a[i] = value
            with self.subTest(value=value), self.assertRaises(p.PreflightError):
                p.inputs(*a)

    def test_version(self):
        with tempfile.TemporaryDirectory() as tmp:
            source = Path(tmp)
            (source / "pkg/podcairn").mkdir(parents=True)
            (source / "pkg/podcairn/VERSION").write_text("1.2.3\n")
            p.release_version(TAG, source)
            with self.assertRaises(p.PreflightError):
                p.release_version("v1.2.4", source)

    def test_context(self):
        p.context(CTX, REV)
        for key in CTX:
            with self.subTest(key=key), self.assertRaises(p.PreflightError):
                p.context(dict(CTX, **{key: "wrong"}), REV)

    def test_manual_context(self):
        p.manual_context({}, {"login": "Certain1989", "id": 142095853})
        for env, user in (({"GITHUB_ACTIONS": "true"}, {"login": "Certain1989", "id": 142095853}),
                          ({}, {"login": "Certain1989", "id": 1}), ({}, {"login": "synthetic", "id": 142095853})):
            with self.assertRaises(p.PreflightError):
                p.manual_context(env, user)

    def test_refs(self):
        def obj(sha, typ="commit"):
            return {"object": {"sha": sha, "type": typ}}
        data = {"git/ref/heads/main": obj(REV), f"git/ref/tags/{TAG}": obj(REV)}
        p.refs(TAG, REV, data.__getitem__)
        data[f"git/ref/tags/{TAG}"] = obj("3" * 40, "tag")
        data[f"git/tags/{'3' * 40}"] = obj(REV)
        p.refs(TAG, REV, data.__getitem__)
        data["git/ref/heads/main"] = obj("4" * 40)
        with self.assertRaises(p.PreflightError):
            p.refs(TAG, REV, data.__getitem__)

    def test_run_and_jobs(self):
        p.validate_run(RUN, REV, "123", "1")
        for key, value in (("event", "pull_request"), ("head_sha", "0" * 40),
                           ("path", "other"), ("run_attempt", 2), ("conclusion", "failure"),
                           ("head_repository", {"id": 1})):
            with self.subTest(key=key), self.assertRaises(p.PreflightError):
                p.validate_run(dict(RUN, **{key: value}), REV, "123", "1")
        jobs = jobs_fixture()
        p.validate_jobs({"jobs": jobs, "total_count": len(jobs)}, REV, "123", "1", RUN)
        app_jobs = jobs_fixture("application")
        p.validate_jobs({"jobs": app_jobs, "total_count": len(app_jobs)}, REV, "123", "1", RUN, release=True)
        with self.assertRaisesRegex(p.PreflightError, "release requires admitted-component"):
            p.validate_jobs({"jobs": jobs, "total_count": len(jobs)}, REV, "123", "1", RUN, release=True)
        for invalid in (jobs_fixture("application"), jobs_fixture()):
            for name in p.NATIVE_JOBS | p.APPLICATION_JOBS:
                invalid = [dict(job, conclusion="success", status="completed") if job["name"] == name else job
                           for job in invalid]
            with self.assertRaises(p.PreflightError):
                p.validate_jobs({"jobs": invalid, "total_count": len(invalid)}, REV, "123", "1", RUN)
        source_index = next(i for i, job in enumerate(jobs) if job["name"] == "source-check")
        def altered(index, **fields):
            return [dict(job, **fields) if i == index else job for i, job in enumerate(jobs)]
        for entries in (jobs[:-1], jobs + jobs[:1], altered(source_index, conclusion="skipped"),
                        altered(source_index, head_sha="0" * 40), altered(source_index, run_attempt=2),
                        altered(source_index, id=jobs[1]["id"])):
            with self.assertRaises(p.PreflightError):
                p.validate_jobs({"jobs": entries, "total_count": len(entries)}, REV, "123", "1", RUN)

    def test_original_pr_native_producer_uses_its_own_strict_route(self):
        record = dict(RUN, event="pull_request", head_branch="codex/synthetic-producer")
        jobs = [dict(job, conclusion="skipped", status="completed") if job["name"] == "deep" else job
                for job in jobs_fixture()]

        # A PR is accepted only as the immutable component's producer evidence.
        p.validate_component_producer(record, {"jobs": jobs, "total_count": len(jobs)}, REV, "123", "1")

        # Main-only release and general full/deep validation keep their strict event boundary.
        with self.assertRaises(p.PreflightError):
            p.validate_run(record, REV, "123", "1")
        with self.assertRaises(p.PreflightError):
            p.validate_jobs({"jobs": jobs, "total_count": len(jobs)}, REV, "123", "1", record, release=True)

        for invalid_record in (
                dict(record, head_repository={"id": 999}),
                dict(record, path=".github/workflows/other.yaml"),
                dict(record, head_sha="0" * 40),
                dict(record, run_attempt=2),
                dict(record, status="in_progress", conclusion=None)):
            with self.subTest(run=invalid_record), self.assertRaises(p.PreflightError):
                p.validate_component_producer(invalid_record, {"jobs": jobs, "total_count": len(jobs)},
                                              REV, "123", "1")

        for invalid_jobs in (
                [dict(job, conclusion="success", status="completed") if job["name"] == "deep" else job
                 for job in jobs],
                [dict(job, conclusion="success", status="completed") if job["name"] in p.APPLICATION_JOBS else job
                 for job in jobs],
                [dict(job, conclusion="failure", status="completed") if job["name"] in p.NATIVE_JOBS else job
                 for job in jobs],
                [job for job in jobs if job["name"] != "source-check"]):
            with self.subTest(jobs=invalid_jobs), self.assertRaises(p.PreflightError):
                p.validate_component_producer(record,
                                              {"jobs": invalid_jobs, "total_count": len(invalid_jobs)},
                                              REV, "123", "1")

    def test_component_identity_is_stable_across_pin_and_squash_revisions(self):
        with tempfile.TemporaryDirectory() as td:
            repo = Path(td)
            subprocess.run(["git", "init", "-q", str(repo)], check=True)
            subprocess.run(["git", "-C", str(repo), "config", "user.name", "Synthetic"], check=True)
            subprocess.run(["git", "-C", str(repo), "config", "user.email", "synthetic@example.invalid"], check=True)

            def commit(files, message, *, orphan=False):
                if orphan:
                    subprocess.run(["git", "-C", str(repo), "checkout", "--orphan", "squash"],
                                   check=True, stdout=subprocess.DEVNULL)
                    subprocess.run(["git", "-C", str(repo), "rm", "-rf", "."], check=True,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                for name, value in files.items():
                    path = repo / name
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_text(value)
                subprocess.run(["git", "-C", str(repo), "add", "recipe.txt", "policy.txt", "app.txt"], check=True)
                subprocess.run(["git", "-C", str(repo), "commit", "-qm", message], check=True)
                return subprocess.check_output(["git", "-C", str(repo), "rev-parse", "HEAD"], text=True).strip()

            producer = commit({"recipe.txt": "recipe", "policy.txt": "policy", "app.txt": "producer"}, "producer")
            pin_admission = commit({"app.txt": "pin"}, "pin admission")
            app_only = commit({"app.txt": "app-only"}, "application-only revision")
            squash = commit({"recipe.txt": "recipe", "policy.txt": "policy", "app.txt": "squashed"},
                            "squash integration", orphan=True)
            changed_recipe = commit({"recipe.txt": "new recipe", "policy.txt": "policy", "app.txt": "current"},
                                    "component input changed")
            identity = lambda revision: p.component_identity_at_revision(
                revision, source=repo, recipe_files=("recipe.txt",), qualification_files=("policy.txt",),
                media_directory="media", episode_path="episode.mp3")
            self.assertNotEqual(producer, pin_admission)
            self.assertNotEqual(pin_admission, app_only)
            self.assertNotEqual(producer, squash)
            self.assertEqual(identity(producer), identity(pin_admission))
            self.assertEqual(identity(producer), identity(app_only))
            self.assertEqual(identity(producer), identity(squash))
            self.assertNotEqual(identity(producer), identity(changed_recipe))

    def test_reconstruction_applicability_follows_component_identity_and_producer_time(self):
        component_identity = ("1" * 64, "2" * 64)
        other_identity = ("3" * 64, "4" * 64)
        producer_sha, pin_sha, app_sha, squash_sha, main_sha, other_sha = (
            "a" * 40, "b" * 40, "c" * 40, "d" * 40, "e" * 40, "f" * 40)
        producer = {"amd64": {"revision": producer_sha, "run": "100", "attempt": "1"},
                    "arm64": {"revision": producer_sha, "run": "100", "attempt": "1"}}
        producer_run = dict(RUN, id=100, run_attempt=1, run_number=10, head_sha=producer_sha,
                            event="pull_request", head_branch="codex/synthetic-native-producer")
        producer_records = [producer_run]
        def producer_record(path):
            self.assertEqual(path, "actions/runs/100/attempts/1")
            return producer_records[0]
        def monthly(number, sha, *, status="completed", conclusion="success", run_id=456):
            return dict(RUN, id=run_id, run_attempt=1, run_number=number, head_sha=sha,
                        event="schedule", display_title="Validate monthly component reconstruction",
                        status=status, conclusion=conclusion)
        def runs(rows):
            return {"workflow_runs": rows, "total_count": len(rows)}
        def jobs_for(record):
            jobs = []
            for job in jobs_fixture():
                row = dict(job, run_id=record["id"], run_attempt=record["run_attempt"],
                           head_sha=record["head_sha"])
                if record["event"] == "pull_request" and row["name"] == "deep":
                    row.update(status="completed", conclusion="skipped")
                jobs.append(row)
            return {"jobs": jobs, "total_count": len(jobs)}
        def check(rows, identities):
            revision_identities = {producer_sha: component_identity, **identities}
            return p.require_latest_component_reconstruction(
                component_identity, producer,
                lambda path, _field: runs(rows if "event=schedule" in path else []),
                lambda path, _field: jobs_for(producer_records[0] if "/100/" in path else rows[0]), producer_record,
                lambda revision: revision_identities[revision])

        # A first admitted package supplies a fresh native reconstruction before any monthly schedule.
        self.assertIsNone(check([], {producer_sha: component_identity}))
        producer_records[0] = dict(producer_run, run_attempt=2)
        with self.assertRaisesRegex(p.PreflightError, "producer attempt"):
            check([], {producer_sha: component_identity})
        producer_records[0] = producer_run
        # A failed refresh predating the newly admitted successful producer is superseded.
        old_failure = monthly(9, producer_sha, status="completed", conclusion="failure")
        self.assertIsNone(check([old_failure], {producer_sha: component_identity}))
        # Pin admission and squash change application SHA only; a later matching failure/pending run applies.
        failed = monthly(11, pin_sha, status="completed", conclusion="failure")
        superseded = monthly(10, producer_sha)
        with self.assertRaisesRegex(p.PreflightError, "unqualified validation run"):
            check([superseded, failed], {pin_sha: component_identity})
        pending = monthly(12, squash_sha, status="in_progress", conclusion=None)
        with self.assertRaisesRegex(p.PreflightError, "unqualified validation run"):
            check([pending], {squash_sha: component_identity})
        app_only_failure = monthly(13, app_sha, status="completed", conclusion="failure")
        main_failure = monthly(14, main_sha, status="completed", conclusion="failure")
        for record, revision in ((app_only_failure, app_sha), (main_failure, main_sha)):
            with self.subTest(revision=revision), self.assertRaisesRegex(p.PreflightError, "unqualified validation run"):
                check([record], {revision: component_identity})
        # A different recipe/policy is not an applicable refresh for the admitted pins.
        unrelated = monthly(13, other_sha, status="completed", conclusion="failure")
        self.assertIsNone(check([unrelated], {other_sha: other_identity}))
        # A successful latest applicable refresh with both native jobs complete is accepted.
        success = monthly(15, main_sha)
        self.assertEqual(check([success], {main_sha: component_identity}), success)

    def test_owner_requested_component_refresh_fails_closed_like_monthly_run(self):
        identity = ("1" * 64, "2" * 64)
        revision = "a" * 40
        producer = {arch: {"revision": revision, "run": "100", "attempt": "1"}
                    for arch in ("amd64", "arm64")}
        producer_record = dict(RUN, id=100, run_attempt=1, run_number=10, head_sha=revision)
        records = {100: producer_record}
        def get_run(path):
            return records[int(path.split("/")[2])]
        dispatch = dict(RUN, id=200, run_attempt=1, run_number=11, head_sha=revision,
                        event="workflow_dispatch", display_title="Validate owner requested component reconstruction",
                        actor={"login": "Certain1989"}, triggering_actor={"login": "Certain1989"},
                        status="in_progress", conclusion=None)
        def get_runs(path, _field):
            return {"workflow_runs": [dispatch] if "event=workflow_dispatch" in path else []}
        def jobs(path, _field):
            if "/100/" in path:
                rows = [dict(job, run_id=100, run_attempt=1, head_sha=revision)
                        for job in jobs_fixture()]
                return {"jobs": rows, "total_count": len(rows)}
            return {"jobs": [], "total_count": 0}
        with self.assertRaisesRegex(p.PreflightError, "unqualified validation run"):
            p.require_latest_component_reconstruction(identity, producer, get_runs, jobs, get_run,
                                                       lambda _revision: identity)

    def test_reconstruction_refresh_requires_identical_admitted_platform_and_source_bytes(self):
        from datetime import datetime, timezone
        revision = "a" * 40
        now = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        record = {"id": 88, "run_attempt": 1, "head_sha": revision, "run_started_at": now}
        names = [f"native-source-{revision}-1", *(f"native-oci-{arch}-{revision}-1" for arch in ("amd64", "arm64"))]
        artifacts = []
        for i, name in enumerate(names, 1):
            artifacts.append({"id": i, "name": name, "expired": False, "size_in_bytes": 1000,
                              "digest": "sha256:" + str(i) * 64,
                              "workflow_run": {"id": 88, "repository_id": p.REPO_ID,
                                               "head_repository_id": p.REPO_ID, "head_branch": "main",
                                               "head_sha": revision}})
        module_recipe = {"recipe_sha256": "1" * 64, "qualification_policy_sha256": "2" * 64}
        admitted_map = {"ffmpeg-9.1.tar.xz": "3" * 64, "tools/decoder/build.sh": "4" * 64,
                        "tools/patch-builder.sh": "5" * 64, "LICENSE": "6" * 64,
                        "config.h": "7" * 64, "config_components.h": "8" * 64,
                        "configure-summary": "9" * 64, "installed-apks": "a" * 64,
                        "native-inputs": "b" * 64, "ffmpeg-link.map": "c" * 64}
        changed = {"decoder": None, "source": None}
        def fake_extract(_zip, _metadata, targets):
            for name, (_cap, target) in targets.items():
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(b"synthetic " + name.encode())
        def run_path(path):
            name = Path(path).name
            if name == "native-evidence.py":
                def platform_identity(directory, _source_record, arch, *_args, source_dir=None):
                    self.assertIsNotNone(source_dir)
                    self.assertEqual(source_dir.name, "source")
                    self.assertTrue((source_dir / "native-advisories.json").is_file())
                    return {"producer": {
                            "decoder_sha256": changed["decoder"] or "f" * 64,
                            "builder_fingerprint": "6" * 64, "source_sha256": "7" * 64}}
                return {"check_source": lambda *_a, **_kw: {"revision": revision, "run": "88", "attempt": "1",
                                                               "runtime_source_sha256": "d" * 64,
                                                               "advisories_sha256": "e" * 64},
                        "read_json": lambda *_a: {"retrieved": now, "components": {"ffmpeg": []}},
                        "platform_identity": platform_identity}
            if name == "release-sources.py":
                return {"relevant_advisory_identity": lambda item: item["components"]}
            if name == "component.py":
                return {"verify_package": lambda _p, _a, **_kw: {"executable": {"sha256": "f" * 64},
                            "recipe": {}, "qualification_policy": {},
                            "qualification": {"builder_fingerprint": "6" * 64,
                                               "runtime_source_sha256": "d" * 64}},
                        "identity_digests": lambda *_a: module_recipe}
            if name == "component-consumer.py":
                return {"DEFAULT_LOCK": Path("components.lock.json"), "pin_for": lambda *_a: module_recipe}
            if name == "native-handoff.py":
                def check_source(path, *_a, include_members=False, **_kw):
                    is_admitted = "components" in Path(path).parts
                    members = dict(admitted_map)
                    if changed["source"] and not is_admitted:
                        members["tools/decoder/build.sh"] = changed["source"]
                    return ("raw", members) if include_members else "raw"
                return {"HERE": HERE / "decoder", "check_source": check_source}
            if name == "verify-artifacts.py":
                return {"SOURCE": {"ffmpeg-9.1.tar.xz": "3" * 64},
                        "RECIPE": ["build.sh"], "BUILDER_RECIPE": ["tools/patch-builder.sh"]}
            raise AssertionError(path)
        packages = {arch: Path("components") / arch for arch in ("amd64", "arm64")}
        context = {"packages": packages, "current_advisories": {"components": {"ffmpeg": []}},
                   "identity": ("1" * 64, "2" * 64)}
        with patch.object(p, "paginated", return_value={"total_count": 3, "artifacts": artifacts}), \
             patch.object(p, "extract_members", side_effect=fake_extract), \
             patch.object(p.subprocess, "run"), patch.object(p.runpy, "run_path", side_effect=run_path):
            proof = p.verify_reconstruction_artifacts(record, context)
            self.assertEqual(proof["platforms"]["amd64"]["decoder_sha256"], "f" * 64)
            changed["decoder"] = "0" * 64
            with self.assertRaisesRegex(p.PreflightError, "changed decoder requires separately qualified owner-controlled admission"):
                p.verify_reconstruction_artifacts(record, context)
            changed["decoder"] = None
            changed["source"] = "0" * 64
            with self.assertRaisesRegex(p.PreflightError, "source material differs"):
                p.verify_reconstruction_artifacts(record, context)

    def test_prepared_recheck_revalidates_candidate_binding_and_admitted_producers(self):
        identity = ("1" * 64, "2" * 64)
        producer = {"revision": "a" * 40, "run": "100", "attempt": "1",
                    "builder_fingerprint": "builder", "index": INDEX}
        with tempfile.TemporaryDirectory() as td:
            work = Path(td)
            qualifications = {}
            component_data = {"recipe": {}, "qualification_policy": {}}
            manifest_raw = b"synthetic pinned manifest"
            manifest_hash = hashlib.sha256(manifest_raw).hexdigest()
            pins = {arch: {"manifest_sha256": manifest_hash,
                           "recipe_sha256": identity[0], "qualification_policy_sha256": identity[1]}
                    for arch in ("amd64", "arm64")}
            for arch in pins:
                package = work / "components" / arch
                (package / "qualification").mkdir(parents=True)
                (package / "corresponding-source/runtime").mkdir(parents=True)
                (package / "component.json").write_bytes(manifest_raw)
                (package / "qualification/native.json").write_text(json.dumps(producer))
                (package / "corresponding-source/runtime/native-advisories.json").write_text(
                    json.dumps({"retrieved": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")}))
                qualifications[arch] = producer
            sources = work / "sources"
            sources.mkdir()
            runtime = sources / "runtime"
            runtime.mkdir()
            (runtime / "native-advisories.json").write_text(
                json.dumps({"retrieved": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")}))
            binding = {"revision": REV, "run": "123", "attempt": "1", "index": INDEX,
                       "archive_sha256": ARCHIVE, "component_qualification": qualifications}
            (sources / "native-source-binding.json").write_text(json.dumps(binding))
            lock_path = work / "components.lock.json"
            lock_path.write_text(json.dumps({"components": pins}))
            component = {"verify_package": lambda *_args, **_kwargs: component_data,
                         "identity_digests": lambda *_args: dict(zip(("recipe_sha256", "qualification_policy_sha256"), identity))}
            consumer = {"pin_for": lambda _lock, arch: pins[arch]}
            route = {"LOCK": lock_path}
            freshness = runpy.run_path(str(HERE / "release-sources.py"))
            modules = {"qualification-route.py": route, "component.py": component,
                       "component-consumer.py": consumer, "release-sources.py": freshness}
            calls = []
            binding_path = sources / "native-source-binding.json"
            original_binding = binding_path.read_bytes()
            def latest(found_identity, found_producers, *, proof_context):
                calls.append((found_identity, found_producers))
                proof_context["verified"] = {"attempt": "2", "equivalent": True}
            with patch.object(p.runpy, "run_path", side_effect=lambda path: modules[Path(path).name]):
                p.require_prepared_component_reconstruction(
                    work, REV, "123", "1", INDEX, ARCHIVE, latest=latest)
                self.assertEqual(calls, [(identity, qualifications)])
                self.assertEqual(binding_path.read_bytes(), original_binding)

                # Exercise the protected recheck entry point through the real producer
                # and reconstruction validators with only Actions API boundaries synthetic.
                producer_run = dict(RUN, id=100, run_attempt=1, run_number=10,
                                    head_sha=producer["revision"], event="pull_request",
                                    head_branch="codex/synthetic-native-producer")
                producer_jobs = [dict(job, run_id=100, run_attempt=1, head_sha=producer["revision"])
                                 for job in jobs_fixture()]
                producer_jobs = [dict(job, status="completed", conclusion="skipped")
                                 if job["name"] == "deep" else job for job in producer_jobs]

                def action_runs(path, _field):
                    return {"total_count": 0, "workflow_runs": []}

                def action_jobs(path, _field):
                    if "/100/" in path:
                        return {"total_count": len(producer_jobs), "jobs": producer_jobs}
                    raise AssertionError(path)

                actual_latest = partial(
                    p.require_latest_component_reconstruction,
                    get_runs=action_runs, get_jobs=action_jobs,
                    get_run=lambda _path: producer_run,
                    identity_at=lambda _revision: identity)
                self.assertIsNone(p.require_prepared_component_reconstruction(
                    work, REV, "123", "1", INDEX, ARCHIVE, latest=actual_latest))

                with self.assertRaisesRegex(p.PreflightError, "does not match the candidate"):
                    p.require_prepared_component_reconstruction(
                        work, "f" * 40, "123", "1", INDEX, ARCHIVE, latest=latest)
                changed = dict(binding, component_qualification={"amd64": producer, "arm64": dict(producer, run="101")})
                (sources / "native-source-binding.json").write_text(json.dumps(changed))
                with self.assertRaisesRegex(p.PreflightError, "producer differs"):
                    p.require_prepared_component_reconstruction(
                        work, REV, "123", "1", INDEX, ARCHIVE, latest=latest)

    def test_component_identity_at_current_revision_matches_pinned_identity_algorithm(self):
        current = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=HERE.parent, text=True).strip()
        component_path = HERE / "decoder" / "component.py"
        component = runpy.run_path(str(component_path))
        paths = sorted(set(component["RECIPE_FILES"]) | set(component["QUALIFICATION_FILES"]) |
                       {component["WORKFLOW_PATH"], "pkg/podcairn/testdata/media"})
        snapshot = subprocess.check_output(["git", "archive", "--format=tar", current, "--", *paths],
                                           cwd=HERE.parent)
        with tempfile.TemporaryDirectory() as td, tarfile.open(fileobj=io.BytesIO(snapshot)) as archive:
            archive.extractall(td, filter="data")
            committed_component = runpy.run_path(str(Path(td) / "tools/decoder/component.py"))
            expected = committed_component["identity_digests"]()
        self.assertEqual(p.component_identity_at_revision(current),
                         (expected["recipe_sha256"], expected["qualification_policy_sha256"]))

    def test_historical_component_identity_tracks_policy_but_not_app_only_bytes(self):
        with tempfile.TemporaryDirectory() as td:
            repo = Path(td)
            subprocess.run(["git", "init", "-q"], cwd=repo, check=True)
            def write(name, data):
                path = repo / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(data)
            def commit(message):
                subprocess.run(["git", "add", "-A"],
                               cwd=repo, check=True, stdout=subprocess.DEVNULL)
                subprocess.run(["git", "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid",
                                "commit", "-qm", message], cwd=repo, check=True)
                return subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=repo, text=True).strip()
            write("recipe.txt", b"recipe-v1")
            write("policy.py", b"policy-v1")
            write("media/fixture.bin", b"media-v1")
            write("episode.mp3", b"episode-v1")
            write("application.go", b"app-v1")
            write("go.mod", b"module example.invalid/app\n")
            write("race-weights.tsv", b"app race weights\n")
            write("VERSION", b"1.0.0\n")
            write("THIRD_PARTY_NOTICES.md", b"application notices\n")
            workflow = ("on:\n  push:\n    branches: [main]\n"
                        "permissions:\n  contents: read\n"
                        "jobs:\n  classify:\n    runs-on: ubuntu-latest\n"
                        "  source-security:\n    runs-on: ubuntu-latest\n"
                        "  qualification:\n    runs-on: ubuntu-latest\n"
                        "  application-qualification:\n    runs-on: ubuntu-latest\n"
                        "  candidate:\n    runs-on: ubuntu-latest\n")
            write(".github/workflows/validate.yaml", workflow.encode())
            first = commit("synthetic baseline")
            args = dict(source=repo, recipe_files=("recipe.txt",), qualification_files=("policy.py",),
                        media_directory="media")
            first_identity = p.component_identity_at_revision(first, **args)
            write("policy.py", b"policy-v2")
            second = commit("synthetic policy update")
            second_identity = p.component_identity_at_revision(second, **args)
            self.assertNotEqual(first_identity, second_identity)
            write("application.go", b"app-v2")
            write("go.mod", b"module example.invalid/app\nrequire example.invalid/lib v1.2.0\n")
            write("race-weights.tsv", b"changed app race weights\n")
            write("VERSION", b"1.1.0\n")
            write("THIRD_PARTY_NOTICES.md", b"changed application notices\n")
            write(".github/workflows/validate.yaml", (workflow + "  app-release:\n    runs-on: ubuntu-latest\n").encode())
            third = commit("synthetic app-only update")
            self.assertEqual(second_identity, p.component_identity_at_revision(third, **args))
            write("recipe.txt", b"recipe-v2")
            recipe_revision = commit("synthetic native recipe update")
            self.assertNotEqual(second_identity, p.component_identity_at_revision(recipe_revision, **args))
            write(".github/workflows/validate.yaml", workflow.replace("  source-security:\n    runs-on: ubuntu-latest",
                                                                        "  source-security:\n    timeout-minutes: 30\n    runs-on: ubuntu-latest").encode())
            workflow_revision = commit("synthetic native workflow update")
            self.assertNotEqual(p.component_identity_at_revision(recipe_revision, **args),
                                p.component_identity_at_revision(workflow_revision, **args))

    def test_job_level_matrix_skip_inventory(self):
        for route, inactive, marker in (
                ("native", p.APPLICATION_JOBS, "application-qualification"),
                ("application", p.NATIVE_JOBS, "qualification")):
            expanded = jobs_fixture(route)
            skipped = [job for job in expanded if job["name"] in inactive]
            collapsed = [job for job in expanded if job["name"] not in inactive]
            collapsed.append(dict(skipped[0], name=marker))
            def admit(rows, release=False):
                p.validate_jobs({"jobs": rows, "total_count": len(rows)}, REV, "123", "1", RUN,
                                release=release)
            admit(collapsed, release=route == "application")
            if route == "native":
                with self.assertRaises(p.PreflightError):
                    admit(collapsed, release=True)
            active = [dict(job, status="in_progress", conclusion=None,
                           started_at="2026-01-01T10:03:00Z", completed_at=None)
                      if job["name"] == "check" else job for job in collapsed]
            p.validate_active_attempt(dict(RUN, status="in_progress", conclusion=None),
                                      {"jobs": active, "total_count": len(active)},
                                      REV, "123", "1", "push", p.REPO_ID)
            for bad in (collapsed[:-1], collapsed + skipped, collapsed + skipped[:1],
                        collapsed + collapsed[-1:],
                        collapsed[:-1] + [dict(collapsed[-1], conclusion="success")],
                        collapsed[:-1] + [dict(collapsed[-1], conclusion="failure")],
                        collapsed[:-1] + [dict(collapsed[-1], status="in_progress")],
                        collapsed[:-1] + [dict(collapsed[-1], run_attempt=2)]):
                with self.assertRaises(p.PreflightError):
                    admit(bad)
            for job in collapsed:
                if job["name"] in (p.NATIVE_JOBS | p.APPLICATION_JOBS):
                    with self.assertRaises(p.PreflightError):
                        admit([other for other in collapsed if other != job])
                    with self.assertRaises(p.PreflightError):
                        admit([dict(other, conclusion="skipped") if other == job else other
                               for other in collapsed])

    def test_fresh_attempt_and_active_aggregate(self):
        record = dict(RUN, run_attempt=2)
        jobs = [dict(job, run_attempt=2) for job in jobs_fixture()]
        payload = lambda values: {"jobs": values, "total_count": len(values)}
        p.validate_jobs(payload(jobs), REV, "123", "2", record)
        source_index = next(i for i, job in enumerate(jobs) if job["name"] == "source-check")
        for fields in ({"started_at": "2026-01-01T09:59:00Z", "completed_at": "2026-01-01T09:59:30Z"},
                       {"started_at": None}, {"completed_at": "2026-01-01T10:06:00Z"},
                       {"completed_at": "2026-01-01T10:00:30Z"}, {"started_at": "2026-02-30T10:01:00Z"}):
            with self.subTest(fields=fields), self.assertRaises(p.PreflightError):
                p.validate_jobs(payload([dict(job, **fields) if i == source_index else job
                                         for i, job in enumerate(jobs)]), REV, "123", "2", record)
        for fields in ({"id": 124}, {"run_attempt": 1}, {"head_sha": "2" * 40},
                       {"updated_at": "2026-01-01T09:59:00Z"}):
            with self.assertRaises(p.PreflightError):
                p.validate_jobs(payload(jobs), REV, "123", "2", dict(record, **fields))
        active = [dict(job, status="in_progress", conclusion=None, started_at="2026-01-01T10:03:00Z", completed_at=None)
                  if job["name"] == "check" else job for job in jobs]
        current = dict(record, status="in_progress", conclusion=None)
        def admit(values, rec=current, event="push"):
            p.validate_active_attempt(rec, payload(values), REV, "123", "2", event, p.REPO_ID)
        admit(active)
        carried = [dict(job, started_at="2026-01-01T09:59:00Z") if job["name"] == "source-check" else job for job in active]
        late = [dict(job, completed_at="2026-01-01T10:04:00Z") if job["name"] == "source-check" else job for job in active]
        for values in (carried, late, active[:-1], active + active[:1], jobs):
            with self.assertRaises(p.PreflightError):
                admit(values)
        pr = [dict(job, conclusion="skipped", started_at=None, completed_at=None) if job["name"] == "deep" else job for job in active]
        admit(pr, dict(current, event="pull_request"), "pull_request")
        with self.assertRaises(p.PreflightError):
            admit(active, dict(current, event="pull_request"), "pull_request")

    def test_weekly_security_attempt_requires_fresh_complete_exact_route(self):
        jobs = []
        for i, original in enumerate(sorted(p.ALL_JOBS)):
            name = "classify-security" if original == "classify" else original
            weekly_skip = (original in p.APPLICATION_JOBS
                           or original in p.RACE_JOBS or original in {"source-check", "race-compile",
                           "filesystem (ext4)", "filesystem (xfs)", "deep"})
            success = (original in {"classify", "source-security", "candidate"}
                       or original in p.NATIVE_JOBS or original.startswith("image-smoke "))
            status = "in_progress" if original == "check" else "completed"
            conclusion = None if original == "check" else "skipped" if weekly_skip else "success" if success else "skipped"
            jobs.append({"name": name, "id": i + 1, "run_id": 123, "run_attempt": 1, "head_sha": REV,
                         "status": status, "conclusion": conclusion,
                         "started_at": "2026-01-01T10:01:00Z" if original != "check" else "2026-01-01T10:03:00Z",
                         "completed_at": None if original == "check" else "2026-01-01T10:02:00Z"})
        record = dict(RUN, event="schedule", status="in_progress", conclusion=None)
        payload = {"jobs": jobs, "total_count": len(jobs)}
        p.validate_weekly_active_attempt(record, payload, REV, "123", "1", p.REPO_ID)
        app_jobs = [dict(job, status="completed", conclusion=("success" if job["name"] in p.APPLICATION_JOBS
                                                                 else "skipped"))
                    if job["name"] in p.APPLICATION_JOBS | p.NATIVE_JOBS else job for job in jobs]
        p.validate_weekly_active_attempt(record, {"jobs": app_jobs, "total_count": len(app_jobs)},
                                         REV, "123", "1", p.REPO_ID)
        native_and_app = [dict(job, conclusion="success") if job["name"] in p.NATIVE_JOBS | p.APPLICATION_JOBS else job
                          for job in jobs]
        app_failed = [dict(job, conclusion="failure") if job["name"] in p.APPLICATION_JOBS else job
                      for job in app_jobs]
        native_failed = [dict(job, conclusion="failure") if job["name"] in p.NATIVE_JOBS else job
                         for job in jobs]
        for invalid in (native_and_app, app_failed, native_failed):
            with self.assertRaises(p.PreflightError):
                p.validate_weekly_active_attempt(record, {"jobs": invalid, "total_count": len(invalid)},
                                                 REV, "123", "1", p.REPO_ID)
        collapsed = [job for job in jobs if not job["name"].startswith("race (")
                    and job["name"] not in p.NATIVE_JOBS | p.APPLICATION_JOBS
                    and job["name"] not in {"filesystem (ext4)", "filesystem (xfs)"}]
        template = dict(jobs[0], status="completed", conclusion="skipped")
        collapsed.extend([dict(template, id=1001, name="race"), dict(template, id=1002, name="filesystem"),
                          dict(template, id=1003, name="qualification", conclusion="success"),
                          dict(template, id=1004, name="application-qualification")])
        collapsed_payload = {"jobs": collapsed, "total_count": len(collapsed)}
        p.validate_weekly_active_attempt(record, collapsed_payload, REV, "123", "1", p.REPO_ID)
        for name, changes in (("source-security", {"started_at": "2025-12-31T23:59:00Z"}),
                              ("candidate", {"run_attempt": 2}),
                              ("candidate", {"conclusion": "skipped"}),
                              ("qualification (ubuntu-24.04, amd64)", {"conclusion": "skipped"})):
            changed = [dict(job, **changes) if job["name"] == name else job for job in jobs]
            with self.subTest(name=name, changes=changes), self.assertRaises(p.PreflightError):
                p.validate_weekly_active_attempt(record, {"jobs": changed, "total_count": len(changed)},
                                                 REV, "123", "1", p.REPO_ID)
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        check = workflow.split("  check:\n", 1)[1].split("  deep:\n", 1)[0]
        step = check.split("Verify complete fresh full qualification attempt", 1)[1]
        self.assertIn("GITHUB_EVENT_SCHEDULE: ${{ github.event.schedule }}", step)
        self.assertNotIn("github.event.schedule != '17 5 * * 1'", step)

    def test_race_inventory_and_release_gate(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        indices = list(range(race.SHARD_COUNT))
        self.assertIn("shard: ${{ fromJSON(needs.race-compile.outputs.matrix) }}", workflow)
        self.assertIn("timeout-minutes: ${{ matrix.shard == 0 && 20 || matrix.shard == 2 && 16 || 12 }}", workflow)
        self.assertIn('tools/race-shard.py --build-bundle', workflow)
        self.assertIn('tools/race-shard.py "$SHARD" --bundle', workflow)
        self.assertIn("race-compile", p.JOBS)
        self.assertIn("needs: [classify, source-check, source-security, race-compile, race, filesystem, candidate, image-smoke, qualification, application-qualification, deep]", workflow)
        self.assertEqual(p.RACE_JOBS, {f"race ({i})" for i in indices})
        tests = sorted({("synthetic/package", name) for name in race.COST} |
                       {("synthetic/package", name) for name, _ in race.ISOLATED} |
                       {("synthetic/package", f"TestNew{i}") for i in range(100)})
        shards = race.partition(tests, len(indices))
        self.assertEqual(sorted(t for shard in shards for t in shard), tests)
        self.assertEqual(shards, race.partition(list(reversed(tests)), len(indices)))
        # The three most expensive tests must not be assigned to one worker.
        heavy = sorted(tests, key=lambda t: -race.cost(t))[:3]
        self.assertEqual(len({i for i, shard in enumerate(shards)
                              for t in heavy if t in shard}), len(heavy))
        jobs = jobs_fixture()
        for name in p.RACE_JOBS | {"classify", "source-check", "source-security", "race-compile", "deep", "filesystem (ext4)", "filesystem (xfs)"}:
            entries = [job for job in jobs if job["name"] != name]
            with self.assertRaises(p.PreflightError):
                p.validate_jobs({"jobs": entries, "total_count": len(entries)}, REV, "123", "1", RUN)
            entries = [dict(job, conclusion="failure") if job["name"] == name else job
                       for job in jobs]
            with self.assertRaises(p.PreflightError):
                p.validate_jobs({"jobs": entries, "total_count": len(entries)}, REV, "123", "1", RUN)

    def test_alternative_job_dependencies(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        for job in ("source-check", "race", "filesystem", "deep", "candidate"):
            block = re.split(r"^  [\w-]+:\n", workflow.split("  " + job + ":\n", 1)[1], maxsplit=1, flags=re.M)[0]
            condition = re.search(r"^    if: \$\{\{ (.+) \}\}$", block, re.M).group(1)
            def eligible(path, native, app, *, classified="success", cancelled=False, event="push", schedule=""):
                values = {"needs.classify.result": classified, "needs.classify.outputs.qualification-path": path,
                          "needs.qualification.result": native, "needs.application-qualification.result": app,
                          "needs.race-compile.result": "success", "needs.source-security.result": "success",
                          "github.event_name": event, "github.event.schedule": schedule}
                expr = condition.replace("!cancelled()", repr(not cancelled)).replace("&&", " and ").replace("||", " or ")
                for name, value in values.items():
                    expr = expr.replace(name, repr(value))
                tree = ast.parse(expr, mode="eval")
                # Only evaluate the limited grammar actually used by these job conditions.
                self.assertTrue(all(isinstance(n, (ast.Expression, ast.BoolOp, ast.And, ast.Or, ast.Compare,
                                                   ast.Eq, ast.NotEq, ast.Constant)) for n in ast.walk(tree)), expr)
                return eval(compile(tree, "<workflow condition>", "eval"), {"__builtins__": {}}, {})
            with self.subTest(job=job):
                self.assertTrue(eligible("application", "skipped", "success"))
                for path in ("pre-admission-component", "component-refresh"):
                    self.assertTrue(eligible(path, "success", "skipped"))
                for path, native, app in (("unknown", "success", "skipped"), ("application", "success", "success"),
                                          ("application", "skipped", "failure"), ("component-refresh", "failure", "skipped"),
                                          ("component-refresh", "success", "cancelled")):
                    self.assertFalse(eligible(path, native, app))
                self.assertFalse(eligible("application", "skipped", "success", cancelled=True))
                self.assertFalse(eligible("application", "skipped", "success", classified="failure"))
                if job in ("source-check", "filesystem", "deep"):
                    self.assertFalse(eligible("component-refresh", "success", "skipped", event="schedule", schedule="17 5 * * 1"))
                if job == "deep":
                    self.assertFalse(eligible("application", "skipped", "success", event="pull_request"))

    def test_image_smoke_after_alternative_routes(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        block = re.split(r"^  [\w-]+:\n", workflow.split("  image-smoke:\n", 1)[1],
                         maxsplit=1, flags=re.M)[0]
        self.assertIn("needs: [classify, candidate]", block)
        condition = re.search(r"^    if: \$\{\{ (.+) \}\}$", block, re.M).group(1)
        for cancelled in (False, True):
            for mode in ("full", "documentation"):
                for classified in ("success", "failure", "skipped", "cancelled"):
                    for candidate in ("success", "failure", "skipped", "cancelled"):
                        expr = condition.replace("!cancelled()", repr(not cancelled)).replace("&&", " and ").replace("||", " or ")
                        for name, value in (("needs.classify.result", classified),
                                            ("needs.classify.outputs.mode", mode),
                                            ("needs.candidate.result", candidate)):
                            expr = expr.replace(name, repr(value))
                        tree = ast.parse(expr, mode="eval")
                        self.assertTrue(all(isinstance(n, (ast.Expression, ast.BoolOp, ast.And, ast.Or,
                                                           ast.Compare, ast.Eq, ast.NotEq, ast.Constant))
                                            for n in ast.walk(tree)), expr)
                        self.assertEqual(eval(compile(tree, "<workflow condition>", "eval"),
                                              {"__builtins__": {}}, {}),
                                         not cancelled and mode == "full" and classified == candidate == "success")

    def test_admitted_source_precedes_every_application_binary_artifact(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        app = workflow.split("  application-qualification:\n", 1)[1].split("  source-check:\n", 1)[0]
        positions = [app.index(token) for token in (
            "id: admitted-source-upload", "release-sources.py ci-retention", "actions/download-artifact@",
            "Compare retained source bytes", "name: application-oci-", "name: application-component-")]
        self.assertEqual(positions, sorted(positions))
        self.assertIn("permissions:\n      actions: read\n      contents: read", app)
        helper = (HERE / "decoder/fetch-component-package.sh").read_text()
        for token in ("component-consumer.py resolve", "docker pull --platform",
                      "docker image save --platform", "extract-image-layer", "stage-rootfs",
                      "component.py verify-consumed"):
            self.assertIn(token, helper)
        self.assertNotIn("build-component-image.sh", helper)

    def test_application_route_qualifies_exact_runtime_and_native_probe_path(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        app = workflow.split("  application-qualification:\n", 1)[1].split("  source-check:\n", 1)[0]
        smoke = workflow.split("  image-smoke:\n", 1)[1].split("  qualification:\n", 1)[0]
        self.assertIn("go-version: '1.27.5'", app)
        self.assertIn("go test -c -trimpath", app)
        self.assertIn('/usr/bin/time -v "$RUNNER_TEMP/probe.test" -test.v -test.count=1 -test.timeout=120s', app)
        self.assertIn("go-vulndb.py scan", app)
        self.assertIn("--network none --read-only --cap-drop ALL --security-opt no-new-privileges", smoke)
        self.assertIn("container-fixtures.py", smoke)
        self.assertIn("application-image-smoke.sh", smoke)
        helper = (HERE / "decoder/application-image-smoke.sh").read_text()
        self.assertIn('descriptor-test.c', helper)
        self.assertIn('sandbox-test.c', helper)
        self.assertIn('"$fixtures"/positive/*', helper)
        self.assertIn('"$fixtures"/negative/*', helper)
        self.assertIn('if [[ $after != "$before" ]]', helper)
        self.assertIn("podcairn:candidate", smoke)

    def test_independent_source_security_and_aggregate(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        functional = workflow.split("  source-check:\n", 1)[1].split("  source-security:\n", 1)[0]
        security = workflow.split("  source-security:\n", 1)[1].split("  race-compile:\n", 1)[0]
        self.assertIn("source-security", p.JOBS)
        self.assertIn("    needs: classify", security)
        self.assertIn("    if: needs.classify.outputs.mode == 'full'", security)
        self.assertNotIn("needs: source-check", security)
        self.assertNotIn("install-media-packages", security)
        self.assertNotIn("check-go-scanner.py", functional)
        self.assertIn("tools/check-go-scanner.py", security)
        self.assertIn("for arch in amd64 arm64", security)
        self.assertIn("go-vulndb.py scan", security)
        self.assertIn('if [[ "$QUALIFICATION_PATH" == application ]]', security)
        self.assertIn("fetch-component-package.sh", security)
        self.assertIn("prepare-admitted-source.py", security)
        self.assertNotIn('native-source.py "$work/material"',
                         security.split('if [[ "$QUALIFICATION_PATH" == application ]]', 1)[1].split("else", 1)[0])
        self.assertIn("github.event_name != 'schedule' || github.event.schedule != '17 5 * * 1'", functional)
        for job in (functional, security):
            self.assertIn('test "$(git rev-parse HEAD)" = "$EXPECTED_REVISION"', job)
            self.assertIn("go mod verify", job)
        aggregate = workflow.split("  check:\n", 1)[1].split("  deep:\n", 1)[0]
        script = textwrap.dedent(aggregate.split("        run: |\n", 1)[1].split("\n      - ", 1)[0])
        keys = ("SOURCE_RESULT", "SOURCE_SECURITY_RESULT", "RACE_COMPILE_RESULT", "RACE_RESULT",
                "FILESYSTEM_RESULT", "CANDIDATE_RESULT", "SMOKE_RESULT", "NATIVE_RESULT", "APPLICATION_RESULT", "DEEP_RESULT")
        complete = dict.fromkeys(keys, "success")
        native_complete = dict(complete, APPLICATION_RESULT="skipped")
        application_complete = dict(complete, NATIVE_RESULT="skipped")
        documentation = dict.fromkeys(keys, "skipped")
        scenarios = [(kind, route, dict(values, DEEP_RESULT="skipped") if kind == "pull_request" else values)
                     for kind in ("pull_request", "push", "workflow_dispatch")
                     for route, values in (("pre-admission-component", native_complete),
                                           ("component-refresh", native_complete),
                                           ("application", application_complete))]
        for route, base in (("pre-admission-component", native_complete),
                            ("component-refresh", native_complete), ("application", application_complete)):
            scenarios.append(("schedule", route, base))
        for route, base in (("pre-admission-component", native_complete),
                            ("component-refresh", native_complete), ("application", application_complete)):
            scenarios.append(("schedule", route, dict(base, SOURCE_RESULT="skipped", RACE_COMPILE_RESULT="skipped",
                                                        RACE_RESULT="skipped", FILESYSTEM_RESULT="skipped", DEEP_RESULT="skipped")))
        for kind, route, values in scenarios:
            env = dict(os.environ, **values, GITHUB_EVENT_NAME=kind,
                       CLASSIFY_RESULT="success", CLASSIFY_ORIGIN="123:1:" + REV, GITHUB_RUN_ID="123",
                       GITHUB_RUN_ATTEMPT="1", EXPECTED_REVISION=REV, QUALIFICATION_MODE="full",
                       QUALIFICATION_PATH=route,
                       SECURITY_ONLY="true" if kind == "schedule" and values["DEEP_RESULT"] == "skipped" else "false")
            def run(**changes):
                return subprocess.run(["bash", "-e", "-c", script], env=dict(env, **changes),
                                      capture_output=True, timeout=5).returncode
            self.assertEqual(run(), 0)
            self.assertNotEqual(run(CLASSIFY_ORIGIN="123:0:" + REV), 0)
            for key, value in values.items():
                for invalid in ("failure", "cancelled", "skipped" if value == "success" else "success", ""):
                    with self.subTest(mode=kind, key=key, invalid=invalid):
                        self.assertNotEqual(run(**{key: invalid}), 0)
            for invalid in ("failure", "cancelled", "skipped", ""):
                self.assertNotEqual(run(CLASSIFY_RESULT=invalid), 0)
            self.assertNotEqual(run(QUALIFICATION_MODE=""), 0)
            self.assertNotEqual(run(QUALIFICATION_MODE="documentation"), 0)
        for event in ("push", "pull_request"):
            env = dict(os.environ, **documentation, GITHUB_EVENT_NAME=event,
                       CLASSIFY_RESULT="success", CLASSIFY_ORIGIN="123:1:" + REV, GITHUB_RUN_ID="123",
                       GITHUB_RUN_ATTEMPT="1", EXPECTED_REVISION=REV, QUALIFICATION_MODE="documentation", SECURITY_ONLY="false")
            self.assertEqual(run(), 0)
            self.assertNotEqual(run(CLASSIFY_ORIGIN="123:0:" + REV), 0)
            for key in keys:
                for invalid in ("failure", "cancelled", "success", ""):
                    self.assertNotEqual(run(**{key: invalid}), 0)
            for invalid in ("failure", "cancelled", "skipped", ""):
                self.assertNotEqual(run(CLASSIFY_RESULT=invalid), 0)
            for invalid in ("schedule", "workflow_dispatch", ""):
                self.assertNotEqual(run(GITHUB_EVENT_NAME=invalid), 0)
            self.assertNotEqual(run(SECURITY_ONLY="true"), 0)
            self.assertNotEqual(run(QUALIFICATION_MODE="full"), 0)
        # A successful aggregate with deliberately skipped application jobs
        # must still be refused by the release verifier.
        jobs = [dict(job, conclusion="skipped") if job["name"] not in ("classify", "check")
                else job for job in jobs_fixture()]
        with self.assertRaises(p.PreflightError):
            p.validate_jobs({"jobs": jobs, "total_count": len(jobs)}, REV, "123", "1", RUN)

    def test_media_package_provisioning(self):
        # Exercise the actual shell helper without network access or privileges.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            script = """#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
name = Path(sys.argv[0]).name
args = sys.argv[1:]
with open(os.environ['COMMAND_LOG'], 'a') as log:
    log.write(json.dumps([name, *args]) + '\\n')
if name == 'apt-cache':
    print('  Candidate: ' + ('(none)' if os.environ.get('MISSING') == args[-1] else '1.2.3-1'))
if name == 'sudo' and os.environ.get('FAIL_COMMAND') in args:
    sys.exit(1)
"""
            for name in ("sudo", "apt-cache", "dpkg-query"):
                tool = root / name
                tool.write_text(script)
                tool.chmod(0o700)
            log = root / "log"
            env = dict(os.environ, PATH=str(root) + os.pathsep + os.environ["PATH"], COMMAND_LOG=str(log))
            def run(mode, **extra):
                log.write_text("")
                result = subprocess.run(["bash", str(HERE / "install-media-packages.sh"), mode],
                                        env=dict(env, **extra), capture_output=True, timeout=10)
                return result.returncode, [json.loads(line) for line in log.read_text().splitlines()]
            for mode, packages in (("full", ["ffmpeg", "flac", "libwavpack1"]), ("deep", ["ffmpeg"])):
                code, calls = run(mode)
                self.assertEqual(code, 0)
                options = ["-o", "Acquire::Retries=2", "-o", "Acquire::http::Timeout=60", "-o", "Acquire::https::Timeout=60"]
                self.assertEqual(calls, [["sudo", "apt-get", *options, "-o", "APT::Update::Error-Mode=any", "update", "-qq"],
                                        *[["apt-cache", "policy", pkg] for pkg in packages],
                                        ["sudo", "apt-get", *options, "install", "-y", "--no-install-recommends", *[pkg + "=1.2.3-1" for pkg in packages]],
                                        ["dpkg-query", "-W", *packages]])
            for extra in ({"FAIL_COMMAND": "update"}, {"MISSING": "flac"}, {"FAIL_COMMAND": "install"}):
                code, calls = run("full", **extra)
                self.assertNotEqual(code, 0)
                self.assertFalse(any(c[0] == "dpkg-query" for c in calls))
                if extra != {"FAIL_COMMAND": "install"}:
                    self.assertFalse(any("install" in c for c in calls))
            self.assertEqual(run("unknown"), (1, []))

    def test_test_execution_accounting(self):
        def events(name, end="pass", reason=None):
            base = {"Package": "example.invalid/synthetic", "Test": name}
            return [dict(base, Action="run"),
                    *([dict(base, Action="output", Output=reason)] if reason else []),
                    dict(base, Action=end)]
        race.check_events(events("TestNew"), ["TestNew"])
        race.check_events(events("TestCompanionActualFilesystemRepair", "skip", "requires an isolated ext4 or XFS test mount\n"))
        race.check_events(events("TestMedia", "skip", "independent ffmpeg not installed\n"), allow_optional_media=True)
        for es in (events("TestNew")[:-1], events("TestNew", "fail"),
                   events("TestNew", "skip", "unrelated failure"),
                   events("TestNew") + events("TestNew")):
            with self.assertRaises(ValueError):
                race.check_events(es, allow_optional_media=True)
        with self.assertRaises(ValueError):
            race.check_events(events("TestNew"), ["TestOther"])
        with self.assertRaises(ValueError):
            race.check_events(events("TestMedia", "skip", "independent ffmpeg not installed\n"))
        race.check_events([e for name in race.DEEP for e in events(name)], deep=True)

    def test_paginated_inventory(self):
        pages = [{"total_count": 2, "artifacts": [{"id": 1}]}, {"total_count": 2, "artifacts": [{"id": 2}]}]
        with patch.object(p.subprocess, "check_output", return_value=json.dumps(pages)):
            self.assertEqual(p.paginated("synthetic?per_page=1", "artifacts"),
                             {"total_count": 2, "artifacts": [{"id": 1}, {"id": 2}]})
        for bad in (pages[:1], [pages[0], dict(pages[1], total_count=3)], []):
            with patch.object(p.subprocess, "check_output", return_value=json.dumps(bad)), self.assertRaises(p.PreflightError):
                p.paginated("synthetic?per_page=1", "artifacts")

    def test_artifacts(self):
        names = [f"candidate-oci-{REV}-1", *(f"{kind}-evidence-{arch}-{REV}-1" for kind in ("scan", "sbom") for arch in ("amd64", "arm64"))]
        artifacts = [{"name": name, "id": i + 1, "size_in_bytes": 100,
                      "expired": False, "digest": "sha256:" + "a" * 64,
                      "workflow_run": {"id": 123, "repository_id": p.REPO_ID, "head_repository_id": p.REPO_ID,
                                       "head_branch": "main", "head_sha": REV}} for i, name in enumerate(names)]
        p.select_artifacts({"artifacts": artifacts, "total_count": 5}, REV, "123", "1")
        source_names = [f"native-source-{REV}-1", *(f"native-ffmpeg-source-{arch}-{REV}-1" for arch in ("amd64", "arm64"))]
        source_artifacts = [dict(artifacts[0], name=name, id=i+10) for i, name in enumerate(source_names)]
        p.select_artifacts({"artifacts": source_artifacts, "total_count": 3}, REV, "123", "1", sources=True)
        with self.assertRaises(p.PreflightError):
            p.select_artifacts({"artifacts": source_artifacts[:-1], "total_count": 2}, REV, "123", "1", sources=True)
        for entries in (artifacts[:-1], artifacts + artifacts[:1],
                        [dict(artifacts[0], expired=True)] + artifacts[1:],
                        [dict(artifacts[0], digest=None)] + artifacts[1:],
                        [dict(artifacts[0], workflow_run=dict(artifacts[0]["workflow_run"], id=124))] + artifacts[1:],
                        [dict(artifacts[0], id=artifacts[1]["id"])] + artifacts[1:]):
            with self.assertRaises((p.PreflightError, TypeError)):
                p.select_artifacts({"artifacts": entries, "total_count": len(entries)}, REV, "123", "1")

    def test_zip_extraction(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            zpath, target = d / "file.zip", d / "receipt.json"
            for name, cap, valid in (("amd64.json", 64, True), ("../amd64.json", 64, False),
                                     ("amd64.json", 1, False)):
                with zipfile.ZipFile(zpath, "w") as z:
                    z.writestr(name, b"{}")
                data = zpath.read_bytes()
                metadata = {"size_in_bytes": len(data), "digest": "sha256:" + hashlib.sha256(data).hexdigest()}
                if valid:
                    p.extract(zpath, metadata, "amd64.json", cap, target)
                    self.assertEqual(target.read_bytes(), b"{}")
                    target.unlink()
                else:
                    with self.assertRaises(p.PreflightError):
                        p.extract(zpath, metadata, "amd64.json", cap, target)
                with self.assertRaises(p.PreflightError):
                    p.extract(zpath, dict(metadata, digest="sha256:" + "b" * 64), "amd64.json", cap, target)
                self.assertFalse(target.exists())


# The real shell orchestration runs against stubbed process boundaries; these
# tests do not claim a real Skopeo or GitHub/registry transaction.
MOCK = r'''
import os, sys
from pathlib import Path
root = Path(os.environ['MOCK_ROOT'])
scenario = os.environ['MOCK_SCENARIO']
tool = Path(sys.argv[0]).name
args = sys.argv[1:]
if tool == 'python3':
    if args[1] == 'tools/prepare-release.py':
        if args[2] == 'prepare':
            if scenario == 'preflight': sys.exit(1)
            d = Path(args[-1]); d.mkdir(); (d/'scans').mkdir(); (d/'podcairn.oci.tar').write_text('synthetic'); (d/'sboms').mkdir()
            (d/'sources/runtime').mkdir(parents=True)
            for name in ('native-source-binding.json','ffmpeg-amd64-source.tar.gz','ffmpeg-arm64-source.tar.gz'):
                (d/'sources'/name).write_text('synthetic source')
            for name in ('native-runtime-source.tar','native-advisories.json','native-source-record.json'):
                (d/'sources/runtime'/name).write_text('synthetic source')
            for arch in ('amd64','arm64'):
                for kind in ('runtime.cdx','builder.cdx','sbom-binding'):
                    (d/'sboms'/f'{arch}-{kind}.json').write_text('{}')
        elif scenario == 'changed-ref': sys.exit(1)
    elif args[1] == 'tools/inspect-oci.py':
        assert args[4] == '1'*40 and args[-2:] == ['--origin', 'https://github.com/Certain1989/PodCairn']
        assert '--layout-directory' in args
        assert args[args.index('--decoder-component') + 1] == 'admitted'
        d = Path(args[args.index('--layout-directory')+1])
        d.mkdir()
        (d/'synthetic').write_bytes(Path(args[2]).read_bytes())
    elif args[1] == 'tools/release-scan-evidence.py' and scenario == 'stale': sys.exit(1)
    elif args[1] == 'tools/release-sources.py':
        assert args[2] == 'public'
        if scenario == 'source-unavailable': sys.exit(1)
        (root/'source-verified').touch()
    elif args[1] == 'tools/compare-layout.py' and (scenario == 'local-copy' or (scenario == 'roundtrip-copy' and 'roundtrip' in args[3])): sys.exit(1)
elif tool == 'git': print(root/'checkout')
elif tool == 'skopeo':
    if args == ['--version']:
        print('skopeo version 1.12.0' if scenario == 'transport' else 'skopeo version 1.18.0')
    elif args[0] == 'login':
        assert sys.stdin.read() == 'synthetic-token'
        Path(args[args.index('--authfile')+1]).write_text('{}')
    elif args[0] == 'inspect':
        if args[-1].startswith('docker://') and not (root/'push').exists():
            if scenario == 'existing' or (scenario == 'late-existing' and (root/'checked-tag').exists()): print('already exists'); sys.exit(0)
            (root/'checked-tag').touch()
            print('unauthorized' if scenario == 'uncertain' else 'manifest unknown', file=sys.stderr); sys.exit(1)
        if args[-1].startswith('docker://'):
            assert '--no-creds' in args
            if scenario == 'private': sys.exit(1)
        sys.stdout.write('synthetic index')
    elif args[0] == 'copy' and args[-1].startswith('docker://'):
        assert '--preserve-digests' in args
        assert (root/'source-verified').exists()
        assert args[-1] == 'docker://ghcr.io/certain1989/podcairn:1.2.3'
        (root/'push').touch()
        if scenario == 'partial': sys.exit(1)
    elif args[0] == 'copy' and args[-2].startswith('docker://'):
        assert '--src-no-creds' in args
        (root/'roundtrip').touch()
    elif args[0] == 'copy':
        assert args[-2].startswith('oci:') and args[-2].endswith('/source-layout:candidate')
        assert (Path(args[-2].removeprefix('oci:').removesuffix(':candidate'))/'synthetic').read_text() == 'synthetic'
elif tool == 'gh':
    assert args[:2] == ['release', 'create'] and '--draft' in args and '--verify-tag' in args
    assert not (root/'push').exists()
    assert any(x.endswith('native-source-binding.json') for x in args)
    assert any(x.endswith('native-runtime-source.tar') for x in args)
    for arch in ('amd64','arm64'):
        for kind in ('runtime.cdx','builder.cdx','sbom-binding'):
            assert any(x.endswith(f'{arch}-{kind}.json') for x in args)
    (root/'draft').touch()
else: raise AssertionError(tool)
'''


class Orchestration(unittest.TestCase):
    def run_case(self, scenario, mode, ok, pushed, draft):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            checkout = root / "checkout"
            (checkout / "docs/releases").mkdir(parents=True)
            (checkout / f"docs/releases/{TAG}.md").write_text("Synthetic notes")
            tools = root / "bin"
            tools.mkdir()
            for name in ("python3", "skopeo", "git", "gh"):
                exe = tools / name
                exe.write_text("#!" + sys.executable + "\n" + MOCK)
                exe.chmod(0o700)
            env = dict(os.environ, PATH=str(tools) + ":" + os.environ["PATH"],
                       MOCK_ROOT=tmp, MOCK_SCENARIO=scenario, RUNNER_TEMP=tmp,
                       GITHUB_ACTOR="Certain1989", GH_TOKEN="synthetic-token")
            r = subprocess.run(["bash", str(HERE / "publish-release-ci.sh"), mode, *ARGS],
                               cwd=checkout, env=env, capture_output=True, timeout=20)
            self.assertEqual(r.returncode == 0, ok, r.stderr.decode())
            self.assertEqual((root / "push").exists(), pushed)
            self.assertEqual((root / "draft").exists(), draft)

    def test_verify(self):
        self.run_case("normal", "verify", True, False, False)

    def test_publish(self):
        self.run_case("normal", "publish", True, True, False)

    def test_stage_source_only(self):
        self.run_case("normal", "stage-source", True, False, True)

    def test_refusals(self):
        for scenario in ("transport", "preflight", "existing", "late-existing", "uncertain", "changed-ref", "local-copy", "stale", "source-unavailable"):
            with self.subTest(scenario=scenario):
                self.run_case(scenario, "publish", False, False, False)
        for scenario in ("partial", "private", "roundtrip-copy"):
            with self.subTest(scenario=scenario):
                self.run_case(scenario, "publish", False, True, False)


if __name__ == "__main__":
    unittest.main()
