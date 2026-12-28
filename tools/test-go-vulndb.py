"""Synthetic Go database, scanner execution and exact-binary receipt controls."""
import datetime as dt
import hashlib
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
import zipfile


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


db = load("go-vulndb")
evidence = load("release-scan-evidence")
OLD = "2020-01-01T00:00:00Z"
ID = "GO-2020-9999"
MODULE = "example.invalid/synthetic"
METADATA = "/synthetic/scanner: go1.27.5\n\tpath\tgolang.org/x/vuln/cmd/govulncheck\n\tmod\tgolang.org/x/vuln\tv1.10.0\th1:synthetic\n"


def contents():
    return {"index/db.json": {"modified": OLD},
            "index/vulns.json": [{"id": ID, "modified": OLD, "aliases": []}],
            "index/modules.json": [{"path": MODULE, "vulns": [{"id": ID, "modified": OLD}]}],
            f"ID/{ID}.json": {"id": ID, "modified": OLD, "affected": [
                {"package": {"ecosystem": "Go", "name": MODULE}}]}}


def make_zip(path, values):
    with zipfile.ZipFile(path, "w") as z:
        for name, value in values.items():
            z.writestr(name, json.dumps(value))


class GoDatabase(unittest.TestCase):
    def test_large_exact_runtime_module_scope(self):
        scope = {'stdlib': 'go1.27.5', 'toolchain': 'go1.27.5',
                 **{f'example.invalid/mod{i}': 'v1.0.0' for i in range(279)}}
        self.assertEqual(len(scope), 281)
        self.assertEqual(db.validate_module_scope(scope), scope)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / 'db/index').mkdir(parents=True)
            (root / 'db/ID').mkdir()
            row = {'id': ID, 'affected': [{'package': {'name': 'example.invalid/mod278'}}]}
            (root / 'db/ID' / (ID + '.json')).write_text(json.dumps(row))
            (root / 'db/index/modules.json').write_text(json.dumps([
                {'path': 'example.invalid/mod278', 'vulns': [{'id': ID}]}]))
            records = db.relevant_records(root, scope)
            self.assertEqual(records, {ID: row})
            self.assertEqual(db.record_projection(scope, records), db.relevant_projection(root, scope))
        excessive = {'stdlib': 'go1.27.5', 'toolchain': 'go1.27.5',
                     **{f'example.invalid/mod{i}': 'v1.0.0' for i in range(1025)}}
        with self.assertRaises(ValueError):
            db.validate_module_scope(excessive)

    def test_complete_old_snapshot(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            archive, target = root / "archive.zip", root / "db"
            target.mkdir()
            make_zip(archive, contents())
            modified, entries = db.unpack(archive, target, db.utc_now())
            self.assertEqual(modified, OLD)
            self.assertEqual(set(entries), set(contents()))
            for path, digest in entries.items():
                self.assertEqual(db.digest(target / path), digest)

    def test_multiple_affected_entries_per_module(self):
        for scenario in ("matching", "missing-index-entry", "surplus-index-entry"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                archive, target = root / "archive.zip", root / "db"
                target.mkdir()
                values = contents()
                affected = values[f"ID/{ID}.json"]["affected"]
                affected.append({"package": {"ecosystem": "Go", "name": MODULE},
                                 "ranges": [{"type": "SEMVER", "events": [{"introduced": "1.0.0"}, {"fixed": "1.2.0"}]}]})
                refs = values["index/modules.json"][0]["vulns"]
                if scenario != "missing-index-entry":
                    refs.append({"id": ID, "modified": OLD, "fixed": "1.2.0"})
                if scenario == "surplus-index-entry":
                    refs.append({"id": ID, "modified": OLD, "fixed": "1.3.0"})
                make_zip(archive, values)
                if scenario == "matching":
                    db.unpack(archive, target, db.utc_now())
                else:
                    with self.assertRaisesRegex(ValueError, "multiplicity mismatch"):
                        db.unpack(archive, target, db.utc_now())

    def test_invalid_snapshots(self):
        for scenario in ("missing", "empty", "wrong-id", "wrong-module", "unindexed", "traversal", "future"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                archive, target = root / "archive.zip", root / "db"
                target.mkdir()
                values = contents()
                if scenario == "missing":
                    del values[f"ID/{ID}.json"]
                elif scenario == "empty":
                    values["index/modules.json"] = []
                elif scenario == "wrong-id":
                    values[f"ID/{ID}.json"]["id"] = "GO-2020-9998"
                elif scenario == "wrong-module":
                    values["index/modules.json"][0]["path"] = "example.invalid/other"
                elif scenario == "unindexed":
                    values["index/vulns.json"] = []
                elif scenario == "traversal":
                    values["../outside.json"] = {}
                elif scenario == "future":
                    values["index/db.json"]["modified"] = "2099-01-01T00:00:00Z"
                make_zip(archive, values)
                with self.assertRaises(ValueError):
                    db.unpack(archive, target, db.utc_now())
                self.assertFalse((root / "outside.json").exists())

    def test_fetch_scan_and_receipt(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "snapshot"
            def curl(cmd, **kwargs):
                self.assertEqual(cmd[-1], db.SOURCE)
                make_zip(Path(cmd[cmd.index("--output") + 1]), contents())
                return "200"
            with patch.object(db.subprocess, "check_output", side_effect=curl):
                db.fetch(root)
            binary = Path(tmp) / "synthetic-binary"
            binary.write_bytes(b"not a real executable")
            try:
                with patch.object(db.subprocess, "check_output", side_effect=[METADATA, f"/synthetic/binary: go1.27.5\n\tpath\t{MODULE}\n\tmod\t{MODULE}\tv1.0.0\n"]), \
                        patch.object(db.subprocess, "run") as scanner:
                    db.scan(root, Path("/synthetic/scanner"), ["-mode=binary", str(binary)])
                    scanner.assert_called_once_with(["/synthetic/scanner", "-db", (root / "db").as_uri(), "-mode=binary", str(binary)], check=True)
                receipt = json.loads((root / "scan.json").read_text())
                self.assertEqual(receipt["binary_sha256"], hashlib.sha256(binary.read_bytes()).hexdigest())
                self.assertEqual(receipt["modified"], OLD)
                self.assertEqual(receipt["sha256"], db.digest(root / "vulndb.zip"))
                self.assertEqual(receipt["module_scope"], {"stdlib": "go1.27.5", "toolchain": "go1.27.5", MODULE: "v1.0.0"})
                self.assertEqual(receipt["relevant_sha256"], db.relevant_projection(root, receipt["module_scope"]))
                with patch.object(db.subprocess, "check_output", side_effect=[METADATA, f"/synthetic/binary: go1.27.5\n\tpath\t{MODULE}\n\tmod\t{MODULE}\tv1.0.0\n"]), \
                        patch.object(db.subprocess, "run", side_effect=subprocess.CalledProcessError(3, "synthetic-scanner")):
                    with self.assertRaises(subprocess.CalledProcessError):
                        db.scan(root, Path("/synthetic/scanner"), ["-mode=binary", str(binary)])
                self.assertFalse((root / "scan.json").exists())
                path = root / "db/index/db.json"
                path.chmod(0o600)
                path.write_bytes(b"{}")
                with self.assertRaisesRegex(ValueError, "contents changed"):
                    db.verify(root)
            finally:
                for directory in (root / "db", root / "db/index", root / "db/ID"):
                    directory.chmod(0o700)

    def test_module_projection_and_current_comparison(self):
        scope = {'stdlib': 'go1.27.5', 'toolchain': 'go1.27.5', MODULE: 'v1.0.0'}
        now = db.utc_now()
        base = contents()
        unrelated = 'GO-2020-9998'
        more = contents()
        more['index/vulns.json'].append({'id': unrelated, 'modified': OLD})
        more['index/modules.json'].append({'path': 'example.invalid/other', 'vulns': [{'id': unrelated, 'modified': OLD}]})
        more[f'ID/{unrelated}.json'] = {'id': unrelated, 'modified': OLD, 'affected': [{'package': {'ecosystem': 'Go', 'name': 'example.invalid/other'}}]}
        changed = contents(); changed[f'ID/{ID}.json']['details'] = 'synthetic change'
        for name, value in (('same', base), ('unrelated', more), ('changed', changed)):
            with self.subTest(name=name), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp) / 'snapshot'
                def curl(cmd, **kwargs):
                    make_zip(Path(cmd[cmd.index('--output') + 1]), value)
                    return '200'
                with patch.object(db.subprocess, 'check_output', side_effect=curl):
                    db.fetch(root)
                fresh = db.verify(root)
                projection = db.relevant_projection(root, scope)
                if name == 'same':
                    prior = {'go_db_sha256': fresh['sha256'], 'go_db_retrieved': fresh['retrieved'],
                             'go_module_scope': scope, 'go_relevant_sha256': projection}
                if name == 'changed':
                    with self.assertRaisesRegex(ValueError, 'content changed'):
                        evidence.compare_current_go([prior], root, db.utc_now())
                else:
                    evidence.compare_current_go([prior], root, db.utc_now())
        for metadata in ('not Go build info', '/binary: go1.27.5\n\tpath\tsynthetic\n\tdep\tbad\tv1.0.0\n\t=>\tlocal\t(devel)\n',
                         '/binary: go1.27.5\n\tpath\tsynthetic\n\tdep\tbad\tv1.0.0\n\tdep\tbad\tv1.0.1\n'):
            with patch.object(db.subprocess, 'check_output', return_value=metadata), self.assertRaises(ValueError):
                db.binary_module_scope(Path('/synthetic/binary'))

    def test_failed_authoritative_fetch(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "snapshot"
            with patch.object(db.subprocess, "check_output", return_value="302"):
                with self.assertRaisesRegex(ValueError, "HTTP 200"):
                    db.fetch(root)
            self.assertFalse((root / "snapshot.json").exists())

    def test_release_receipt_freshness(self):
        now = db.utc_now()
        current = db.stamp(now - dt.timedelta(minutes=1))
        stale = db.stamp(now - dt.timedelta(days=8))
        future = db.stamp(now + dt.timedelta(days=1))
        revision, index, archive, binary = "a" * 40, "sha256:" + "b" * 64, "c" * 64, "d" * 64
        item = {"architecture": "amd64", "revision": revision, "index": index,
                "archive_sha256": archive, "binary_sha256": binary, "run_id": "123", "run_attempt": "1",
                "go_db_modified": OLD, "go_db_retrieved": current, "go_db_source": db.SOURCE,
                "go_db_sha256": "e" * 64, "go_module_scope": {"stdlib": "go1.27.5", "toolchain": "go1.27.5", "github.com/Certain1989/PodCairn": "(devel)", MODULE: "v1.0.0"}, "go_relevant_sha256": "f" * 64, "go_scan_completed": current, "scan_completed": current,
                "trivy": {"updated": current, "downloaded": current, "next_update": db.stamp(now + dt.timedelta(days=1)),
                          "source": evidence.trivy_evidence.SOURCES[0], **{key: "a" * 64 for key in ("sha256", "metadata_sha256", *evidence.trivy_evidence.REPORT_KEYS)}}, "go_scanner": db.SCANNER, "image_scanner": "v0.77.0", "candidate_builder": "b"*64, "native_builder": "b"*64, "builder_config": "sha256:"+"c"*64}
        evidence.validate(item, "amd64", revision, index, archive, binary)
        for field, value in (("go_db_retrieved", stale), ("go_scan_completed", future),
                             ("go_db_modified", future), ("go_db_sha256", "wrong"),
                             ("go_db_source", "https://example.invalid"), ("go_module_scope", {}), ("go_relevant_sha256", "wrong"), ("trivy", dict(item["trivy"], updated=stale)),
                             ("image_scanner", "v0.76.2"),
                             ("scan_completed", stale), ("binary_sha256", "0" * 64), ("native_builder", "0" * 64), ("builder_config", "wrong")):
            with self.subTest(field=field), self.assertRaises(ValueError):
                evidence.validate(dict(item, **{field: value}), "amd64", revision, index, archive, binary)
        old = dict(item)
        del old["go_db_retrieved"]
        with self.assertRaises(ValueError):
            evidence.validate(old, "amd64", revision, index, archive, binary)


if __name__ == "__main__":
    unittest.main()
