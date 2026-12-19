"""Test exact evidence binding and byte preservation using synthetic SBOMs."""
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("sboms", Path(__file__).with_name("release-sbom.py"))
s = importlib.util.module_from_spec(spec)
spec.loader.exec_module(s)


def native_evidence(arch, item):
    """The fixed-native-v1 fields that release SBOM binding relies on."""
    source = dict(revision=item["revision"], run=item["run_id"], attempt=item["run_attempt"],
                  runtime_source_sha256="c"*64, advisories_sha256="f"*64)
    return {"format": "fixed-native-v1", "revision": item["revision"], "architecture": arch,
            "run_id": item["run_id"], "run_attempt": item["run_attempt"], "runtime_source": source,
            "decoder_sha256": "sha256:"+"d"*64, "source_sha256": "sha256:"+"e"*64,
            "native_root": item["builder_config"], "runtime_image": "sha256:"+"2"*64,
            "debian_linked": {"unresolved": 0}, "ffmpeg": {"unresolved": []},
            "sbom": {"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
                     "metadata": {"component": {"type": "application", "name": "FFmpeg (confined CLI)",
                         "hashes": [{"alg": "SHA-256", "content": "d"*64}],
                         "properties": [{"name": "podcairn:corresponding-source", "value": "sha256:"+"e"*64}]}},
                     "components": [{"type": "library", "name": "glibc", "version": "2.41-12"},
                                    {"type": "library", "name": "gcc-14", "version": "14.2.0-19"}]}}


class Evidence(unittest.TestCase):
    def test_binding_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            inspect = d / "inspection.txt"
            inspect.write_text("".join(
                f"{arch} build-root sha256:{'8'*64}\n{arch} native-source sha256:{'e'*64}\n"
                f"{arch} decoder sha256:{'d'*64}\n{arch} manifest sha256:{'1'*64} config sha256:{'2'*64} binary sha256:{'3'*64} CA sha256:{'4'*64}\n"
                for arch in s.ARCHES))
            for arch in s.ARCHES:
                item = dict(architecture=arch, revision="5"*40, index="sha256:"+"6"*64,
                            archive_sha256="7"*64, run_id="123", run_attempt="1",
                            image_scanner="v0.77.0", binary_sha256="3"*64, candidate_builder="8"*64, native_builder="8"*64, builder_config="sha256:"+"8"*64)
                (d / f"{arch}.json").write_text(json.dumps(item))
                (d / f"{arch}-native-evidence.json").write_text(json.dumps(native_evidence(arch, item)))
                data = {"bomFormat": "CycloneDX", "specVersion": "1.6", "metadata": {"component": {"name": "runtime"}},
                        "components": [{"name": f"synthetic-runtime-{arch}",
                                        "hashes": [{"alg": "SHA-1", "content": "h1:synthetic-module-sum"},
                                                   {"alg": "SHA-256", "content": "a" * 64}],
                                        "properties": [{"name": "SourcedDigest", "value": "synthetic-source-digest"}]}]}
                (d / f"{arch}-runtime.cdx.json").write_text(json.dumps(data, indent=2)+"\n")
                s.record(d, inspect, arch, "sha256:"+"8"*64)
            s.check(d, inspect, d / "out")
            for arch in s.ARCHES:
                name = f"{arch}-runtime.cdx.json"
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
            bundle["sboms"]["runtime"]["sha256"] = "0"*64
            path.write_text(json.dumps(bundle))
            with self.assertRaises(ValueError):
                s.check(d, inspect, None)
            for key, value in (("decoder_sha256", "0"*64), ("corresponding_source", "sha256:"+"0"*64), ("native", {})):
                bundle = json.loads(original)
                bundle[key] = value
                path.write_text(json.dumps(bundle))
                with self.assertRaises(ValueError):
                    s.check(d, inspect, None)
            bundle = json.loads(original)
            bundle["native"]["runtime_source"]["runtime_source_sha256"] = "0"*64
            path.write_text(json.dumps(bundle))
            with self.assertRaisesRegex(ValueError, "different runtime source"):
                s.check(d, inspect, None)
            for change in ({"format": "other"}, {"native_root": "sha256:"+"9"*64}, {"runtime_image": "sha256:"+"9"*64},
                           {"debian_linked": {"unresolved": 1}}, {"ffmpeg": {"unresolved": ["CVE-2099-0001"]}}):
                bundle = json.loads(original)
                bundle["native"].update(change)
                path.write_text(json.dumps(bundle))
                with self.subTest(change=change), self.assertRaises(ValueError):
                    s.check(d, inspect, None)
            bundle = json.loads(original)
            bundle["native"]["sbom"]["components"].pop()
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
