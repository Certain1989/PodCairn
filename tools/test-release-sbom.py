"""Test exact evidence binding and byte preservation using synthetic SBOMs."""
import importlib.util
import json
import copy
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("sboms", Path(__file__).with_name("release-sbom.py"))
s = importlib.util.module_from_spec(spec)
spec.loader.exec_module(s)


class Evidence(unittest.TestCase):
    def test_binding_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            inspect = d / "inspection.txt"
            inspect.write_text("".join(f"{arch} decoder sha256:{'d'*64}\n{arch} manifest sha256:{'1'*64} config sha256:{'2'*64} binary sha256:{'3'*64} CA sha256:{'4'*64}\n" for arch in s.ARCHES))
            for arch in s.ARCHES:
                item = dict(architecture=arch, revision="5"*40, index="sha256:"+"6"*64,
                            archive_sha256="7"*64, run_id="123", run_attempt="1",
                            image_scanner="v0.77.0", binary_sha256="3"*64, candidate_builder="b"*64, native_builder="b"*64, builder_config="sha256:"+"8"*64)
                (d / f"{arch}.json").write_text(json.dumps(item))
                producer = dict(arch=arch, revision=item["revision"], run=item["run_id"], attempt=item["run_attempt"],
                                index="sha256:"+"a"*64, archive_sha256="a"*64, decoder_sha256="d"*64,
                                builder_fingerprint="b"*64, source_sha256="e"*64)
                source = dict(revision=item["revision"], run=item["run_id"], attempt=item["run_attempt"],
                              runtime_source_sha256="c"*64, advisories_sha256="f"*64)
                evidence = dict(producer=producer, runtime_source=source,
                                platform=dict(decoder="sha256:"+"d"*64, manifest="sha256:"+"1"*64, config="sha256:"+"2"*64),
                                sbom=s.native.sbom(producer, source),
                                advisory_dispositions=dict(state="final", architecture=arch,
                                    advisories_sha256=source["advisories_sha256"], upstream_matches=[],
                                    reviewed_upstream_fixes=[], excluded=[], unresolved=[],
                                    reviewed_record_sha256=s.native.security.FFMPEG_REVIEWED_RECORD_SHA256.copy()))
                (d / f"{arch}-native-evidence.json").write_text(json.dumps(evidence))
                for kind in s.KINDS:
                    data = {"bomFormat": "CycloneDX", "specVersion": "1.6", "metadata": {"component": {"name": kind}},
                            "components": [{"name": f"synthetic-{kind}-{arch}",
                                            "hashes": [{"alg": "SHA-1", "content": "h1:synthetic-module-sum"},
                                                       {"alg": "SHA-256", "content": "a" * 64}],
                                            "properties": [{"name": "SourcedDigest", "value": "synthetic-source-digest"}]}]}
                    (d / f"{arch}-{kind}.cdx.json").write_text(json.dumps(data, indent=2)+"\n")
                s.record(d, inspect, arch, "sha256:"+"8"*64)
            s.check(d, inspect, d / "out")
            for arch in s.ARCHES:
                for kind in s.KINDS:
                    name = f"{arch}-{kind}.cdx.json"
                    self.assertEqual((d/name).read_bytes(), (d/"out"/name).read_bytes())
                native = json.loads((d / "out" / f"{arch}-native.cdx.json").read_text())
                self.assertEqual(native["metadata"]["component"]["hashes"][0]["content"], "d"*64)
                self.assertEqual(json.loads((d / "out" / f"{arch}-native-evidence.json").read_text())["sbom"], native)
            path = d / "arm64-sboms.json"
            original = path.read_bytes()
            for key, value in (("run_attempt", "2"), ("manifest", "sha256:"+"9"*64), ("receipt_sha256", "0"*64), ("builder_config", "sha256:"+"9"*64), ("sboms", {})):
                bundle = json.loads(original)
                bundle[key] = value
                path.write_text(json.dumps(bundle))
                with self.assertRaises(ValueError):
                    s.check(d, inspect, None)
            bundle = json.loads(original)
            bundle["sboms"]["builder"]["sha256"] = "0"*64
            path.write_text(json.dumps(bundle))
            with self.assertRaises(ValueError):
                s.check(d, inspect, None)
            for key, value in (("decoder_sha256", "0"*64), ("native", {})):
                bundle = json.loads(original)
                bundle[key] = value
                path.write_text(json.dumps(bundle))
                with self.assertRaises(ValueError):
                    s.check(d, inspect, None)
            bundle = json.loads(original)
            bundle["native"]["runtime_source"]["runtime_source_sha256"] = "0"*64
            bundle["native"]["sbom"] = s.native.sbom(bundle["native"]["producer"], bundle["native"]["runtime_source"])
            path.write_text(json.dumps(bundle))
            with self.assertRaisesRegex(ValueError, "different runtime source"):
                s.check(d, inspect, None)
            path.unlink()
            with self.assertRaises(FileNotFoundError):
                s.check(d, inspect, None)

    def test_invalid_sbom(self):
        for data in (b"{}", b'{"bomFormat":"CycloneDX","bomFormat":"CycloneDX"}', b"x"*(s.LIMIT+1)):
            with self.assertRaises(ValueError):
                s.sbom(data)


if __name__ == "__main__":
    unittest.main()
