"""Test exact evidence binding and byte preservation using synthetic SBOMs."""
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("sboms", Path(__file__).with_name("release-sbom.py"))
s = importlib.util.module_from_spec(spec)
spec.loader.exec_module(s)


class Evidence(unittest.TestCase):
    def test_binding_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            inspect = d / "inspection.txt"
            inspect.write_text("".join(f"{arch} manifest sha256:{'1'*64} config sha256:{'2'*64} binary sha256:{'3'*64} CA sha256:{'4'*64}\n" for arch in s.ARCHES))
            for arch in s.ARCHES:
                item = dict(architecture=arch, revision="5"*40, index="sha256:"+"6"*64,
                            archive_sha256="7"*64, run_id="123", run_attempt="1",
                            image_scanner="v0.76.2", binary_sha256="3"*64, candidate_builder="b"*64, native_builder="b"*64, builder_config="sha256:"+"8"*64)
                (d / f"{arch}.json").write_text(json.dumps(item))
                for kind in s.KINDS:
                    data = {"bomFormat": "CycloneDX", "specVersion": "1.6", "metadata": {"component": {"name": kind}},
                            "components": [{"name": f"synthetic-{kind}-{arch}"}]}
                    (d / f"{arch}-{kind}.cdx.json").write_text(json.dumps(data, indent=2)+"\n")
                s.record(d, inspect, arch, "sha256:"+"8"*64)
            s.check(d, inspect, d / "out")
            for arch in s.ARCHES:
                for kind in s.KINDS:
                    name = f"{arch}-{kind}.cdx.json"
                    self.assertEqual((d/name).read_bytes(), (d/"out"/name).read_bytes())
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
            path.unlink()
            with self.assertRaises(FileNotFoundError):
                s.check(d, inspect, None)

    def test_invalid_sbom(self):
        for data in (b"{}", b'{"bomFormat":"CycloneDX","bomFormat":"CycloneDX"}', b"x"*(s.LIMIT+1)):
            with self.assertRaises(ValueError):
                s.sbom(data)


if __name__ == "__main__":
    unittest.main()
