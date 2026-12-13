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
# BuildKit records COPY operands verbatim, including the directory slash.
RUNTIME_HISTORY = [
    "COPY /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ # buildkit",
    "COPY /tmp/podcairn-runtime-passwd /etc/passwd # buildkit",
    "COPY /podcairn /podcairn # buildkit",
    "COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/ # buildkit",
    "COPY /podcairn-ffmpeg /podcairn-ffmpeg # buildkit",
    "COPY /notices/ /licenses/ffmpeg/ # buildkit",
    "USER nobody", "ENV CONFIG_DIR=/config MEDIA_DIR=/media", "EXPOSE 8080/tcp",
    'ENTRYPOINT ["/podcairn"]',
]
CA = b"synthetic CA"
oci.PASSWD = oci.digest(PASSWD)
oci.CA = oci.digest(CA)
oci.NOTICE_HASHES = {name: oci.digest(("synthetic " + name).encode())[7:] for name in oci.NOTICE_HASHES}


def encoded(obj):
    return json.dumps(obj, separators=(",", ":")).encode()


def archive(path, source, *, extra=False, bad_diff=False, no_provenance=False, ci_metadata=False, extra_subject=False, bad_mode=False, extra_config=False, malformed=False, extra_annotation=False, duplicate_member=False, concatenated=False, platforms=("amd64", "arm64"), missing_decoder=False, wrong_decoder=False, decoder_component="decoder-component", component_material=None, history_command=None, context_options=None, extra_local=None):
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
                    member.mode = (0o4755 if bad_mode else 0o755) if name == "podcairn" else (
                        0o555 if name == "podcairn-ffmpeg" else 0o444 if name.startswith("licenses/ffmpeg/") else 0o644)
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
                       "Labels": {"org.opencontainers.image.revision": REV,
                                  "org.opencontainers.image.version": "1.2.3",
                                  "org.podcairn.decoder-component": decoder_component}},
            "history": [{"created": STAMP, "created_by": command,
                         "comment": "buildkit.dockerfile.v0",
                         **({"empty_layer": True} if i >= 6 else {})}
                        for i, command in enumerate(RUNTIME_HISTORY)],
            "rootfs": {"type": "layers", "diff_ids": diffids},
        }
        if history_command is not None:
            cfg["history"][5]["created_by"] = history_command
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
                        "externalParameters": {"configSource": {"path": "Dockerfile"},
                            "request": {"frontend": "dockerfile.v0", "locals": [{"name": "context"}, {"name": "dockerfile"}],
                                        "root": {"configSource": {"path": "Dockerfile"},
                                                 "request": {"args": {"vcs:" + k: v for k, v in vcs.items()}}},
                                        "compatibilityVersion": 30}},
                        "internalParameters": {"builderPlatform": "linux/" + arch, "dockerfileVersion": "1.29.0",
                                               "targetPlatform": "linux/" + arch}},
                    "runDetails": {"builder": {"id": ""}, "metadata": {
                        "invocationId": "a" * 25, "startedOn": STAMP, "finishedOn": STAMP,
                        "buildkit_metadata": {"vcs": vcs},
                        "buildkit_completeness": {"request": False, "resolvedDependencies": False}}}},
            }
            request = stmt_obj["predicate"]["buildDefinition"]["externalParameters"]["request"]
            if decoder_component == "decoder-component":
                request["locals"].insert(1, {"name": "decoder-component"})
                request["root"]["request"]["args"].update({
                    "context:decoder-component": "local:decoder-component",
                    "sharedkey:localdir:decoder-component": "decoder-component",
                    "frontend.caps": "moby.buildkit.frontend.contexts+forward"})
            if context_options is not None:
                request["root"]["request"]["args"].update(context_options)
            if extra_local is not None:
                request["locals"].append({"name": extra_local})
            if decoder_component != "decoder-component":
                repo, component_digest = (component_material or decoder_component).split("@", 1)
                stmt_obj["predicate"]["buildDefinition"]["resolvedDependencies"].append({
                    "uri": "pkg:docker/" + repo + "?digest=" + component_digest + "&platform=linux%2F" + arch,
                    "digest": {"sha256": component_digest[7:]}})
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
                         "statement (object shape)")
        self.assertEqual(oci.provenance_difference({"known": "synthetic"}, {"known": "expected"}),
                         "statement.known (value)")
        self.assertEqual(oci.provenance_difference({"known": True}, {"known": 1}),
                         "statement.known (type)")
        self.assertIsNone(oci.provenance_difference({"known": [1]}, {"known": [1]}))

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        (self.root / "LICENSE").write_text("synthetic licence")
        (self.root / "THIRD_PARTY_NOTICES.md").write_text("synthetic notice")
        (self.root / "pkg/podcairn").mkdir(parents=True)
        (self.root / "pkg/podcairn/VERSION").write_text("1.2.3\n")
        self.path = self.root / "candidate.tar"

    def test_copy_history_matches_actual_directory_operand(self):
        index = archive(self.path, self.root)
        oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)
        index = archive(self.path, self.root, history_command="COPY /notices /licenses/ffmpeg/ # buildkit")
        with self.assertRaisesRegex(ValueError, r"history\[5\]\.created_by"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_buildx_node_scoped_decoder_cache_key(self):
        # Buildx 0.39.1 appends a random eight-byte hexadecimal node ID.
        # It is a cache hint, not a component identity or source digest.
        for suffix in ("", ":0123456789abcdef", ":fedcba9876543210"):
            with self.subTest(suffix=suffix):
                index = archive(self.path, self.root, context_options={
                    "sharedkey:localdir:decoder-component": "decoder-component" + suffix})
                oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_context_metadata_rejects_unexpected_values_and_materials(self):
        for options in ({"context:decoder-component": "local:other"},
                        {"sharedkey:localdir:decoder-component": "/synthetic/private"},
                        {"sharedkey:localdir:decoder-component": "decoder-component:1234"},
                        {"sharedkey:localdir:decoder-component": "decoder-component:0123456789abcdef/other"},
                        {"sharedkey:localdir:decoder-component": "other:0123456789abcdef"},
                        {"sharedkey:localdir:decoder-component": 1},
                        {"frontend.caps": "unrecognized"}, {"unknown": "synthetic"}):
            with self.subTest(options=options):
                index = archive(self.path, self.root, context_options=options)
                with self.assertRaisesRegex(ValueError, "unexpected provenance metadata"):
                    oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)
        index = archive(self.path, self.root, extra_local="unexpected")
        with self.assertRaisesRegex(ValueError, "unexpected provenance metadata"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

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

    def test_final_image_component_reference_must_match_local_qualification(self):
        index = archive(self.path, self.root, decoder_component="ghcr.io/example/component@sha256:" + "a" * 64)
        with self.assertRaisesRegex(ValueError, "unexpected runtime configuration"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN)

    def test_admitted_layout_verifies_material_and_preserves_bytes(self):
        repo = "ghcr.io/example/component"
        image = repo + "@sha256:" + "a" * 64
        lock = self.root / "pins.json"
        value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 2,
                 "repository": repo, "components": {arch: {"digest": "sha256:" + "a" * 64,
                 "manifest_sha256": "b" * 64, "recipe_sha256": "c" * 64,
                 "qualification_policy_sha256": "d" * 64} for arch in ("amd64", "arm64")}}
        lock.write_text(json.dumps(value, sort_keys=True, separators=(",", ":")) + "\n")
        index = archive(self.path, self.root, decoder_component=image)
        target = self.root / "admitted-layout"
        oci.materialize_layout(self.path, index, REV, self.root, target, origin=ORIGIN,
                               decoder_component="admitted", component_lock=lock)
        with tarfile.open(self.path) as tar:
            expected = {m.name: tar.extractfile(m).read() for m in tar if m.isfile()}
        self.assertEqual({p.relative_to(target).as_posix(): p.read_bytes() for p in target.rglob("*") if p.is_file()}, expected)
        index = archive(self.path, self.root, decoder_component=image,
                        component_material=repo + "@sha256:" + "f" * 64)
        with self.assertRaisesRegex(ValueError, "unexpected provenance metadata"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN,
                        decoder_component="admitted", component_lock=lock)

    def test_admitted_component_rejects_local_cache_hint(self):
        repo = "ghcr.io/example/component"
        image = repo + "@sha256:" + "a" * 64
        lock = self.root / "pins.json"
        value = {"schema": "org.podcairn.decoder-component-pins", "schema_version": 2,
                 "repository": repo, "components": {arch: {"digest": "sha256:" + "a" * 64,
                 "manifest_sha256": "b" * 64, "recipe_sha256": "c" * 64,
                 "qualification_policy_sha256": "d" * 64} for arch in ("amd64", "arm64")}}
        lock.write_text(json.dumps(value, sort_keys=True, separators=(",", ":")) + "\n")
        index = archive(self.path, self.root, decoder_component=image, context_options={
            "sharedkey:localdir:decoder-component": "decoder-component:0123456789abcdef"})
        with self.assertRaisesRegex(ValueError, "unexpected provenance metadata"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN,
                        decoder_component="admitted", component_lock=lock)

    def test_digest_inspection_fails_closed_until_pins_are_admitted(self):
        index = archive(self.path, self.root)
        with self.assertRaisesRegex(ValueError, "component repository is not owner-admitted"):
            oci.inspect(self.path, index, REV, self.root, origin=ORIGIN, decoder_component="admitted")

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
