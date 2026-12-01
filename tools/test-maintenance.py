"""Offline input and issue-state tests; no live network or issue writes."""
import importlib.util
import io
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


class Maintenance(unittest.TestCase):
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
        dockerfile = "FROM golang:1.27.4-alpine@sha256:" + "a"*64
        overlay = "ca_version=20261020-r0\nfor package in libcrypto3-3.5.9-r2 libssl3-3.5.9-r2 zlib-1.4-r0; do\nhttps://example.invalid/alpine/v3.24/main/"
        with patch.object(report.subprocess, "check_output", return_value="Digest: sha256:"+"a"*64), patch.object(report, "fetch_bytes", return_value=archive(pins)):
            self.assertEqual(report.builder_drift(dockerfile, overlay), [])
        with patch.object(report.subprocess, "check_output", return_value="Digest: sha256:"+"b"*64), patch.object(report, "fetch_bytes", return_value=archive(dict(pins, zlib="1.4-r1"))):
            changes = report.builder_drift(dockerfile, overlay)
            self.assertEqual(len(changes), 3)
            self.assertIn("digest changed", changes[0])
        with self.assertRaises(ValueError):
            report.apk_versions(archive({"zlib": "1.4-r0"}), pins)

    def test_incident(self):
        key = "validation"
        issue = {"number": 17, "title": incident.KEYS[key], "body": f"<!-- podcairn-maintenance:{key} -->\n\nSynthetic",
                 "user": {"login": "github-actions[bot]"}}
        self.assertEqual(incident.plan([], key, "fail"), ("create", None))
        self.assertEqual(incident.plan([], key, "pass"), ("none", None))
        self.assertEqual(incident.plan([issue], key, "fail"), ("keep", 17))
        self.assertEqual(incident.plan([issue], key, "pass"), ("close", 17))
        self.assertEqual(incident.plan([dict(issue, user={"login": "someone"})], key, "pass"), ("none", None))
        with self.assertRaises(ValueError):
            incident.plan([issue, dict(issue, number=18)], key, "pass")


if __name__ == "__main__":
    unittest.main()
