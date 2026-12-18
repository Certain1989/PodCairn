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
CTX = {"GITHUB_ACTIONS": "true",
       "GITHUB_WORKFLOW_REF": f"{p.REPO}/.github/workflows/release.yaml@refs/heads/main",
       "GITHUB_WORKFLOW_SHA": REV, "GITHUB_REPOSITORY": p.REPO, "GITHUB_REPOSITORY_ID": str(p.REPO_ID),
       "GITHUB_REF": "refs/heads/main", "GITHUB_SHA": REV,
       "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_ACTOR": "Certain1989",
       "GITHUB_TRIGGERING_ACTOR": "Certain1989", "GITHUB_RUN_ATTEMPT": "1"}
RUN = {"id": 123, "run_attempt": 1, "repository": {"id": p.REPO_ID},
       "head_repository": {"id": p.REPO_ID}, "path": p.WORKFLOW, "event": "push",
       "head_branch": "main", "head_sha": REV, "status": "completed", "conclusion": "success",
       "run_started_at": "2026-01-01T10:00:00Z", "updated_at": "2026-01-01T10:05:00Z"}


def jobs_fixture():
    return [{"name": name, "id": i + 1, "run_id": 123, "run_attempt": 1, "head_sha": REV,
             "status": "completed", "conclusion": "success",
             "started_at": "2026-01-01T10:01:00Z", "completed_at": "2026-01-01T10:02:00Z"}
            for i, name in enumerate(sorted(p.JOBS))]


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

    def test_removed_local_publication_admission(self):
        for mode in ("manual-prepare", "manual-recheck", "publish"):
            with self.subTest(mode=mode), patch.object(p.subprocess, "check_output") as remote:
                with self.assertRaisesRegex(p.PreflightError, "invalid operation"):
                    p.main([mode, *ARGS, "unused"])
                remote.assert_not_called()
        for mode in ("prepare", "recheck"):
            with self.subTest(mode=mode), patch.dict(p.os.environ, {}, clear=True), patch.object(p.subprocess, "check_output") as remote:
                with self.assertRaisesRegex(p.PreflightError, "original owner dispatch"):
                    p.main([mode, *ARGS, "unused"])
                remote.assert_not_called()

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
        payload = lambda values: {"jobs": values, "total_count": len(values)}
        p.validate_jobs(payload(jobs), REV, "123", "1", RUN)
        for name in p.JOBS:
            if name in p.NATIVE_JOBS:
                invalid = [dict(job, conclusion="skipped") if job["name"] == name else job for job in jobs]
                with self.subTest(name=name), self.assertRaises(p.PreflightError):
                    p.validate_jobs(payload(invalid), REV, "123", "1", RUN)
        for entries in (jobs[:-1], jobs + jobs[:1],
                        [dict(job, head_sha="0" * 40) if job["name"] == "source-check" else job for job in jobs],
                        [dict(job, run_attempt=2) if job["name"] == "source-check" else job for job in jobs]):
            with self.assertRaises(p.PreflightError):
                p.validate_jobs(payload(entries), REV, "123", "1", RUN)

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

    def test_weekly_security_attempt_requires_fresh_source_security(self):
        jobs = []
        for i, original in enumerate(sorted(p.JOBS)):
            name = "classify-security" if original == "classify" else original
            needed = original in {"classify", "source-security"}
            is_check = original == "check"
            jobs.append({"name": name, "id": i + 1, "run_id": 123, "run_attempt": 1, "head_sha": REV,
                         "status": "in_progress" if is_check else "completed",
                         "conclusion": None if is_check else "success" if needed else "skipped",
                         "started_at": "2026-01-01T10:03:00Z" if is_check else "2026-01-01T10:01:00Z",
                         "completed_at": None if is_check else "2026-01-01T10:02:00Z"})
        record = dict(RUN, event="schedule", status="in_progress", conclusion=None)
        payload = {"jobs": jobs, "total_count": len(jobs)}
        p.validate_weekly_active_attempt(record, payload, REV, "123", "1", p.REPO_ID)
        for name, changes in (("source-security", {"conclusion": "failure"}),
                              ("source-security", {"started_at": "2025-12-31T23:59:00Z"}),
                              ("candidate", {"conclusion": "success"}),
                              ("check", {"status": "completed", "conclusion": "success"})):
            changed = [dict(job, **changes) if job["name"] == name else job for job in jobs]
            with self.subTest(name=name, changes=changes), self.assertRaises(p.PreflightError):
                p.validate_weekly_active_attempt(record, {"jobs": changed, "total_count": len(changed)},
                                                 REV, "123", "1", p.REPO_ID)

    def test_weekly_aggregate_matrix_inventory(self):
        from itertools import product
        record = dict(RUN, event="schedule", status="in_progress", conclusion=None)
        env = dict(CTX, EXPECTED_REVISION=REV, GITHUB_RUN_ID="123",
                   GITHUB_EVENT_NAME="schedule", GITHUB_EVENT_SCHEDULE="17 5 * * 1")
        # Independent expected job names, not the validator's matrix mapping.
        families = {"race": {f"race ({i})" for i in range(race.SHARD_COUNT)},
                    "filesystem": {"filesystem (ext4)", "filesystem (xfs)"},
                    "qualification": {"qualification (ubuntu-24.04, amd64)",
                                      "qualification (ubuntu-24.04-arm, arm64)"},
                    "image-smoke": {"image-smoke (ubuntu-24.04, amd64)",
                                    "image-smoke (ubuntu-24.04-arm, arm64)"}}
        base = {"classify-security", "source-security", "source-check", "check",
                "candidate", "deep", "race-compile"}

        def inventory(names):
            return [{"name": name, "id": i + 1, "run_id": 123,
                     "run_attempt": 1, "head_sha": REV,
                     "status": "in_progress" if name == "check" else "completed",
                     "conclusion": None if name == "check" else
                         "success" if name in {"classify-security", "source-security"} else "skipped",
                     "started_at": "2026-01-01T10:03:00Z" if name == "check" else
                         "2026-01-01T10:01:00Z",
                     "completed_at": None if name == "check" else "2026-01-01T10:02:00Z"}
                    for i, name in enumerate(sorted(names))]

        def diagnostic(jobs, rec=record):
            p.validate_weekly_active_attempt(rec, {"jobs": jobs, "total_count": len(jobs)},
                                             REV, "123", "1", p.REPO_ID)

        def admit(jobs, rec=record):
            with patch.object(p, "api", return_value=rec), \
                    patch.object(p, "paginated", return_value={"jobs": jobs, "total_count": len(jobs)}):
                p.check_attempt(env)

        for collapsed in product((False, True), repeat=4):
            names = base.copy()
            for (marker, members), collapse in zip(families.items(), collapsed):
                names |= {marker} if collapse else members
            with self.subTest(collapsed=collapsed):
                jobs = inventory(names)
                diagnostic(jobs)
                with self.assertRaisesRegex(p.PreflightError, "complete admitted inventory"):
                    admit(jobs)
                # Neither weekly route is release admission, even with a
                # successful completed run and aggregate.
                completed = [dict(job, status="completed", conclusion="success")
                             if job["name"] == "check" else job for job in jobs]
                with self.assertRaises(p.PreflightError):
                    p.validate_jobs({"jobs": completed, "total_count": len(completed)},
                                    REV, "123", "1", dict(RUN, event="schedule"), release=True)
                for marker, members in families.items():
                    mixed = names | members | {marker}
                    with self.assertRaises(p.PreflightError):
                        diagnostic(inventory(mixed))
                for name in names - {"check"}:
                    with self.assertRaises(p.PreflightError):
                        diagnostic(inventory(names - {name}))
                for name in names - {"check", "classify-security", "source-security"}:
                    for conclusion in ("success", "failure", "cancelled"):
                        with self.assertRaises(p.PreflightError):
                            diagnostic([dict(job, conclusion=conclusion) if job["name"] == name else job
                                   for job in jobs])
                for fields in ({"run_attempt": 2}, {"head_sha": "0" * 40},
                               {"conclusion": "failure"}, {"conclusion": "cancelled"},
                               {"started_at": "2025-12-31T23:59:00Z"}):
                    with self.assertRaises(p.PreflightError):
                        diagnostic([dict(job, **fields) if job["name"] == "source-security" else job
                               for job in jobs])
                with self.assertRaises(p.PreflightError):
                    diagnostic(jobs + [dict(jobs[0], id=999)])
                with self.assertRaises(p.PreflightError):
                    diagnostic(inventory(names | {"unexpected"}))
                with self.assertRaises(p.PreflightError):
                    diagnostic(jobs, dict(record, run_attempt=2))

    def test_race_inventory_and_release_gate(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        indices = list(range(race.SHARD_COUNT))
        self.assertIn("shard: ${{ fromJSON(needs.race-compile.outputs.matrix) }}", workflow)
        self.assertIn("timeout-minutes: ${{ matrix.shard == 0 && 20 || matrix.shard == 2 && 16 || 12 }}", workflow)
        self.assertIn('tools/race-shard.py --build-bundle', workflow)
        self.assertIn('tools/race-shard.py "$SHARD" --bundle', workflow)
        self.assertIn("race-compile", p.JOBS)
        self.assertIn("needs: [classify, source-check, source-security, race-compile, race, filesystem, candidate, image-smoke, qualification, deep]", workflow)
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

    def test_normal_workspace_changes_refresh_actual_runtime_role_evidence(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        qualification = workflow.split("  qualification:\n", 1)[1].split("\n  maintenance-incident:", 1)[0]
        self.assertNotIn('git diff --quiet HEAD^ HEAD --', workflow)
        self.assertGreaterEqual(workflow.count('git diff --quiet "$BASE" "$REVISION" --'), 9)
        inventory = qualification.split("      - name: Observe native provisioning and runtime test identities\n", 1)[1]
        guard = inventory.split("          echo 'requested=true'", 1)[0]
        for path in (".github/workflows/validate.yaml", "tools/normal-build-workspace.py",
                     "tools/normal-native-inputs.py", "tools/debian-native-packages.py",
                     "tools/workspace-bootstrap/main.go", "tools/workspace-bootstrap/main_test.go",
                     "tools/debian-inputs.json"):
            with self.subTest(path=path):
                self.assertIn(path, guard)
        self.assertIn("steps.runtime-role-inventory.outputs.requested == 'true'", qualification)
        self.assertIn("runtime-host-inputs.py", qualification)
        workspace = qualification.split("      - name: Verify workspace controls and install exact offline packages\n", 1)[1]
        self.assertIn("--mirror-output \"$RUNNER_TEMP/normal-native-mirror.tar\"", workspace)
        self.assertIn("--system-output \"$RUNNER_TEMP/normal-native-system\"", workspace)
        self.assertIn("context,plan_work,'build'", (HERE.parent / "tools/normal-build-workspace.py").read_text())
        selector = qualification.split("      - name: Select ordinary workspace input qualification\n", 1)[1]
        selector = selector.split("      - uses: actions/download-artifact@", 1)[0]
        self.assertIn('BASE: ${{ github.event.pull_request.base.sha }}', selector)
        checkout = qualification.split('      - uses: actions/checkout@', 1)[1].split('      - uses: actions/setup-go@', 1)[0]
        self.assertIn('fetch-depth: 0', checkout)
        self.assertIn('git diff --quiet "$BASE" "$REVISION" -- tools/normal-build-workspace.py', selector)
        self.assertIn('tools/debian-native-packages.py', selector)
        self.assertIn('tools/workspace-bootstrap/main.go', selector)
        upload = workspace.split("      - uses: actions/upload-artifact@", 1)[1]
        self.assertIn("${{ runner.temp }}/normal-native-mirror.tar", upload)
        self.assertIn("${{ runner.temp }}/normal-native-system/", upload)
        self.assertIn("compression-level: 0", upload)

    def test_native_experimental_refusal_is_event_independent(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        qualification = workflow.split("  qualification:\n", 1)[1].split("\n  maintenance-incident:", 1)[0]
        hold = qualification.split("      - name: Refuse incomplete native candidate admission\n", 1)[1]
        condition, script = hold.split("        run: |\n", 1)
        self.assertEqual(condition.strip(), "if: ${{ !cancelled() }}")
        script = textwrap.dedent(script.split("      - ", 1)[0])
        for event in ("pull_request", "push", "schedule", "workflow_dispatch"):
            with self.subTest(event=event):
                result = subprocess.run(["bash", "-e", "-c", script],
                                        env=dict(os.environ, GITHUB_EVENT_NAME=event),
                                        capture_output=True, timeout=5)
                self.assertNotEqual(result.returncode, 0)
        # Signed public indexes are input metadata, not an admitted producer.
        # Only this exact metadata transfer may precede the deliberate hold.
        pre, post = qualification.split("      - name: Refuse incomplete native candidate admission\n", 1)
        downloads = pre.split("actions/download-artifact@")[1:]
        for download in downloads:
            step = download.split("\n      - ", 1)[0]
            self.assertIn("name: native-indexes-${{ github.event.pull_request.head.sha }}-${{ github.run_attempt }}", step)
            self.assertIn("digest-mismatch: error", step)
            self.assertIn("steps.normal-workspace-selection.outputs.requested == 'true'", step)
        self.assertIn("actions/download-artifact@", post)
        self.assertLess(qualification.index("Refuse incomplete native candidate admission"),
                        qualification.index("qualify-native.sh"))

    def test_native_pipeline_has_one_same_run_construction_route(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        self.assertNotIn("application-qualification:", workflow)
        self.assertNotIn("qualification-path", workflow)
        self.assertNotIn("component_refresh", workflow)
        qualification = workflow.split("  qualification:\n", 1)[1].split("\n  maintenance-incident:", 1)[0]
        self.assertIn("needs: [classify, source-security]", qualification)
        self.assertIn("needs.source-security.result == 'success'", qualification)
        self.assertIn("ubuntu-24.04-arm", qualification)
        self.assertIn("native-source-${{ github.event.pull_request.head.sha || github.sha }}-${{ github.run_attempt }}", qualification)
        self.assertLess(qualification.index("actions/download-artifact@"), qualification.index("qualify-native.sh"))
        candidate = workflow.split("  candidate:\n", 1)[1].split("\n  image-smoke:", 1)[0]
        self.assertIn("needs: [classify, qualification, source-security]", candidate)
        self.assertIn("native-handoff.py merge", candidate)
        self.assertIn("release-sources.py bind", candidate)
        self.assertIn("native-handoff.py verify-inputs", candidate)
        self.assertNotIn('"$RUNNER_TEMP/native/{arch}/native.json"', candidate)
        self.assertLess(candidate.index("release-sources.py ci-retention"), candidate.index("actions/upload-artifact@"))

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

    def test_source_security_uploads_pinned_inputs_before_native_build(self):
        workflow = (HERE.parent / p.WORKFLOW).read_text()
        security = workflow.split("  source-security:\n", 1)[1].split("\n  race-compile:", 1)[0]
        self.assertIn("tools/decoder/fetch-source.sh", security)
        self.assertIn("native-security.py", security)
        self.assertIn("--ffmpeg-source", security)
        self.assertIn('ffmpeg_source="$evidence/ffmpeg-inputs"', security)
        self.assertIn('native-source-evidence/runtime', security)
        qualification = workflow.split("  qualification:\n", 1)[1].split("\n  maintenance-incident:", 1)[0]
        self.assertEqual(qualification.count('record-platform "$RUNNER_TEMP/native-source-evidence/runtime"'), 2)
        self.assertIn("retention-days: 35", security)
        qualification = workflow.split("  qualification:\n", 1)[1].split("\n  maintenance-incident:", 1)[0]
        self.assertLess(qualification.index("actions/download-artifact@"), qualification.index("qualify-native.sh"))
        self.assertIn('ffmpeg-source=$source_input', (HERE / 'decoder/qualify-native.sh').read_text())
        dockerfile = (HERE / 'decoder/Dockerfile.native').read_text()
        self.assertIn('COPY --from=ffmpeg-source /ffmpeg-9.1.tar.xz', dockerfile)
        self.assertIn('COPY --from=ffmpeg-source /native-notices/', dockerfile)
        self.assertIn('chmod 0444 /decoder/notices/*', dockerfile)
        self.assertNotIn('RUN sh fetch-source.sh', dockerfile)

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
