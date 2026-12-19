"""Offline input and issue-state tests; no live network or issue writes."""
import datetime
import hashlib
import importlib.util
import io
import os
import subprocess
import tempfile
import textwrap
import tarfile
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
                             ["apt-get -o APT::Update::Error-Mode=any update -qq"])
        workflow = (root / ".github/workflows/validate.yaml").read_text()
        self.assertIn("sudo apt-get -o APT::Update::Error-Mode=any update -qq", workflow)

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

    def test_alpine_drift(self):
        def archive(entries):
            data = "\n\n".join(f"P:{name}\nV:{value}" for name, value in entries.items()).encode()
            buf = io.BytesIO()
            with tarfile.open(fileobj=buf, mode="w:gz") as tar:
                info = tarfile.TarInfo("APKINDEX")
                info.size = len(data)
                tar.addfile(info, io.BytesIO(data))
            return buf.getvalue()
        pins = {"libcrypto3": "3.5.9-r2", "libssl3": "3.5.9-r2", "zlib": "1.4-r0",
                "ca-certificates": "20261020-r0", "ca-certificates-bundle": "20261020-r0"}
        dockerfile = "FROM golang:1.27.5-alpine3.24@sha256:" + "a"*64
        overlay = "ca_version=20261020-r0\n"
        branch = report.alpine_branch("version=v3.24\n")
        apk = b"synthetic APK bytes"
        digest = hashlib.sha256(apk).hexdigest()
        lock = "\n".join(f"{arch} {digest} {name} {value}" for arch in report.builder_pins.ARCHES
                         for name, value in pins.items() if not name.startswith("ca-certificates"))
        with patch.object(report.subprocess, "check_output", return_value="Digest: sha256:"+"a"*64), patch.object(report, "fetch_bytes", return_value=archive(pins)):
            self.assertEqual(report.builder_drift(dockerfile, overlay, lock, branch), [])
            self.assertEqual(report.builder_drift(dockerfile.replace("alpine3.24", "alpine"), overlay, lock, branch), [])
            with self.assertRaises(ValueError):
                report.builder_drift(dockerfile.replace("alpine3.24", "alpine3.25"), overlay, lock, branch)
        with patch.object(report.subprocess, "check_output", return_value="Digest: sha256:"+"b"*64), patch.object(report, "fetch_bytes", side_effect=lambda url: archive(dict(pins, zlib="1.4-r1")) if url.endswith("APKINDEX.tar.gz") else apk):
            changes = report.builder_drift(dockerfile, overlay, lock, branch)
            self.assertEqual(len(changes), 3)
            self.assertIn("digest changed", changes[0])
        with self.assertRaises(ValueError):
            report.apk_versions(archive({"zlib": "1.4-r0"}), pins)
        # A missing exact package does not hide the other architecture's drift.
        unavailable = []
        def fetch(url):
            if "x86_64" in url:
                raise OSError("synthetic unavailable")
            return archive(dict(pins, zlib="1.4-r1")) if url.endswith("APKINDEX.tar.gz") else b"changed"
        with patch.object(report.subprocess, "check_output", side_effect=OSError()), patch.object(report, "fetch_bytes", side_effect=fetch):
            changes = report.builder_drift(dockerfile, overlay, lock, branch, unavailable)
        self.assertEqual(len(changes), 1)
        self.assertEqual(unavailable, ["Go builder manifest", "Alpine x86_64 index", "Locked Alpine APK aarch64 zlib"])
        for bad in (lock + "\n" + lock.splitlines()[0], "\n".join(lock.splitlines()[:-1]), lock.replace(digest, "bad", 1), lock.replace("zlib 1.4-r0", "zlib 1.4-r1", 1)):
            with self.assertRaises(ValueError):
                report.builder_pins.parse(bad)


    def test_decoder_release_and_advisory_monitoring(self):
        html = b'<a href="ffmpeg-9.1.tar.xz">old</a><a href="ffmpeg-9.1.2.tar.xz">new</a><a href="ffmpeg-10.0-rc1.tar.xz">rc</a>'
        self.assertEqual(report.ffmpeg_releases(html), "9.1.2")
        self.assertEqual(report.ffmpeg_version("9.1"), report.ffmpeg_version("9.1.0"))
        with self.assertRaises(ValueError):
            report.ffmpeg_releases(b"no releases")
        self.assertIsNone(report.combine_advisories([], None))
        self.assertEqual(report.combine_advisories(None, ["CVE-2099-1234"]), ["CVE-2099-1234"])
        self.assertEqual(report.combine_advisories([], []), [])

    def test_decoder_builder_drift(self):
        lock = Path("tools/decoder/apks.lock").read_text()
        branch = report.alpine_branch(Path("tools/decoder/fetch-apk.sh").read_text())
        unavailable = []
        def versions(data, packages):
            return dict(packages, gcc="99.0-r0")
        with patch.object(report, "fetch_bytes", return_value=b"synthetic"), patch.object(report, "apk_versions", side_effect=versions):
            changes = report.decoder_drift(lock, branch, unavailable)
        self.assertEqual(len(changes), 2)
        self.assertEqual(unavailable, [])
        with patch.object(report, "fetch_bytes", side_effect=OSError()):
            self.assertEqual(report.decoder_drift(lock, branch, unavailable), [])
        self.assertEqual(len(unavailable), 2)

    def test_shared_alpine_retrieval_pin(self):
        branch = report.alpine_branch(Path("tools/decoder/fetch-apk.sh").read_text())
        overlay = Path("tools/patch-builder.sh").read_text()
        lock = Path("tools/builder-apks.lock").read_text()
        dockerfile = Path("Dockerfile").read_text()
        _, digest = report.pinned(r"golang:(\d+\.\d+\.\d+-alpine(?:\d+\.\d+)?)@(sha256:[a-f0-9]{64})", dockerfile)
        unavailable = []
        with patch.object(report.subprocess, "check_output", return_value="Digest: " + digest), \
                patch.object(report, "fetch_bytes", return_value=b"synthetic") as fetch, \
                patch.object(report, "apk_versions", side_effect=lambda data, packages: packages):
            self.assertEqual(report.builder_drift(dockerfile, overlay, lock, branch, unavailable), [])
            self.assertEqual(unavailable, [])
            self.assertEqual({call.args[0] for call in fetch.call_args_list}, {
                f"https://dl-cdn.alpinelinux.org/alpine/v{branch}/main/{arch}/APKINDEX.tar.gz"
                for arch in report.builder_pins.ARCHES})
        for malformed in ("", "version=latest\n", "version=v3.24\nversion=v3.25\n"):
            with self.assertRaises(ValueError):
                report.alpine_branch(malformed)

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
                        with patch.object(incident, "api", return_value=payload):
                            self.assertFalse(incident.current_evidence(older, recent, category, "10", "1",
                                                                       incident.relevant_run))
                            self.assertTrue(incident.current_evidence(older, recent, other, "10", "1",
                                                                      incident.relevant_run))
        for markers in (["classify", "classify-security"], ["classify", "classify"], []):
            payload = evidence([(name, "failure") for name in markers] + [("check", "failure")])
            with patch.object(incident, "api", return_value=payload):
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
