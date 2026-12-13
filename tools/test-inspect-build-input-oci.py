"""Synthetic tests for inert build-input OCI image inspection."""
import gzip
import hashlib
import importlib.util
import io
import json
import tarfile
import tempfile
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location(
    "inspect_build_input_oci", Path(__file__).with_name("inspect-build-input-oci.py"))
inspector = importlib.util.module_from_spec(spec)
spec.loader.exec_module(inspector)


def sha(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def make_oci(path, root, *, extra=False, executable=False):
    sample = b"synthetic locked bytes"
    entry = {"path": "sample.bin", "size": len(sample), "sha256": hashlib.sha256(sample).hexdigest()}
    identity = {"format": 1, "source_revision": "1" * 40, "platforms": {}, "builder_base": {},
                "toolchain": {}, "locks": {}, "recipes": {}, "entries": [entry]}
    inspector.bundle_tool.read_bundle = lambda bundle, expected_revision=None: identity
    (root / "sample.bin").write_bytes(sample)
    manifest_data = (json.dumps(identity, sort_keys=True, indent=2) + "\n").encode()
    layer_data = io.BytesIO()
    with tarfile.open(fileobj=layer_data, mode="w:") as layer:
        for name, data in [("manifest.json", manifest_data), ("inputs/sample.bin", sample)]:
            member = tarfile.TarInfo(name)
            member.mode = 0o644
            member.size = len(data)
            layer.addfile(member, io.BytesIO(data))
        if extra:
            member = tarfile.TarInfo("inputs/extra")
            member.size = 0
            layer.addfile(member, io.BytesIO())
    raw_layer = layer_data.getvalue()
    config = {"architecture": "amd64", "os": "linux",
              "config": ({"Cmd": ["unexpected"]} if executable else {}),
              "history": [{"created": "2026-01-01T00:00:00Z",
                           "created_by": "ADD podcairn-build-inputs.tar / # buildkit",
                           "comment": "buildkit.dockerfile.v0"}],
              "rootfs": {"type": "layers", "diff_ids": [sha(raw_layer)]}}
    blobs = {}

    def put(data, media):
        digest = sha(data)
        blobs["blobs/sha256/" + digest[7:]] = data
        return {"mediaType": media, "digest": digest, "size": len(data)}

    cfg = put(json.dumps(config, separators=(",", ":")).encode(), inspector.CONFIG)
    man = put(json.dumps({"schemaVersion": 2, "mediaType": inspector.MANIFEST,
                         "config": cfg, "layers": [put(gzip.compress(raw_layer), inspector.LAYER)]},
                        separators=(",", ":")).encode(), inspector.MANIFEST)
    index = json.dumps({"schemaVersion": 2, "mediaType": inspector.INDEX,
                        "manifests": [{**man, "platform": {"os": "linux", "architecture": "amd64"}}]},
                       separators=(",", ":")).encode()
    with tarfile.open(path, "w:") as archive:
        values = {"index.json": index, "oci-layout": b'{"imageLayoutVersion":"1.0.0"}', **blobs}
        for name, data in values.items():
            member = tarfile.TarInfo(name)
            member.size = len(data)
            archive.addfile(member, io.BytesIO(data))
    return sha(index)


class InspectBuildInputOCI(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.verified = self.root / "verified"
        self.verified.mkdir()
        self.bundle = self.root / "bundle.tar"
        self.bundle.write_bytes(b"synthetic placeholder")
        self.archive = self.root / "payload.oci.tar"

    def test_exact_inert_payload_is_accepted(self):
        expected = make_oci(self.archive, self.verified)
        inspector.inspect(self.archive, expected, "amd64", self.bundle, "1" * 40, self.verified)

    def test_extra_payload_file_is_rejected(self):
        expected = make_oci(self.archive, self.verified, extra=True)
        with self.assertRaisesRegex(ValueError, "unexpected or duplicate payload file"):
            inspector.inspect(self.archive, expected, "amd64", self.bundle, "1" * 40, self.verified)

    def test_executable_configuration_is_rejected(self):
        expected = make_oci(self.archive, self.verified, executable=True)
        with self.assertRaisesRegex(ValueError, "executable configuration"):
            inspector.inspect(self.archive, expected, "amd64", self.bundle, "1" * 40, self.verified)


if __name__ == "__main__":
    unittest.main()
