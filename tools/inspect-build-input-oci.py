#!/usr/bin/env python3
"""Verify an inert OCI payload image against an already verified bundle tree."""
import argparse
import hashlib
import importlib.util
import io
import json
import re
import tarfile
import tempfile
import zlib
from pathlib import Path

MAX_ARCHIVE = 8 * 1024 * 1024 * 1024
MAX_BLOB = 4 * 1024 * 1024 * 1024
MAX_FILES = 256
INDEX = "application/vnd.oci.image.index.v1+json"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
CONFIG = "application/vnd.oci.image.config.v1+json"
LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"
_spec = importlib.util.spec_from_file_location(
    "build_input_bundle", Path(__file__).with_name("build-input-bundle.py"))
bundle_tool = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(bundle_tool)


def require(ok, message):
    if not ok:
        raise ValueError(message)


def decode(raw):
    def unique(pairs):
        obj = {}
        for key, value in pairs:
            require(key not in obj, "duplicate JSON key")
            obj[key] = value
        return obj
    return json.loads(raw, object_pairs_hook=unique,
                      parse_constant=lambda _: require(False, "invalid JSON constant"))


def digest_file(path):
    value = hashlib.sha256()
    size = 0
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            size += len(block)
            value.update(block)
    return "sha256:" + value.hexdigest(), size


def copy_checked(source, destination, expected_digest=None):
    value = hashlib.sha256()
    size = 0
    with source, destination.open("xb") as output:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            size += len(block)
            require(size <= MAX_BLOB, "oversize OCI blob")
            value.update(block)
            output.write(block)
    actual = "sha256:" + value.hexdigest()
    require(expected_digest is None or actual == expected_digest, "OCI blob digest mismatch")
    return actual, size


def safe_path(name):
    require(isinstance(name, str) and name and not name.startswith("/")
            and all(part not in {"", ".", ".."} for part in name.split("/")),
            "unsafe OCI payload path")
    return name


def expected_payload(bundle_path, root, revision):
    require(root.is_dir() and not root.is_symlink(), "verified input tree is unavailable")
    manifest = bundle_tool.read_bundle(bundle_path, expected_revision=revision)
    manifest_data = (json.dumps(manifest, sort_keys=True, indent=2) + "\n").encode()
    files = {"manifest.json": (None, manifest_data)}
    for row in manifest["entries"]:
        path = safe_path(row["path"])
        files["inputs/" + path] = (root / path, row)
    require(len(files) <= MAX_FILES, "excess verified input files")
    expected = {}
    for name, (path, expected_row) in files.items():
        if path is None:
            data = expected_row
            expected[name] = ("sha256:" + hashlib.sha256(data).hexdigest(), len(data), data)
            continue
        require(path.is_file() and not path.is_symlink(), "verified input file is missing")
        actual = digest_file(path)
        if expected_row is not None:
            require(actual == ("sha256:" + expected_row["sha256"], expected_row["size"]),
                    "verified input tree disagrees with bundle manifest")
        expected[name] = (*actual, path)
    return expected


def decompress_layer(source, destination, diff_id):
    decoder = zlib.decompressobj(wbits=31)
    digest = hashlib.sha256()
    size = 0
    with source.open("rb") as compressed, destination.open("xb") as raw:
        while True:
            block = compressed.read(1024 * 1024)
            if not block:
                break
            data = decoder.decompress(block)
            size += len(data)
            require(size <= MAX_BLOB and not decoder.unused_data and not decoder.unconsumed_tail,
                    "invalid or oversized OCI layer stream")
            digest.update(data)
            raw.write(data)
        tail = decoder.flush()
        size += len(tail)
        digest.update(tail)
        raw.write(tail)
    require(decoder.eof and "sha256:" + digest.hexdigest() == diff_id,
            "OCI layer diffID mismatch")


def compare_layer(path, expected):
    seen = set()
    seen_directories = set()
    allowed_directories = set()
    for name in expected:
        parent = Path(name).parent
        while parent != Path("."):
            allowed_directories.add(parent.as_posix())
            parent = parent.parent
    with tarfile.open(path, "r:") as layer:
        for member in layer:
            name = safe_path(member.name.rstrip("/") if member.isdir() else member.name)
            if member.isdir():
                require(name in allowed_directories and name not in seen_directories
                        and member.uid == member.gid == 0 and not member.pax_headers,
                        "unexpected OCI payload directory")
                seen_directories.add(name)
                continue
            require(member.isfile() and not member.issym() and not member.islnk()
                    and name in expected and name not in seen and member.mode & 0o111 == 0
                    and member.uid == member.gid == 0 and not member.pax_headers,
                    "unexpected or duplicate payload file")
            digest = hashlib.sha256()
            size = 0
            expected_source = expected[name][2]
            target_stream = io.BytesIO(expected_source) if isinstance(expected_source, bytes) else expected_source.open("rb")
            with layer.extractfile(member) as source, target_stream as target:
                while True:
                    data = source.read(1024 * 1024)
                    if not data:
                        break
                    size += len(data)
                    digest.update(data)
                    require(target.read(len(data)) == data, "OCI payload file content mismatch")
                require(not target.read(1), "OCI payload file size mismatch")
            require(("sha256:" + digest.hexdigest(), size) == expected[name][:2],
                    "OCI payload file digest mismatch")
            seen.add(name)
        layer.fileobj.seek(layer.offset)
        while block := layer.fileobj.read(1024 * 1024):
            require(not any(block), "nonzero or hidden OCI payload tar trailer")
    require(seen == set(expected), "OCI payload file inventory mismatch")


def inspect(archive_path, expected_digest, arch, bundle_path, revision, verified_root):
    require(arch in {"amd64", "arm64"}, "unsupported OCI payload architecture")
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", expected_digest), "invalid OCI payload digest")
    require(archive_path.is_file() and not archive_path.is_symlink()
            and archive_path.stat().st_size <= MAX_ARCHIVE, "invalid or oversize OCI archive")
    expected = expected_payload(bundle_path, verified_root, revision)
    with tempfile.TemporaryDirectory(prefix="podcairn-input-oci-") as temporary:
        temp = Path(temporary)
        blobs = {}
        _used_blobs = set()
        entries = set()
        total = 0
        with tarfile.open(archive_path, "r:") as outer:
            for member in outer:
                name = safe_path(member.name.rstrip("/") if member.isdir() else member.name)
                require(name not in entries, "duplicate OCI archive member")
                require(len(entries) < MAX_FILES + 32, "excess OCI archive members")
                entries.add(name)
                if member.isdir():
                    require(name in {"blobs", "blobs/sha256"}, "unexpected OCI archive directory")
                    continue
                require(member.isfile() and not member.issym() and not member.islnk(),
                        "unexpected OCI archive member type")
                if name in {"oci-layout", "index.json"}:
                    data = outer.extractfile(member).read(16 * 1024 * 1024 + 1)
                    require(len(data) == member.size and len(data) <= 16 * 1024 * 1024,
                            "oversize OCI metadata")
                    blobs[name] = data
                    continue
                match = re.fullmatch(r"blobs/sha256/([0-9a-f]{64})", name)
                require(match is not None, "unexpected OCI archive path")
                path = temp / match[1]
                digest, size = copy_checked(outer.extractfile(member), path,
                                            "sha256:" + match[1])
                require(size == member.size, "OCI archive descriptor size mismatch")
                total += size
                require(total <= MAX_ARCHIVE, "oversize OCI blob inventory")
                blobs[name] = path

        require(decode(blobs["oci-layout"]) == {"imageLayoutVersion": "1.0.0"},
                "unsupported OCI layout")
        index = decode(blobs["index.json"])
        require(type(index) is dict and set(index) <= {"schemaVersion", "mediaType", "manifests", "annotations"}
                and index.get("schemaVersion") == 2 and index.get("mediaType") == INDEX
                and type(index.get("manifests")) is list and len(index["manifests"]) == 1,
                "unexpected OCI payload index")

        def blob(desc, media, *, as_path=False):
            require(type(desc) is dict and desc.get("mediaType") == media
                    and set(desc) <= {"mediaType", "digest", "size", "platform", "annotations"}
                    and isinstance(desc.get("digest"), str)
                    and re.fullmatch(r"sha256:[0-9a-f]{64}", desc.get("digest", ""))
                    and type(desc.get("size")) is int, "unexpected OCI descriptor")
            value = blobs.get("blobs/sha256/" + desc["digest"][7:])
            require(value is not None, "missing OCI payload blob")
            _used_blobs.add(desc["digest"][7:])
            if isinstance(value, Path):
                digest, size = digest_file(value)
                require(digest == desc["digest"] and size == desc["size"],
                        "OCI descriptor mismatch")
                require(as_path or size <= 16 * 1024 * 1024, "oversize OCI metadata blob")
                return value if as_path else value.read_bytes()
            require("sha256:" + hashlib.sha256(value).hexdigest() == desc["digest"]
                    and len(value) == desc["size"], "OCI metadata descriptor mismatch")
            return value

        descriptor = index["manifests"][0]
        require(type(descriptor) is dict, "unexpected OCI image descriptor")
        if descriptor.get("mediaType") == INDEX:
            index = decode(blob(descriptor, INDEX))
            require(type(index) is dict and set(index) <= {"schemaVersion", "mediaType", "manifests", "annotations"}
                    and index.get("schemaVersion") == 2 and index.get("mediaType") == INDEX
                    and type(index.get("manifests")) is list and len(index["manifests"]) == 1,
                    "unexpected nested OCI index")
            descriptor = index["manifests"][0]
        require(type(descriptor) is dict, "unexpected OCI image descriptor")
        require(set(descriptor) <= {"mediaType", "digest", "size", "platform", "annotations"}
                and descriptor.get("platform") == {"os": "linux", "architecture": arch},
                "OCI payload platform mismatch")
        manifest = decode(blob(descriptor, MANIFEST))
        require(type(manifest) is dict and set(manifest) == {"schemaVersion", "mediaType", "config", "layers"}
                and manifest.get("schemaVersion") == 2 and manifest.get("mediaType") == MANIFEST
                and type(manifest.get("layers")) is list and len(manifest["layers"]) == 1,
                "unexpected OCI payload manifest")
        config_raw = blob(manifest["config"], CONFIG)
        config = decode(config_raw)
        required_config = {"architecture", "os", "config", "history", "rootfs"}
        timestamp = re.compile(r"20[0-9]{2}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z")
        require(frozenset(config) in {frozenset(required_config), frozenset(required_config | {"created"})},
                "unexpected OCI payload image configuration shape")
        require(config.get("architecture") == arch and config.get("os") == "linux"
                and config.get("config") == {}, "OCI payload image has executable configuration")
        if "created" in config:
            require(isinstance(config["created"], str) and timestamp.fullmatch(config["created"]),
                    "invalid OCI payload image timestamp")
        require(type(config.get("history")) is list and len(config["history"]) == 1
                and type(config["history"][0]) is dict
                and set(config["history"][0]) == {"created", "created_by", "comment"}
                and isinstance(config["history"][0].get("created"), str)
                and timestamp.fullmatch(config["history"][0].get("created", ""))
                and config["history"][0].get("created_by") ==
                "ADD podcairn-build-inputs.tar / # buildkit"
                and config["history"][0].get("comment") == "buildkit.dockerfile.v0",
                "unexpected OCI payload build history")
        rootfs = config.get("rootfs")
        require(type(rootfs) is dict and set(rootfs) == {"type", "diff_ids"}
                and rootfs.get("type") == "layers"
                and type(rootfs.get("diff_ids")) is list and len(rootfs["diff_ids"]) == 1,
                "unexpected OCI payload rootfs")
        compressed_path = blob(manifest["layers"][0], LAYER, as_path=True)
        raw_path = temp / "payload-layer.tar"
        decompress_layer(compressed_path, raw_path, rootfs["diff_ids"][0])
        compare_layer(raw_path, expected)
        actual = "sha256:" + hashlib.sha256(blobs["index.json"]).hexdigest()
        require(actual == expected_digest, "OCI payload index digest mismatch")
        referenced = {"blobs/sha256/" + digest for digest in _used_blobs}
        present = {name for name in blobs if name.startswith("blobs/")}
        require(referenced == present, "unreferenced or missing OCI payload blobs")
        print("verified inert build-input OCI payload", expected_digest, arch,
              "files", len(expected), "bytes", total)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("index_digest")
    parser.add_argument("arch", choices=("amd64", "arm64"))
    parser.add_argument("bundle", type=Path)
    parser.add_argument("revision")
    parser.add_argument("verified_root", type=Path)
    args = parser.parse_args()
    inspect(args.archive, args.index_digest, args.arch, args.bundle, args.revision, args.verified_root)


if __name__ == "__main__":
    try:
        main()
    except (OSError, UnicodeError, tarfile.TarError, ValueError, zlib.error, KeyError) as error:
        raise SystemExit(f"Build-input OCI payload refused: {error}") from error
