"""Synthetic Trivy metadata, snapshot integrity, and freshness tests."""
import datetime as dt
import json
from pathlib import Path
import tempfile
import unittest
import trivy_evidence as t

NOW = dt.datetime(2026, 12, 1, 12, tzinfo=dt.timezone.utc)


def stamp(delta):
    return (NOW + delta).isoformat().replace("+00:00", "Z")


class Evidence(unittest.TestCase):
    def test_snapshot_and_reports(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            metadata = d / "metadata.json"
            meta = {"Version": 2, "UpdatedAt": stamp(-dt.timedelta(hours=3)),
                    "NextUpdate": stamp(dt.timedelta(hours=21)), "DownloadedAt": stamp(-dt.timedelta(minutes=1))}
            metadata.write_text(json.dumps(meta))
            database = d / "trivy.db"
            database.write_bytes(b"synthetic database bytes")
            snapshot = t.snapshot(d, NOW)
            before = d / "before.json"
            before.write_text(json.dumps(snapshot))
            runtime, builder = d / "runtime.json", d / "builder.json"
            runtime.write_bytes(b"synthetic runtime report")
            builder.write_bytes(b"synthetic builder report")
            receipt = t.finish(d, before, runtime, builder, NOW)
            t.validate(receipt, NOW, NOW + dt.timedelta(days=1))
            for change in ({"Version": 3}, {"UpdatedAt": stamp(dt.timedelta(hours=1))},
                           {"DownloadedAt": stamp(-dt.timedelta(hours=2))},
                           {"NextUpdate": stamp(-dt.timedelta(hours=2))},
                           {"NextUpdate": "invalid"}, {"DownloadedAt": None}):
                metadata.write_text(json.dumps(dict(meta, **change)))
                with self.subTest(change=change), self.assertRaises(ValueError):
                    t.snapshot(d, NOW)
            metadata.write_text(json.dumps(meta))
            database.write_bytes(b"changed database")
            with self.assertRaisesRegex(ValueError, "changed during"):
                t.finish(d, before, runtime, builder, NOW)
            with self.assertRaises(ValueError):
                t.validate(dict(receipt, source="example.invalid"), NOW, NOW)
            with self.assertRaises(ValueError):
                t.validate(receipt, NOW, NOW + dt.timedelta(days=8))
            with self.assertRaises(ValueError):
                t.validate(dict(receipt, builder_report_sha256="wrong"), NOW, NOW)


if __name__ == "__main__":
    unittest.main()
