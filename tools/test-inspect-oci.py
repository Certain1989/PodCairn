"""Synthetic negative and positive tests for OCI inspection."""
import gzip
import importlib.util
import io
import json
import os
import tarfile
import struct
import tempfile
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location("inspect_oci", Path(__file__).with_name("inspect-oci.py"))
oci = importlib.util.module_from_spec(spec)
spec.loader.exec_module(oci)
REV = "1" * 40
ORIGIN = "https://github.com/example/PodCairn"
STAMP = "2026-01-01T00:00:00Z"
PASSWD = b"nobody:x:65534:65534:nobody:/:/sbin/nologin\n"
CA = b"synthetic CA"
oci.PASSWD = oci.digest(PASSWD)
oci.CA = oci.digest(CA)
oci.NOTICE_HASHES = {name: oci.digest(("synthetic " + name).encode())[7:] for name in oci.NOTICE_HASHES}


def encoded(obj):
    return json.dumps(obj, separators=(",", ":")).encode()


def archive(path, source, *, extra=False, bad_diff=False, no_provenance=False, ci_metadata=False, extra_subject=False, bad_mode=False, extra_config=False, malformed=False, extra_annotation=False, duplicate_member=False, concatenated=False, platforms=("amd64", "arm64"), missing_decoder=False, wrong_decoder=False, offline_inputs=False, offline_dockerfile_path="Dockerfile"):
    blobs = {}

    def put(data, media):
        d = oci.digest(data)
        blobs["blobs/sha256/" + d[7:]] = data
        return {"digest": d, "size": len(data), "mediaType": media}

    manifests = []
    for arch in platforms:
        machine = {"amd64": 62, "arm64": 183}[arch]
        binary = bytearray(64)
        binary[:4] = b"\x7fELF"
        binary[18:20] = machine.to_bytes(2, "little")
        files = {
            "podcairn": bytes(binary),
            "etc/passwd": PASSWD,
            "etc/ssl/certs/ca-certificates.crt": CA,
            "licenses/LICENSE": (source / "LICENSE").read_bytes(),
            "licenses/THIRD_PARTY_NOTICES.md": (source / "THIRD_PARTY_NOTICES.md").read_bytes(),
        }
        decoder = bytearray(120)
        decoder[:7] = b"\x7fELF\x02\x01\x01"
        struct.pack_into("<HH", decoder, 16, 2, 183 if wrong_decoder else machine)
        struct.pack_into("<Q", decoder, 32, 64)
        struct.pack_into("<HH", decoder, 54, 56, 1)
        struct.pack_into("<I", decoder, 64, 1)
        if not missing_decoder:
            files["podcairn-ffmpeg"] = bytes(decoder)
        files["licenses/ffmpeg/PodCairn-MIT"] = files["licenses/LICENSE"]
        files.update({"licenses/ffmpeg/" + name: ("synthetic " + name).encode() for name in oci.NOTICE_HASHES})
        if extra:
            files["unexpected.txt"] = b"synthetic"
        layers, diffids = [], []
        for group in [("etc/ssl/certs/ca-certificates.crt",), ("etc/passwd",),
                      ("podcairn",), tuple(n for n in files if n in ("licenses/LICENSE", "licenses/THIRD_PARTY_NOTICES.md", "unexpected.txt")),
                      tuple(n for n in files if n == "podcairn-ffmpeg"), tuple(n for n in files if n.startswith("licenses/ffmpeg/"))]:
            out = io.BytesIO()
            with tarfile.open(fileobj=out, mode="w:") as layer:
                for name in group:
                    member = tarfile.TarInfo(name)
                    member.mode = (0o4755 if bad_mode else 0o755) if name in {"podcairn", "podcairn-ffmpeg"} else 0o644
                    member.size = len(files[name])
                    layer.addfile(member, io.BytesIO(files[name]))
            raw = out.getvalue()
            compressed = gzip.compress(raw, compresslevel=6, mtime=0)
            # Match the pinned exporter header across Python/zlib implementations.
            compressed = compressed[:9] + bytes([255]) + compressed[10:]
            if concatenated:
                compressed += compressed
            layers.append(put(compressed, oci.LAYER))
            diffids.append(oci.digest(raw))
        if bad_diff:
            diffids[0] = oci.digest(b"wrong")
        cfg = {
            "architecture": arch, "os": "linux", "created": STAMP,
            "config": {"User": "nobody", "Entrypoint": ["/podcairn"],
                       "Env": ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
                               "CONFIG_DIR=/config", "MEDIA_DIR=/media"],
                       "WorkingDir": "/", "ExposedPorts": {"8080/tcp": {}},
                       "Labels": {"org.opencontainers.image.revision": REV, "org.opencontainers.image.version": "1.2.3"}},
            "history": [{"created": STAMP, "created_by": command,
                         "comment": "buildkit.dockerfile.v0",
                         **({"empty_layer": True} if i >= 6 else {})}
                        for i, command in enumerate(oci.HISTORY)],
            "rootfs": {"type": "layers", "diff_ids": diffids},
        }
        if extra_config:
            cfg["config"]["Cmd"] = ["synthetic"]
        config = put(encoded(cfg), oci.CONFIG)
        image = put(encoded({"schemaVersion": 2, "mediaType": oci.MANIFEST,
                             "config": config, "layers": layers}), oci.MANIFEST)
        subject = dict(image)
        image["platform"] = {"os": "linux", "architecture": arch}
        manifests.append(image)
        if not no_provenance:
            vcs = {"localdir:context": ".", "localdir:dockerfile": ".", "revision": REV, "source": ORIGIN}
            context_args = {
                "context:podcairn-inputs": "local:podcairn-inputs",
                "frontend.caps": "moby.buildkit.frontend.contexts+forward",
                "sharedkey:localdir:podcairn-inputs": "verified-inputs:" + "a" * 16,
            } if offline_inputs else {}
            request = {"frontend": "dockerfile.v0",
                       "locals": [{"name": "context"}, {"name": "dockerfile"}
                                  ] + ([{"name": "podcairn-inputs"}] if offline_inputs else []),
                       "root": {"configSource": {"path": Path(offline_dockerfile_path).name if offline_inputs else "Dockerfile"},
                                "request": {"args": {"vcs:" + k: v for k, v in vcs.items()} | context_args}},
                       "compatibilityVersion": 30}
            if offline_inputs:
                request["args"] = context_args
            stmt_obj = {
                "_type": "https://in-toto.io/Statement/v1", "predicateType": oci.PREDICATE,
                "subject": [{"name": "pkg:docker/podcairn@candidate?platform=linux%2F" + arch,
                             "digest": {"sha256": image["digest"][7:]}}],
                "predicate": {
                    "buildDefinition": {
                        "buildType": "https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md",
                        "resolvedDependencies": [{
                            "uri": "pkg:docker/golang@1.27.5-alpine3.24?digest=sha256:" + oci.BASE + "&platform=linux%2F" + arch,
                            "digest": {"sha256": oci.BASE}}],
                        "externalParameters": {"configSource": {"path": Path(offline_dockerfile_path).name if offline_inputs else "Dockerfile"}, "request": request},
                        "internalParameters": {"builderPlatform": "linux/" + arch, "dockerfileVersion": "1.29.0",
                                               "targetPlatform": "linux/" + arch}},
                    "runDetails": {"builder": {"id": ""}, "metadata": {
                        "invocationId": "a" * 25, "startedOn": STAMP, "finishedOn": STAMP,
                        "buildkit_metadata": {"vcs": vcs},
                        "buildkit_completeness": {"request": False, "resolvedDependencies": False}}}},
            }
            if ci_metadata:
                stmt_obj["predicate"]["buildDefinition"]["internalParameters"]["eventPayload"] = "synthetic"
            if malformed:
                stmt_obj["predicate"]["runDetails"]["metadata"]["invocationId"] = [1]
            if extra_subject:
                stmt_obj["subject"].append({"name": "synthetic", "digest": {"sha256": "2" * 64}})
            stmt = put(encoded(stmt_obj), "application/vnd.in-toto+json")
            stmt["annotations"] = {"in-toto.io/predicate-type": oci.PREDICATE}
            att_config = put(b"{}", "application/vnd.oci.empty.v1+json")
            att_config["data"] = "e30="
            att = put(encoded({"schemaVersion": 2, "mediaType": oci.MANIFEST,
                               "artifactType": "application/vnd.docker.attestation.manifest.v1+json",
                               "subject": subject, "config": att_config, "layers": [stmt]}), oci.MANIFEST)
            att["platform"] = {"os": "unknown", "architecture": "unknown"}
            att["annotations"] = {"vnd.docker.reference.type": "attestation-manifest",
                                  "vnd.docker.reference.digest": image["digest"]}
            manifests.append(att)
    index = put(encoded({"schemaVersion": 2, "mediaType": oci.INDEX, "manifests": manifests}), oci.INDEX)
    index["annotations"] = {"io.containerd.image.name": "docker.io/library/podcairn:candidate",
                            "org.opencontainers.image.created": STAMP,
                            "org.opencontainers.image.ref.name": "candidate"}
    if extra_annotation:
        index["annotations"]["unrelated"] = "synthetic"
    with tarfile.open(path, "w:") as tar:
        for name, data in {"index.json": encoded({"schemaVersion": 2, "mediaType": oci.INDEX, "manifests": [index]}),
                           "oci-layout": encoded({"imageLayoutVersion": "1.0.0"}), **blobs}.items():
            member = tarfile.TarInfo(name)
            member.mode = 0o644 if name == "index.json" else 0o444
            member.size = len(data)
            tar.addfile(member, io.BytesIO(data))
        if duplicate_member:
            data = b"{}"
            member = tarfile.TarInfo("./oci-layout")
            member.mode = 0o444
            member.size = len(data)
            tar.addfile(member, io.BytesIO(data))
    return index["digest"]


class Inspection(unittest.TestCase):
    def test_provenance_diagnostic_does_not_disclose_unknown_metadata(self):
        self.assertEqual(oci.provenance_difference({"secret": "synthetic"}, {"known": 1}),
                         "statement (object shape: actual_keys=1 expected_keys=1; actual_field_names=secret)")
        self.assertEqual(oci.provenance_difference(
            {"request": {"args": {"label:known": "synthetic-secret"}}}, {"request": {}}),
            "statement.request (object shape: actual_keys=1 expected_keys=0; "
            "actual_field_names=args; request_arg_names=label:known; root_request_arg_names=)")
        self.assertEqual(oci.provenance_difference({"known": "synthetic"}, {"known": "expected"}),
                         "statement.known (value)")
        self.assertEqual(oci.provenance_difference({"known": True}, {"known": 1}),
                         "statement.known (type)")
        self.assertIsNone(oci.provenance_difference({"known": [1]}, {"known": [1]}))

    def test_offline_named_context_provenance_is_exact(self):
        args = {"context:podcairn-inputs": "local:podcairn-inputs",
                "frontend.caps": "moby.buildkit.frontend.contexts+forward",
                "sharedkey:localdir:podcairn-inputs": "verified-inputs:" + "a" * 16}
        self.assertEqual(oci.offline_context_args({"args": args}), args)
        for bad, message in [
            ({**args, "unexpected": "value"}, "argument shape"),
            ({**args, "context:podcairn-inputs": "local:other"}, "context identity"),
            ({**args, "frontend.caps": "other"}, "context capability"),
            ({**args, "sharedkey:localdir:podcairn-inputs": "verified-inputs:short"}, "session-key shape"),
            ({**args, "sharedkey:localdir:podcairn-inputs": "other-context:" + "a" * 16}, "session-key shape"),
            ({**args, "sharedkey:localdir:podcairn-inputs": "verified-inputs:" + "A" * 16}, "session-key shape"),
        ]:
            with self.subTest(bad=sorted(bad)):
                with self.assertRaisesRegex(ValueError, message):
                    oci.offline_context_args({"args": bad})

    def test_offline_session_key_diagnostic_never_discloses_value(self):
        secret = "private-session-material"
        args = {"context:podcairn-inputs": "local:podcairn-inputs",
                "frontend.caps": "moby.buildkit.frontend.contexts+forward",
                "sharedkey:localdir:podcairn-inputs": secret}
        with self.assertRaisesRegex(ValueError, "session-key shape") as raised:
            oci.offline_context_args({"args": args})
        self.assertNotIn(secret, str(raised.exception))

    def test_offline_named_context_image_requires_explicit_mode(self):
        dockerfile = str(self.root / "Dockerfile.offline")
        index = archive(self.path, self.root, platforms=("amd64",), offline_inputs=True,
                        offline_dockerfile_path=dockerfile)
        with self.assertRaisesRegex(ValueError, "unexpected provenance metadata"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN, native="amd64")
        oci.inspect(self.path, index, REV, self.root, origin=ORIGIN, native="amd64", offline_inputs=True,
                    offline_dockerfile=dockerfile)
        with self.assertRaisesRegex(ValueError, "unexpected offline Dockerfile filename"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN, native="amd64", offline_inputs=True,
                        offline_dockerfile=str(self.root / "mismatched.Dockerfile"))

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        (self.root / "LICENSE").write_text("synthetic licence")
        (self.root / "THIRD_PARTY_NOTICES.md").write_text("synthetic notice")
        (self.root / "pkg/podcairn").mkdir(parents=True)
        (self.root / "pkg/podcairn/VERSION").write_text("1.2.3\n")
        self.path = self.root / "candidate.tar"

    def test_exact_platform_conversion(self):
        index = archive(self.path, self.root)
        target = self.root / "platform.tar"
        images = oci.inspect(self.path, index, REV, self.root, "arm64", target, origin=ORIGIN)
        with tarfile.open(target) as tar:
            manifest = json.load(tar.extractfile("manifest.json"))[0]
            self.assertEqual(oci.digest(tar.extractfile(manifest["Config"]).read()), images["arm64"][1])
            self.assertEqual(oci.digest(tar.extractfile(manifest["Layers"][0]).read()),
                             json.loads(images["arm64"][2])["rootfs"]["diff_ids"][0])

    def test_materialized_layout_preserves_wrapper_and_blob_bytes(self):
        index = archive(self.path, self.root)
        target = self.root / "layout"
        oci.materialize_layout(self.path, index, REV, self.root, target, origin=ORIGIN)
        with tarfile.open(self.path) as tar:
            expected = {m.name: tar.extractfile(m).read() for m in tar if m.isfile()}
        actual = {p.relative_to(target).as_posix(): p.read_bytes() for p in target.rglob("*") if p.is_file()}
        self.assertEqual(actual, expected)
        for p in target.rglob("*"):
            self.assertEqual(p.stat().st_uid, os.geteuid())
        with self.assertRaises(FileExistsError):
            oci.materialize_layout(self.path, index, REV, self.root, target, origin=ORIGIN)
        self.assertEqual((target / "index.json").read_bytes(), expected["index.json"])

    def test_invalid_archive_cannot_create_layout(self):
        index = archive(self.path, self.root, extra=True)
        target = self.root / "layout"
        with self.assertRaises(ValueError):
            oci.materialize_layout(self.path, index, REV, self.root, target, origin=ORIGIN)
        self.assertFalse(target.exists())

    def test_wrong_version(self):
        index = archive(self.path, self.root)
        (self.root / "pkg/podcairn/VERSION").write_text("1.2.4\n")
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_wrong_revision(self):
        index = archive(self.path, self.root)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, "2" * 40, self.root, origin=ORIGIN)

    def test_wrong_index(self):
        archive(self.path, self.root)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, "sha256:" + "0" * 64, REV, self.root, origin=ORIGIN)

    def test_extra_runtime_file(self):
        index = archive(self.path, self.root, extra=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_diffid_mismatch(self):
        index = archive(self.path, self.root, bad_diff=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_missing_provenance(self):
        index = archive(self.path, self.root, no_provenance=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_ci_event_rejected(self):
        index = archive(self.path, self.root, ci_metadata=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_extra_subject(self):
        index = archive(self.path, self.root, extra_subject=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_bad_mode(self):
        index = archive(self.path, self.root, bad_mode=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_extra_config(self):
        index = archive(self.path, self.root, extra_config=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_duplicate_json(self):
        with self.assertRaises(ValueError):
            oci.decode(b'{"a":1,"a":2}')

    def test_wrong_origin(self):
        index = archive(self.path, self.root)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin="https://github.com/example/other")

    def test_wrong_origin_case(self):
        index = archive(self.path, self.root)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin="https://github.com/example/podcairn")

    def test_malformed_provenance(self):
        index = archive(self.path, self.root, malformed=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_extra_annotation(self):
        index = archive(self.path, self.root, extra_annotation=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_normalized_duplicate(self):
        index = archive(self.path, self.root, duplicate_member=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_concatenated_gzip(self):
        index = archive(self.path, self.root, concatenated=True)
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_trailing_bytes(self):
        index = archive(self.path, self.root)
        with self.path.open("ab") as out:
            out.write(b"synthetic")
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_changed_notice(self):
        index = archive(self.path, self.root)
        (self.root / "LICENSE").write_text("changed")
        with self.assertRaises(ValueError):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)


if __name__ == "__main__":
    unittest.main()
