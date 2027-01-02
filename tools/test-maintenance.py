"""Offline input and issue-state tests; no live network or issue writes."""
import datetime
import importlib.util
import io
import json
import os
import subprocess
import tempfile
import textwrap
from unittest.mock import patch
from pathlib import Path
import unittest


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


report = load("maintenance-report")
incident = load("maintenance-incident")
db_age = load("check-db-age")


class Maintenance(unittest.TestCase):
    def test_advisory_fetch_retries_bounded_http_503(self):
        attempts = 0
        def retrieve(request, timeout):
            nonlocal attempts
            attempts += 1
            if attempts < 5:
                raise report.urllib.error.HTTPError(request.full_url, 503, 'unavailable', {}, None)
            return io.BytesIO(b'synthetic advisory bytes')
        with patch.object(report.urllib.request, 'urlopen', side_effect=retrieve), \
                patch.object(report.time, 'sleep') as sleep:
            self.assertEqual(report.fetch_bytes('https://example.invalid/advisories'), b'synthetic advisory bytes')
        self.assertEqual(attempts, 5)
        self.assertEqual([call.args[0] for call in sleep.call_args_list], [1, 2, 4, 8])

    def test_advisory_fetch_stops_after_bounded_http_503_retries(self):
        error = report.urllib.error.HTTPError('https://example.invalid/advisories', 503, 'unavailable', {}, None)
        with patch.object(report.urllib.request, 'urlopen', side_effect=error) as retrieve, \
                patch.object(report.time, 'sleep'):
            with self.assertRaises(report.urllib.error.HTTPError):
                report.fetch_bytes('https://example.invalid/advisories')
        self.assertEqual(retrieve.call_count, 5)

    def test_nvd_gets_more_time_and_still_fails_in_the_end(self):
        error = report.urllib.error.HTTPError(report.NVD, 503, 'unavailable', {}, None)
        with patch.object(report.urllib.request, 'urlopen', side_effect=error) as retrieve, \
                patch.object(report.time, 'sleep') as sleep:
            with self.assertRaises(report.urllib.error.HTTPError):
                report.nvd_records("cpe:2.3:a:synthetic:synthetic:1:*:*:*:*:*:*:*")
        self.assertEqual(retrieve.call_count, 9)
        self.assertEqual(sum(call.args[0] for call in sleep.call_args_list), 180)

    def test_runner_apt_update_failure_stops_provisioning(self):
        root = Path(__file__).resolve().parent.parent
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            log = work / "sudo.log"
            for name, body in {
                "dpkg-query": "exit 1\n",
                "sudo": 'printf "%s\\n" "$*" >> "$TEST_LOG"\nexit 42\n',
                "apt-cache": "exit 99\n",
            }.items():
                path = work / name
                path.write_text("#!/bin/sh\n" + body)
                path.chmod(0o700)
            result = subprocess.run(["bash", str(root / "tools/install-skopeo.sh")],
                                    env=dict(os.environ, PATH=str(work) + os.pathsep + os.environ["PATH"],
                                             TEST_LOG=str(log)), capture_output=True, timeout=10)
            self.assertEqual(result.returncode, 42)
            self.assertEqual(log.read_text().splitlines(),
                             ["apt-get -o Dir::Etc::sourcelist=/etc/apt/sources.list.d/ubuntu.sources -o Dir::Etc::sourceparts=- "
                              "-o APT::Update::Error-Mode=any update -qq"])
        workflow = (root / ".github/workflows/validate.yaml").read_text()
        self.assertIn("sudo apt-get -o Dir::Etc::sourcelist=/etc/apt/sources.list.d/ubuntu.sources -o Dir::Etc::sourceparts=- "
                      "-o APT::Update::Error-Mode=any update -qq", workflow)

    def test_repository_pins_and_runner_transport_versions(self):
        root = Path(__file__).resolve().parents[1]
        cwd = os.getcwd()
        os.chdir(root)
        try:
            pins = report.manifest()
        finally:
            os.chdir(cwd)
        self.assertRegex(pins["trivy"], r"^v\d+\.\d+\.\d+$")
        self.assertRegex(pins["govulncheck"], r"^v\d+\.\d+\.\d+$")
        self.assertRegex(pins["go"], r"^\d+\.\d+\.\d+$")
        for output, expected in (("skopeo version 1.13.3\n", "1.13.3"),
                                 ("skopeo version 1.21.0-dev\n", "1.21.0")):
            self.assertEqual(report.skopeo_version(output), expected)
        for output in ("skopeo version 1.21.0-rc1\n", "skopeo version 1.21\n", "podman 5.0.0\n"):
            with self.assertRaises(ValueError):
                report.skopeo_version(output)
        with tempfile.TemporaryDirectory() as tmp:
            fake = Path(tmp, "skopeo")
            for output, code in (("skopeo version 1.21.0-dev", 0), ("skopeo version 1.13.3", 0),
                                 ("skopeo version 1.13.2", 1), ("skopeo version 1.21.0-rc1", 1)):
                fake.write_text(f"#!/bin/sh\necho '{output}'\n")
                fake.chmod(0o700)
                script = f"fail(){{ echo \"$*\" >&2; exit 1; }}; source '{root}/tools/oci-transport.sh'; require_skopeo"
                result = subprocess.run(["bash", "-c", script], capture_output=True, timeout=10,
                                        env=dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"]))
                self.assertEqual(result.returncode, code, (output, result.stderr))

    def test_db_age(self):
        now = datetime.datetime(2026, 12, 1, 12, tzinfo=datetime.timezone.utc)
        for age in (datetime.timedelta(0), datetime.timedelta(days=7)):
            updated = now - age
            self.assertEqual(db_age.require_recent({"UpdatedAt": updated.isoformat()}, "UpdatedAt", now), updated)
        for age, message in ((datetime.timedelta(seconds=-1), "future-dated"),
                             (datetime.timedelta(days=7, seconds=1), "older than seven days")):
            with self.assertRaisesRegex(ValueError, message):
                db_age.require_recent({"UpdatedAt": (now-age).isoformat()}, "UpdatedAt", now)
        for data in ({}, {"UpdatedAt": None}, {"UpdatedAt": "not a date"}, {"UpdatedAt": "2026-12-01T12:00:00"}):
            with self.assertRaisesRegex(ValueError, "missing or malformed"):
                db_age.require_recent(data, "UpdatedAt", now)

    def test_probe(self):
        self.assertEqual(report.sqlite_version("probe: SQLite version=3.54.1 source=synthetic"), "3.54.1")
        for text in ("", "SQLite version=bad source=", "SQLite version=3.1.1 source=\nSQLite version=3.1.2 source="):
            with self.assertRaises(ValueError):
                report.sqlite_version(text)

    def test_nvd(self):
        data = {"totalResults": 1, "startIndex": 0, "vulnerabilities": [{"cve": {"id": "CVE-2099-12345"}}]}
        self.assertEqual(report.cve_ids(data), ["CVE-2099-12345"])
        self.assertEqual(report.cve_ids(dict(data, totalResults=0, vulnerabilities=[])), [])
        with self.assertRaises(ValueError):
            report.cve_ids(dict(data, totalResults=2))
        with self.assertRaises(ValueError):
            report.cve_ids(dict(data, vulnerabilities=[{"cve": {"id": "untrusted text"}}]))

    def test_upstream_advisories(self):
        html = b"""<table><tr><td>CVE-2099-12345<td><a>3.54.2</a> (date)<td>synthetic
        <tr><td>CVE-2099-12346<td>3.54.0<td>synthetic
        <tr><td>CVE-2099-12347<td>Not a bug in the core SQLite library<td>synthetic
        <tr><td>CVE-2099-12348<td>unknown<td>synthetic</table>"""
        self.assertEqual(report.upstream_cves(html, "3.54.1"), ["CVE-2099-12345", "CVE-2099-12348"])
        with self.assertRaises(ValueError):
            report.upstream_cves(b"<html>unavailable</html>", "3.54.1")

    def test_decoder_release_and_advisory_monitoring(self):
        html = b'<a href="ffmpeg-9.1.tar.xz">old</a><a href="ffmpeg-9.1.2.tar.xz">new</a><a href="ffmpeg-10.0-rc1.tar.xz">rc</a>'
        self.assertEqual(report.ffmpeg_releases(html), "9.1.2")
        self.assertEqual(report.ffmpeg_version("9.1"), report.ffmpeg_version("9.1.0"))
        with self.assertRaises(ValueError):
            report.ffmpeg_releases(b"no releases")
        self.assertIsNone(report.combine_advisories([], None))
        self.assertEqual(report.combine_advisories(None, ["CVE-2099-1234"]), ["CVE-2099-1234"])
        self.assertEqual(report.combine_advisories([], []), [])

    def test_inventory_classification(self):
        unavailable = []
        self.assertEqual(report.collect("synthetic success", lambda: [], unavailable), [])
        self.assertEqual(report.inventory_status([], [], unavailable), 0)
        self.assertEqual(report.inventory_status(["CVE-2099-1234"], [], []), 1)
        self.assertEqual(report.collect("synthetic failure", lambda: (_ for _ in ()).throw(OSError()), unavailable), None)
        self.assertEqual(report.collect("independent success", lambda: ["value"], unavailable), ["value"])
        self.assertEqual(report.inventory_status([], [], unavailable), 1)

    def test_classification_independence(self):
        self.assertEqual(report.classifications([], [], [], ["synthetic update"]),
                         {"advisory": "pass", "availability": "pass", "drift": "review"})
        self.assertEqual(report.classifications(None, [], ["unavailable"], []),
                         {"advisory": "unknown", "availability": "fail", "drift": "none"})
        self.assertEqual(report.classifications(["CVE-2099-1234"], None, ["unavailable"], []),
                         {"advisory": "fail", "availability": "fail", "drift": "none"})

    def test_nvd_pagination(self):
        def page(start, ident, total=2, status="Analyzed"):
            return {"totalResults": total, "startIndex": start, "vulnerabilities": [{"cve": {
                "id": ident, "vulnStatus": status, "descriptions": [{"lang": "en", "value": "synthetic"}],
                "configurations": [], "references": []}}]}
        one, two = page(0, "CVE-2099-1234"), page(1, "CVE-2099-1235")
        with patch.object(report, "fetch", side_effect=[one, two]):
            self.assertEqual(report.nvd_matches("synthetic"), ["CVE-2099-1234", "CVE-2099-1235"])
        with patch.object(report, "fetch", side_effect=[one, page(1, "CVE-2099-1235", status="Rejected")]):
            records = report.nvd_records("synthetic")
            self.assertEqual([row['id'] for row in records], ["CVE-2099-1234", "CVE-2099-1235"])
            self.assertEqual(records[1]['vulnStatus'], 'Rejected')
        for bad in (dict(two, startIndex=0), dict(two, totalResults=3), page(1, "CVE-2099-1234")):
            with patch.object(report, "fetch", side_effect=[one, bad]), self.assertRaises(ValueError):
                report.nvd_matches("synthetic")
        with patch.object(report, "fetch", return_value={"totalResults": 1, "startIndex": 0,
                "vulnerabilities": [{"cve": None}]}), self.assertRaisesRegex(ValueError, "incomplete NVD"):
            report.nvd_records("synthetic")

    def test_incident_categories(self):
        run = {"id": 1, "run_attempt": 2, "head_sha": "1"*40}
        def evidence(**results):
            jobs = [{"name": name, "id": i, "run_id": 1, "run_attempt": 2, "head_sha": run["head_sha"],
                     "status": "completed", "conclusion": result} for i, (name, result) in enumerate(results.items(), 1)]
            return {"jobs": jobs, "total_count": len(jobs)}
        weekly = evidence(**{"race-compile": "skipped", "check": "success"})
        full = evidence(**{"race-compile": "success", "check": "failure"})
        self.assertIsNone(incident.job_evidence(weekly, run, "validation"))
        self.assertEqual(incident.job_evidence(weekly, run, "validation-security"), "pass")
        self.assertEqual(incident.job_evidence(full, run, "validation"), "fail")
        self.assertIsNone(incident.job_evidence(full, run, "validation-security"))
        inventory = evidence(advisory="skipped", availability="failure")
        self.assertIsNone(incident.job_evidence(inventory, run, "inventory-advisory"))
        self.assertEqual(incident.job_evidence(inventory, run, "inventory"), "fail")
        with self.assertRaises(ValueError):
            incident.job_evidence(weekly, dict(run, run_attempt=3), "validation")

    def test_validation_schedule_witness(self):
        older = {"id": 10, "run_attempt": 1, "run_number": 10, "event": "schedule",
                 "head_branch": "main", "path": ".github/workflows/validate.yaml",
                 "repository": {"id": incident.REPO_ID}, "head_repository": {"id": incident.REPO_ID},
                 "head_sha": "1"*40}
        newer = dict(older, id=11, run_number=11, status="completed", conclusion="failure")

        def evidence(results):
            jobs = [{"name": name, "id": i, "run_id": newer["id"],
                     "run_attempt": newer["run_attempt"], "head_sha": newer["head_sha"],
                     "status": "completed", "conclusion": result}
                    for i, (name, result) in enumerate(results, 1)]
            return {"jobs": jobs, "total_count": len(jobs)}

        recent = {"total_count": 1, "workflow_runs": [newer]}
        for marker, category in (("classify", "validation"), ("classify-security", "validation-security")):
            other = "validation" if category == "validation-security" else "validation-security"
            for classifier_result in ("success", "failure", "skipped", "cancelled"):
                for aggregate in ("success", "failure"):
                    # Monthly early failures and normal weekly runs can both
                    # have a skipped compiler. The witness determines identity.
                    compiler = ("success" if marker == "classify" and classifier_result == "success"
                                else "skipped")
                    payload = evidence([(marker, classifier_result), ("race-compile", compiler),
                                        ("check", aggregate), ("maintenance-incident", "success")])
                    with self.subTest(marker=marker, classifier=classifier_result, aggregate=aggregate):
                        self.assertEqual(incident.job_evidence(payload, newer, category),
                                         "pass" if aggregate == "success" else "fail")
                        self.assertIsNone(incident.job_evidence(payload, newer, other))
                        with patch.object(incident, "paginated", return_value=payload):
                            self.assertFalse(incident.current_evidence(older, recent, category, "10", "1",
                                                                       incident.relevant_run))
                            self.assertTrue(incident.current_evidence(older, recent, other, "10", "1",
                                                                      incident.relevant_run))
        for markers in (["classify", "classify-security"], ["classify", "classify"], []):
            payload = evidence([(name, "failure") for name in markers] + [("check", "failure")])
            with patch.object(incident, "paginated", return_value=payload):
                for key in ("validation", "validation-security"):
                    with self.assertRaises(ValueError):
                        incident.current_evidence(older, recent, key, "10", "1", incident.relevant_run)
        for marker in ("classify", "classify-security"):
            payload = evidence([(marker, "failure"), ("check", "cancelled")])
            self.assertIsNone(incident.job_evidence(payload, newer, "validation"))
            self.assertIsNone(incident.job_evidence(payload, newer, "validation-security"))
        # Historical full/weekly evidence remains meaningful without a witness.
        for compiler, category in (("success", "validation"), ("failure", "validation"),
                                   ("cancelled", "validation"), ("skipped", "validation-security")):
            payload = evidence([("race-compile", compiler), ("check", "failure")])
            self.assertEqual(incident.job_evidence(payload, newer, category), "fail")
        workflow = (Path(__file__).resolve().parent.parent / ".github/workflows/validate.yaml").read_text()
        self.assertIn("name: ${{ github.event_name == 'schedule' && github.event.schedule == '17 5 * * 1' && 'classify-security' || 'classify' }}", workflow)

    def test_incident_order(self):
        run = {"id": 123, "run_attempt": 2, "run_number": 4, "event": "schedule", "head_branch": "main",
               "path": ".github/workflows/validate.yaml", "repository": {"id": incident.REPO_ID},
               "head_repository": {"id": incident.REPO_ID}}
        newer = dict(run, id=124, run_number=5, status="completed", conclusion="success")
        self.assertFalse(incident.current_evidence(run, {"total_count": 1, "workflow_runs": [newer]}, "validation", "123", "2"))
        self.assertTrue(incident.current_evidence(run, {"total_count": 1, "workflow_runs": [newer]}, "validation", "123", "2", lambda other, key: False))
        for other in (dict(newer, conclusion="cancelled"), dict(newer, status="in_progress"),
                      dict(newer, run_number=3), dict(newer, event="pull_request")):
            self.assertTrue(incident.current_evidence(run, {"total_count": 1, "workflow_runs": [other]}, "validation", "123", "2"))
        for current, payload, attempt in ((dict(run, head_branch="other"), {"total_count": 0, "workflow_runs": []}, "2"),
                                           (run, {"total_count": 1, "workflow_runs": []}, "2"),
                                           (run, {"total_count": 0, "workflow_runs": []}, "1")):
            with self.assertRaises(ValueError):
                incident.current_evidence(current, payload, "validation", "123", attempt)

    def test_disabled_issues_record_summary_and_artifact(self):
        current = {"id": 123, "run_attempt": 1, "run_number": 400, "event": "schedule", "head_branch": "main",
                   "path": ".github/workflows/maintenance.yaml", "repository": {"id": incident.REPO_ID},
                   "head_repository": {"id": incident.REPO_ID}, "created_at": "2026-12-14T06:00:00Z"}
        # More than one page of older completed history must not fail closed.
        older = [dict(current, id=100 + n, run_number=n, status="completed", conclusion="success")
                 for n in range(1, 151)]
        def api(path):
            if path.endswith("/actions/runs/123"):
                return current
            self.assertEqual(path, "repos/" + incident.REPO)
            return {"id": incident.REPO_ID, "has_issues": False}
        def paginated(path, field):
            self.assertEqual(field, "workflow_runs")
            return {"total_count": len(older), "workflow_runs": older}
        for status in ("fail", "pass"):
            with tempfile.TemporaryDirectory() as tmp, \
                    patch.object(incident, "api", side_effect=api), \
                    patch.object(incident, "paginated", side_effect=paginated), \
                    patch.object(incident.subprocess, "run") as write, \
                    patch.object(incident.subprocess, "check_output") as read, \
                    patch.dict(os.environ, {"GITHUB_STEP_SUMMARY": tmp + "/summary", "INCIDENT_DIR": tmp}):
                incident.main("inventory", status, "123", "1")
                write.assert_not_called()
                read.assert_not_called()
                summary = Path(tmp, "summary").read_text()
                self.assertIn(incident.KEYS["inventory"], summary)
                self.assertIn("actions/runs/123/attempts/1", summary)
                record = json.loads(Path(tmp, "maintenance-incident-inventory.json").read_text())
                self.assertEqual((record["key"], record["status"]), ("inventory", status))
        with patch.object(incident, "api", return_value={"id": 1, "has_issues": False}):
            with self.assertRaises(ValueError):
                incident.record_incident("unknown", "fail", "https://example.invalid", {})

    def test_paginated_job_inventory(self):
        jobs = [{"id": n, "name": f"race ({n})", "run_id": 7, "run_attempt": 1, "head_sha": "a" * 40,
                 "status": "completed", "conclusion": "success"} for n in range(120)]
        jobs.append({"id": 998, "name": "classify", "run_id": 7, "run_attempt": 1, "head_sha": "a" * 40,
                     "status": "completed", "conclusion": "success"})
        jobs.append({"id": 999, "name": "check", "run_id": 7, "run_attempt": 1, "head_sha": "a" * 40,
                     "status": "completed", "conclusion": "failure"})
        pages = [{"total_count": len(jobs), "jobs": jobs[:100]}, {"total_count": len(jobs), "jobs": jobs[100:]}]
        with patch.object(incident.subprocess, "check_output", return_value=json.dumps(pages)) as call:
            payload = incident.paginated("actions/runs/7/attempts/1/jobs?per_page=100", "jobs")
        self.assertIn("--paginate", call.call_args.args[0])
        run = {"id": 7, "run_attempt": 1, "head_sha": "a" * 40}
        self.assertEqual(incident.job_evidence(payload, run, "validation"), "fail")

    def test_publication_failure_is_actionable(self):
        link = "https://example.invalid/synthetic-run"
        for action in ("create", "update", "close"):
            for error in (subprocess.CalledProcessError(1, ["gh"]), subprocess.TimeoutExpired(["gh"], 30)):
                with patch.object(incident.subprocess, "run", side_effect=error) as call:
                    with self.assertRaisesRegex(RuntimeError, f"publication failed.*inventory-advisory, {action}"):
                        incident.publish_incident("inventory-advisory", action, 17, link)
                    self.assertEqual(call.call_count, 1)

    def test_independent_incident_reporting(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/maintenance.yaml").read_text()
        script = textwrap.dedent(workflow.split("- name: Report or close maintenance incident", 1)[1].split("run: |\n", 1)[1])
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake = root / "python3"
            fake.write_text("#!/bin/sh\nprintf '%s %s\\n' \"$3\" \"$4\" >> \"$CALLS\"\n[ \"$3\" != inventory ]\n")
            fake.chmod(0o700)
            calls = root / "calls"
            for availability, advisory, expected_status, expected_calls in (
                ("failure", "failure", 1, ["inventory fail", "inventory-advisory fail"]),
                ("cancelled", "failure", 0, ["inventory-advisory fail"]),
                ("failure", "skipped", 1, ["inventory fail"]),
            ):
                calls.write_text("")
                env = dict(os.environ, PATH=f"{root}:{os.environ['PATH']}", CALLS=str(calls),
                           AVAILABILITY=availability, ADVISORY=advisory, GITHUB_RUN_ID="1", GITHUB_RUN_ATTEMPT="1")
                result = subprocess.run(["bash", "-c", script], env=env, capture_output=True, timeout=5)
                self.assertEqual(result.returncode, expected_status, result.stderr)
                self.assertEqual(calls.read_text().splitlines(), expected_calls)

    def test_incident(self):
        key = "validation"
        issue = {"number": 17, "title": incident.KEYS[key], "body": f"<!-- podcairn-maintenance:{key} -->\n\nSynthetic",
                 "user": {"login": "github-actions[bot]"}}
        self.assertEqual(incident.plan([], key, "fail"), ("create", None))
        self.assertEqual(incident.plan([], key, "pass"), ("none", None))
        self.assertEqual(incident.plan([issue], key, "fail"), ("update", 17))
        self.assertEqual(incident.plan([issue], key, "pass"), ("close", 17))
        self.assertEqual(incident.plan([dict(issue, user={"login": "someone"})], key, "pass"), ("none", None))
        with self.assertRaises(ValueError):
            incident.plan([issue, dict(issue, number=18)], key, "pass")


if __name__ == "__main__":
    unittest.main()
