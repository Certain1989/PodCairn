"""Offline input and issue-state tests; no live network or issue writes."""
import importlib.util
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
