#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import contextlib
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("preflight", Path(__file__).with_name("buildkit-preflight.py"))
p = importlib.util.module_from_spec(spec)
spec.loader.exec_module(p)


def encoded(value):
    return json.dumps(value, separators=(",", ":")).encode()


def desc(data, **fields):
    return {"digest": "sha256:" + hashlib.sha256(data).hexdigest(), "size": len(data), **fields}


class Preflight(unittest.TestCase):
    def fixture(self, arch="amd64", duplicate=False):
        config = desc(b"config")
        layers = [desc(b"layer")]
        native_type = "application/vnd.oci.image.manifest.v1+json"
        native = encoded({"schemaVersion": 2, "mediaType": native_type, "config": config, "layers": layers})
        entry = desc(native, mediaType=native_type, platform={"os": "linux", "architecture": arch})
        index = encoded({"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json",
                         "manifests": [entry] * (2 if duplicate else 1)})
        image = "moby/buildkit:v1.2.3@" + desc(index)["digest"]
        inspect = {"Id": config["digest"], "Os": "linux", "Architecture": arch,
                   "RootFS": {"Layers": [desc(b"uncompressed")["digest"]]}}
        return image, {"index": index + b"\n", "platform manifest": native,
                       "image pull": b"", "local image identity": encoded(inspect)}

    def check(self, image, responses, arch="amd64"):
        calls = []
        def run(stage, args, timeout):
            calls.append((stage, args, timeout))
            return responses[stage]
        with contextlib.redirect_stdout(io.StringIO()):
            p.verify(image, arch, run)
        return calls

    def test_native_pinned_pull_both_architectures(self):
        for arch in ("amd64", "arm64"):
            with self.subTest(arch=arch):
                image, responses = self.fixture(arch)
                calls = self.check(image, responses, arch)
                self.assertEqual(calls[2], ("image pull", ["pull", "--platform", f"linux/{arch}", image], 90))

    def test_tampered_index_and_platform_manifest_refused(self):
        for stage in ("index", "platform manifest"):
            image, responses = self.fixture()
            responses[stage] += b"X"
            with self.subTest(stage=stage), self.assertRaisesRegex(ValueError, "digest or size mismatch"):
                self.check(image, responses)

    def test_ambiguous_or_missing_platform_refused(self):
        image, responses = self.fixture(duplicate=True)
        with self.assertRaisesRegex(ValueError, "missing or ambiguous"):
            self.check(image, responses)
        image, responses = self.fixture("arm64")
        with self.assertRaisesRegex(ValueError, "missing or ambiguous"):
            self.check(image, responses)

    def test_wrong_local_config_or_platform_refused(self):
        for key, value in (("Id", desc(b"wrong")["digest"]), ("Architecture", "arm64"), ("Os", "windows")):
            image, responses = self.fixture()
            data = json.loads(responses["local image identity"])
            data[key] = value
            responses["local image identity"] = encoded(data)
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, "config or platform mismatch"):
                self.check(image, responses)

    def test_missing_layers_refused(self):
        image, responses = self.fixture()
        data = json.loads(responses["local image identity"])
        data["RootFS"]["Layers"] = []
        responses["local image identity"] = encoded(data)
        with self.assertRaisesRegex(ValueError, "layer inventory mismatch"):
            self.check(image, responses)

    def test_unpinned_refused(self):
        _, responses = self.fixture()
        with self.assertRaisesRegex(ValueError, "expected pinned"):
            self.check("moby/buildkit:latest", responses)

    def test_failure_categories(self):
        for message, category in ((b"toomanyrequests: too many failed login attempts", "registry throttling"),
                                  (b"unauthorized: incorrect username or password", "registry authorization"),
                                  (b"lookup example: no such host", "DNS"), (b"x509: bad certificate", "TLS"),
                                  (b"manifest unknown", "not found"), (b"digest mismatch", "digest verification"),
                                  (b"unrecognized", "unclassified Docker error")):
            with self.subTest(message=message):
                self.assertEqual(p.failure_category(message), category)


if __name__ == "__main__":
    unittest.main()
