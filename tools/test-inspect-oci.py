"""Synthetic negative and positive tests for OCI inspection."""
import gzip
import importlib.util
import io
import json
import tarfile
import tempfile
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location("inspect_oci", Path(__file__).with_name("inspect-oci.py"))
oci = importlib.util.module_from_spec(spec)
spec.loader.exec_module(oci)
REV = "1" * 40


def encoded(obj):
    return json.dumps(obj, separators=(",", ":")).encode()


def archive(path, source, *, extra=False, bad_diff=False, no_provenance=False, ci_metadata=False):
    blobs = {}

    def put(data, media):
        d = oci.digest(data)
        blobs["blobs/sha256/" + d[7:]] = data
        return {"digest": d, "size": len(data), "mediaType": media}

    manifests = []
    for arch, machine in [("amd64", 62), ("arm64", 183)]:
        binary = bytearray(64)
        binary[:4] = b"\x7fELF"
        binary[18:20] = machine.to_bytes(2, "little")
        files = {
            "podstash": bytes(binary),
            "etc/passwd": b"nobody:x:65534:65534:nobody:/nonexistent:/sbin/nologin\n",
            "etc/ssl/certs/ca-certificates.crt": b"synthetic",
            "licenses/LICENSE": (source / "LICENSE").read_bytes(),
            "licenses/THIRD_PARTY_NOTICES.md": (source / "THIRD_PARTY_NOTICES.md").read_bytes(),
        }
        if extra:
            files["unexpected.txt"] = b"synthetic"
        out = io.BytesIO()
        with tarfile.open(fileobj=out, mode="w:") as layer:
            for name, data in files.items():
                oci.put(layer, name, data)
        raw = out.getvalue()
        layer = put(gzip.compress(raw), "application/vnd.oci.image.layer.v1.tar+gzip")
        config = put(encoded({
            "architecture": arch, "os": "linux",
            "config": {"User": "nobody", "Entrypoint": ["/podstash"],
                       "Env": ["DATA_DIR=/data", "POLL_INTERVAL=60m"],
                       "Labels": {"org.opencontainers.image.revision": REV}},
            "rootfs": {"type": "layers", "diff_ids": [oci.digest(b"wrong" if bad_diff else raw)]},
        }), "application/vnd.oci.image.config.v1+json")
        image = put(encoded({"schemaVersion": 2, "config": config, "layers": [layer]}),
                    "application/vnd.oci.image.manifest.v1+json")
        image["platform"] = {"os": "linux", "architecture": arch}
        manifests.append(image)
        if not no_provenance:
            stmt = put(encoded({
                "subject": [{"digest": {"sha256": image["digest"][7:]}}],
                "predicateType": "https://slsa.dev/provenance/v1",
                "predicate": {"github_event_payload": {"synthetic": True}} if ci_metadata else {},
            }), "application/vnd.in-toto+json")
            att_config = put(encoded({}), "application/vnd.oci.image.config.v1+json")
            att = put(encoded({"schemaVersion": 2, "config": att_config, "layers": [stmt]}),
                      "application/vnd.oci.image.manifest.v1+json")
            att["platform"] = {"os": "unknown", "architecture": "unknown"}
            att["annotations"] = {"vnd.docker.reference.type": "attestation-manifest",
                                  "vnd.docker.reference.digest": image["digest"]}
            manifests.append(att)
    index = put(encoded({"schemaVersion": 2, "manifests": manifests}),
                "application/vnd.oci.image.index.v1+json")
    with tarfile.open(path, "w:") as tar:
        oci.put(tar, "index.json", encoded({"schemaVersion": 2, "manifests": [index]}))
        oci.put(tar, "oci-layout", encoded({"imageLayoutVersion": "1.0.0"}))
        for name, data in blobs.items():
            oci.put(tar, name, data)
    return index["digest"]


class Inspection(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        (self.root / "LICENSE").write_text("synthetic licence")
        (self.root / "THIRD_PARTY_NOTICES.md").write_text("synthetic notice")
        self.path = self.root / "candidate.tar"

    def test_exact_platform_conversion(self):
        index = archive(self.path, self.root)
        target = self.root / "platform.tar"
        images = oci.inspect(self.path, index, REV, self.root, "arm64", target)
        with tarfile.open(target) as tar:
            manifest = json.load(tar.extractfile("manifest.json"))[0]
            self.assertEqual(oci.digest(tar.extractfile(manifest["Config"]).read()), images["arm64"][1])
            self.assertEqual(oci.digest(tar.extractfile(manifest["Layers"][0]).read()),
                             json.loads(images["arm64"][2])["rootfs"]["diff_ids"][0])

    def test_wrong_revision(self):
        index = archive(self.path, self.root)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, "2" * 40, self.root)

    def test_wrong_index(self):
        archive(self.path, self.root)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, "sha256:" + "0" * 64, REV, self.root)

    def test_extra_runtime_file(self):
        index = archive(self.path, self.root, extra=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root)

    def test_diffid_mismatch(self):
        index = archive(self.path, self.root, bad_diff=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root)

    def test_missing_provenance(self):
        index = archive(self.path, self.root, no_provenance=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root)

    def test_ci_event_rejected(self):
        index = archive(self.path, self.root, ci_metadata=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root)

    def test_changed_notice(self):
        index = archive(self.path, self.root)
        (self.root / "LICENSE").write_text("changed")
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root)


if __name__ == "__main__":
    unittest.main()
