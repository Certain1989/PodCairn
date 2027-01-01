"""Synthetic Trivy metadata, snapshot integrity, and freshness tests."""
import datetime as dt
import json
import hashlib
from pathlib import Path
import tempfile
import unittest
import trivy_evidence as t

NOW = dt.datetime(2026, 12, 1, 12, tzinfo=dt.timezone.utc)


def stamp(delta):
    return (NOW + delta).isoformat().replace("+00:00", "Z")


class Evidence(unittest.TestCase):
    def test_database_beyond_old_ceiling_and_bounded_json(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "trivy.db"
            size = 1024 ** 3 + 1
            with path.open("wb") as f:
                f.truncate(size)
            expected = hashlib.sha256()
            block = bytes(1024 ** 2)
            for _ in range(1024):
                expected.update(block)
            expected.update(b"\0")
            self.assertEqual(t.digest(path), expected.hexdigest())
            with self.assertRaisesRegex(ValueError, "oversize"):
                t.digest(path, 16384)
            alias = path.with_name("alias")
            alias.symlink_to(path)
            with self.assertRaisesRegex(ValueError, "non-regular"):
                t.digest(alias)
            path.write_bytes(b"")
            with self.assertRaisesRegex(ValueError, "empty"):
                t.digest(path)

    def test_snapshot_and_reports(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            metadata = d / "metadata.json"
            meta = {"Version": 2, "UpdatedAt": stamp(-dt.timedelta(hours=3)),
                    "NextUpdate": stamp(dt.timedelta(hours=21)), "DownloadedAt": stamp(-dt.timedelta(minutes=1))}
            metadata.write_text(json.dumps(meta))
            database = d / "trivy.db"
            database.write_bytes(b"synthetic database bytes")
            for source in t.SOURCES:
                self.assertEqual(t.snapshot(d, source, NOW)["source"], source)
            for source in ("example.invalid", "", None):
                with self.subTest(source=source), self.assertRaisesRegex(ValueError, "source"):
                    t.snapshot(d, source, NOW)
            snapshot = t.snapshot(d, t.SOURCES[1], NOW)
            before = d / "before.json"
            before.write_text(json.dumps(snapshot))
            runtime = d / "runtime.json"
            runtime.write_bytes(b"synthetic runtime report")
            receipt = t.finish(d, before, runtime, NOW)
            self.assertEqual(receipt["source"], t.SOURCES[1])
            t.validate(receipt, NOW, NOW + dt.timedelta(days=1))
            for change in ({"Version": 3}, {"UpdatedAt": stamp(dt.timedelta(hours=1))},
                           {"DownloadedAt": stamp(-dt.timedelta(hours=2))},
                           {"NextUpdate": stamp(-dt.timedelta(hours=2))},
                           {"NextUpdate": "invalid"}, {"DownloadedAt": None}):
                metadata.write_text(json.dumps(dict(meta, **change)))
                with self.subTest(change=change), self.assertRaises(ValueError):
                    t.snapshot(d, t.SOURCES[0], NOW)
            metadata.write_text(json.dumps(meta))
            database.write_bytes(b"changed database")
            with self.assertRaisesRegex(ValueError, "changed during"):
                t.finish(d, before, runtime, NOW)
            with self.assertRaises(ValueError):
                t.validate(dict(receipt, source="example.invalid"), NOW, NOW)
            with self.assertRaises(ValueError):
                t.validate(receipt, NOW, NOW + dt.timedelta(days=8))
            with self.assertRaises(ValueError):
                t.validate(dict(receipt, runtime_report_sha256="wrong"), NOW, NOW)
            with self.assertRaises(ValueError):
                t.validate(dict(receipt, builder_report_sha256="0" * 64), NOW, NOW)

    def test_only_the_last_published_database_may_be_overdue(self):
        item = dict({key: "0" * 64 for key in t.REPORT_KEYS}, source=t.SOURCES[0], metadata_sha256="0" * 64,
                    sha256=t.LAST_PUBLISHED, updated=stamp(-dt.timedelta(days=6)),
                    next_update=stamp(-dt.timedelta(days=5)), downloaded=stamp(-dt.timedelta(minutes=1)))
        t.validate(item, NOW, NOW)
        with self.assertRaisesRegex(ValueError, "overdue"):
            t.validate(dict(item, sha256="a" * 64), NOW, NOW)
        with self.assertRaisesRegex(ValueError, "too old"):
            t.validate(item, NOW, NOW + dt.timedelta(days=1, minutes=1))


if __name__ == "__main__":
    unittest.main()
