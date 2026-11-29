#!/usr/bin/env python3
"""Inspect an OCI archive, and optionally make a single-platform Docker load tar.

The original OCI archive and index are never changed. The load tar carries
the exact image config and uncompressed layer bytes; Docker must subsequently
report the same config digest. Only the scratch image's expected files are
accepted. This is build tooling, not application runtime code.
"""
import argparse
import gzip
import hashlib
import io
import json
import re
import tarfile
from pathlib import Path, PurePosixPath

LIMIT = 64 * 1024 * 1024
FILES = {
    "podstash",
    "etc/passwd",
    "etc/ssl/certs/ca-certificates.crt",
    "licenses/LICENSE",
    "licenses/THIRD_PARTY_NOTICES.md",
}
DIRS = {"etc", "etc/ssl", "etc/ssl/certs", "licenses"}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def tarname(name):
    if name.startswith("./"):
        name = name[2:]
    name = name.rstrip("/")
    require(not name.startswith("/") and ".." not in PurePosixPath(name).parts,
            "unsafe archive path")
    return name


def put(tar, name, data):
    entry = tarfile.TarInfo(name)
    entry.size = len(data)
    tar.addfile(entry, io.BytesIO(data))


def inspect(archive, expected, revision, source, arch=None, output=None, *, origin=None):
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", expected), "invalid index digest")
    require(re.fullmatch(r"[0-9a-f]{40}", revision), "invalid source revision")
    require(archive.stat().st_size <= LIMIT, "oversize OCI archive")
    with tarfile.open(archive, "r:") as tar:
        entries = {}
        for m in tar:
            name = tarname(m.name)
            if m.isdir():
                require(name in {"", ".", "blobs", "blobs/sha256"}, "unexpected OCI directory")
                continue
            require(m.isfile() and name not in entries and 0 <= m.size <= LIMIT,
                    "invalid or duplicate OCI member")
            require(name in {"index.json", "oci-layout"} or
                    re.fullmatch(r"blobs/sha256/[0-9a-f]{64}", name), "unexpected OCI member")
            data = tar.extractfile(m).read()
            if name.startswith("blobs/"):
                require(digest(data).split(":")[1] == name.split("/")[-1],
                        "OCI blob digest mismatch")
            entries[name] = data

    seen = set()

    def blob(desc):
        d = desc["digest"]
        require(re.fullmatch(r"sha256:[0-9a-f]{64}", d), "invalid blob digest")
        name = "blobs/sha256/" + d[7:]
        data = entries[name]
        require(len(data) == desc["size"], "descriptor size mismatch")
        seen.add(name)
        return data

    require(json.loads(entries["oci-layout"])["imageLayoutVersion"] == "1.0.0",
            "unsupported OCI layout")
    raw = entries["index.json"]
    index = json.loads(raw)
    if digest(raw) != expected:
        matches = [d for d in index["manifests"] if d["digest"] == expected]
        require(len(matches) == 1 and len(index["manifests"]) == 1,
                "layout does not point to expected index")
        raw = blob(matches[0])
        index = json.loads(raw)
    if "blobs/sha256/" + expected[7:] in entries:
        require(entries["blobs/sha256/" + expected[7:]] == raw, "duplicate index mismatch")
        seen.add("blobs/sha256/" + expected[7:])
    require(digest(raw) == expected and index["schemaVersion"] == 2,
            "image index mismatch")
    images = {}
    attestations = {}
    for desc in index["manifests"]:
        manifest = json.loads(blob(desc))
        config_raw = blob(manifest["config"])
        config = json.loads(config_raw)
        plat = desc.get("platform", {})
        a = plat.get("architecture")
        if a == "unknown" and plat.get("os") == "unknown":
            annotation = desc.get("annotations", {})
            require(annotation.get("vnd.docker.reference.type") == "attestation-manifest",
                    "unknown non-attestation descriptor")
            subject = annotation["vnd.docker.reference.digest"]
            require(subject not in attestations, "duplicate attestation")
            statements = []
            for layer in manifest["layers"]:
                require(layer["mediaType"] == "application/vnd.in-toto+json",
                        "unexpected attestation layer")
                stmt = json.loads(blob(layer))
                require(any("sha256:" + x.get("digest", {}).get("sha256", "") == subject
                            for x in stmt["subject"]), "attestation subject mismatch")
                require(stmt["predicateType"].startswith("https://slsa.dev/provenance/"),
                        "unexpected attestation predicate")
                # Buildx may collect the complete CI event by default. It
                # is not needed to verify the build, and must not be exported.
                def ci_metadata(value):
                    if isinstance(value, dict):
                        return any(k.lower().startswith("github_") or ci_metadata(v)
                                   for k, v in value.items())
                    if isinstance(value, list):
                        return any(ci_metadata(v) for v in value)
                    return False

                require(not ci_metadata(stmt), "unexpected CI event metadata")
                if origin:
                    vcs = stmt["predicate"]["runDetails"]["metadata"]["buildkit_metadata"]["vcs"]
                    require(vcs["revision"] == revision and vcs["source"].removesuffix(".git") == origin,
                            "provenance source mismatch")
                    require(vcs.get("localdir:context", ".") == "." and
                            vcs.get("localdir:dockerfile", ".") == ".", "unexpected provenance paths")
                statements.append(stmt)
            require(statements, "empty provenance")
            attestations[subject] = statements
            continue
        require(plat.get("os") == "linux" and a in {"amd64", "arm64"} and a not in images,
                "invalid or duplicate image platform")
        require(config["os"] == "linux" and config["architecture"] == a,
                "image config platform mismatch")
        c = config["config"]
        require(c["User"] == "nobody" and c["Entrypoint"] == ["/podstash"],
                "unexpected runtime configuration")
        require(c.get("Labels", {}) == {"org.opencontainers.image.revision": revision},
                "image revision mismatch")
        env = set(c.get("Env", []))
        require({"DATA_DIR=/data", "POLL_INTERVAL=60m"} <= env <= {
            "DATA_DIR=/data", "POLL_INTERVAL=60m",
            "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        },
                "unexpected runtime environment")
        layers = []
        files = {}
        for layer, diffid in zip(manifest["layers"], config["rootfs"]["diff_ids"], strict=True):
            compressed = blob(layer)
            require(layer["mediaType"] == "application/vnd.oci.image.layer.v1.tar+gzip",
                    "unexpected image layer encoding")
            with gzip.GzipFile(fileobj=io.BytesIO(compressed)) as g:
                data = g.read(LIMIT + 1)
            require(len(data) <= LIMIT and digest(data) == diffid, "layer diffID mismatch")
            layers.append(data)
            with tarfile.open(fileobj=io.BytesIO(data), mode="r:") as fs:
                for member in fs:
                    name = tarname(member.name)
                    if member.isdir():
                        require(name in DIRS or name in {"", "."}, "unexpected runtime directory")
                        continue
                    require(member.isfile() and name in FILES and name not in files,
                            "unexpected runtime file")
                    files[name] = fs.extractfile(member).read()
        require(set(files) == FILES, "runtime file inventory mismatch")
        for name in ("LICENSE", "THIRD_PARTY_NOTICES.md"):
            require(files["licenses/" + name] == (source / name).read_bytes(),
                    "notice mismatch")
        require(files["podstash"].startswith(b"\x7fELF"), "not an ELF binary")
        machine = int.from_bytes(files["podstash"][18:20], "little")
        require(machine == {"amd64": 62, "arm64": 183}[a], "ELF architecture mismatch")
        require(b"nobody:x:65534:65534:" in files["etc/passwd"], "unexpected runtime user")
        print(a, "manifest", desc["digest"], "config", manifest["config"]["digest"],
              "binary", digest(files["podstash"]),
              "CA", digest(files["etc/ssl/certs/ca-certificates.crt"]))
        print(a, "rootfs", sorted(files))
        images[a] = (desc["digest"], manifest["config"]["digest"], config_raw, layers)

    require(set(images) == {"amd64", "arm64"}, "both architectures required")
    require(set(attestations) == {v[0] for v in images.values()}, "missing provenance")
    require(seen == {n for n in entries if n.startswith("blobs/")}, "unreferenced OCI blobs")
    print("verified image index", expected, "revision", revision)
    if arch:
        _, config_digest, config_raw, layers = images[arch]
        config_name = config_digest[7:] + ".json"
        names = [f"layer-{i}.tar" for i in range(len(layers))]
        with tarfile.open(output, "x:") as tar:
            put(tar, config_name, config_raw)
            for name, data in zip(names, layers, strict=True):
                put(tar, name, data)
            put(tar, "manifest.json", json.dumps([{
                "Config": config_name, "RepoTags": ["podstash:candidate"], "Layers": names
            }]).encode())
        print("expected loaded config", config_digest)
    return images


def main():
    p = argparse.ArgumentParser()
    p.add_argument("archive", type=Path)
    p.add_argument("index_digest")
    p.add_argument("revision")
    p.add_argument("--source", type=Path, default=Path("."))
    p.add_argument("--origin", required=True)
    p.add_argument("--arch", choices=["amd64", "arm64"])
    p.add_argument("--docker-tar", type=Path)
    a = p.parse_args()
    require(bool(a.arch) == bool(a.docker_tar), "arch and docker-tar must be paired")
    require(re.fullmatch(r"https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", a.origin),
            "expected public HTTPS origin without credentials")
    inspect(a.archive, a.index_digest, a.revision, a.source, a.arch, a.docker_tar, origin=a.origin)


if __name__ == "__main__":
    main()
