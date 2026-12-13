#!/usr/bin/env python3
"""Inspect an OCI archive, and optionally make a single-platform Docker load tar.

The original OCI archive and index are never changed. The load tar carries
the exact image config and uncompressed layer bytes; Docker must subsequently
report the same config digest. Only the scratch image's expected files are
accepted. This is build tooling, not application runtime code.
"""
import argparse
import zlib
import hashlib
import io
import importlib.util
import json
import re
import tarfile
from pathlib import Path

LIMIT = 128 * 1024 * 1024
MEMBERS = 96
INDEX = "application/vnd.oci.image.index.v1+json"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
CONFIG = "application/vnd.oci.image.config.v1+json"
LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"
PREDICATE = "https://slsa.dev/provenance/v1"
BASE = "b06f2e2c1335c73a9a528db388690cf5190e2d93d1352bfe962ddd2cfc21b968"
CA = "sha256:5961c0a3c65459931c023e0075c09733f09aea4ca439cb85bc4a08bb4f3f568b"
PASSWD = "sha256:31a94f06f17bc3b9085fccab1d0fa6ee9e79c4a1e4d91f617fa5de95863be015"
HISTORY = [
    "COPY /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ # buildkit",
    "COPY /tmp/podcairn-runtime-passwd /etc/passwd # buildkit",
    "COPY /podcairn /podcairn # buildkit",
    "COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/ # buildkit",
    "COPY /decoder/podcairn-ffmpeg /podcairn-ffmpeg # buildkit",
    "COPY /decoder/notices /licenses/ffmpeg/ # buildkit",
    "USER nobody",
    "ENV CONFIG_DIR=/config MEDIA_DIR=/media",
    "EXPOSE 8080/tcp",
    'ENTRYPOINT ["/podcairn"]',
]
NOTICE_HASHES = {
    "COPYING.LGPLv2.1": "246041b6ecf9bc32d718a62c57877c78b5eb397b6467e74ed7ae2626ab189c30",
    "COPYING.LGPLv3": "da7eabb7bafdf7d3ae5e9f223aa5bdc1eece45ac569dc21b3b037520b4464768",
    "LICENSE.md": "e6dc72d5665a1ebd6dcc841de59278dad4ca77ecc47b03f1064a55c3e9ea8bb8",
    "CREDITS": "28ecc96d495fa5ad48c76739a8f8d2c8980548d7a171585a6eb3f27a9ac8e4a2",
}
# Reuse the native export ELF validator instead of a weaker duplicate.
_decoder_spec = importlib.util.spec_from_file_location("decoder_verify", Path(__file__).with_name("decoder") / "verify-artifacts.py")
_decoder = importlib.util.module_from_spec(_decoder_spec)
_decoder_spec.loader.exec_module(_decoder)

NOTICE_HASHES.update(_decoder.native_notice_pins())
FILES = {
    "podcairn",
    "podcairn-ffmpeg",
    "licenses/ffmpeg/PodCairn-MIT",
    "etc/passwd",
    "etc/ssl/certs/ca-certificates.crt",
    "licenses/LICENSE",
    "licenses/THIRD_PARTY_NOTICES.md",
}
FILES |= {"licenses/ffmpeg/" + name for name in NOTICE_HASHES}
DIRS = {"etc", "etc/ssl", "etc/ssl/certs", "licenses", "licenses/ffmpeg"}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def keys(obj, expected):
    require(type(obj) is dict and set(obj) == set(expected.split()), "unexpected JSON object shape")


def decode(data):
    def unique(pairs):
        obj = {}
        for key, value in pairs:
            require(key not in obj, "duplicate JSON key")
            obj[key] = value
        return obj
    return json.loads(data, object_pairs_hook=unique,
                      parse_constant=lambda _: require(False, "invalid JSON constant"))


def timestamp(value):
    require(isinstance(value, str) and re.fullmatch(
        r"20[0-9]{2}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z",
        value), "unexpected timestamp")
    return value


def descriptor(desc, media, extra=""):
    keys(desc, "mediaType digest size " + extra)
    require(desc["mediaType"] == media and isinstance(desc["digest"], str)
            and re.fullmatch(r"sha256:[0-9a-f]{64}", desc["digest"])
            and type(desc["size"]) is int and 0 <= desc["size"] <= LIMIT,
            "unexpected descriptor")


def index_shape(index):
    keys(index, "schemaVersion mediaType manifests")
    require(type(index["schemaVersion"]) is int and index["schemaVersion"] == 2
            and index["mediaType"] == INDEX and type(index["manifests"]) is list,
            "unexpected index")


def manifest_shape(manifest, attestation=False):
    keys(manifest, "schemaVersion mediaType config layers" +
         (" artifactType subject" if attestation else ""))
    require(type(manifest["schemaVersion"]) is int and manifest["schemaVersion"] == 2
            and manifest["mediaType"] == MANIFEST and type(manifest["layers"]) is list,
            "unexpected manifest")


def provenance_difference(actual, expected, path="statement"):
    """Report expected field paths and shape counts, never metadata values."""
    if type(actual) is not type(expected):
        return path + " (type)"
    if isinstance(expected, dict):
        if actual.keys() != expected.keys():
            safe_keys = sorted(key for key in actual if isinstance(key, str) and
                               re.fullmatch(r"[A-Za-z][A-Za-z0-9._-]{0,80}", key))
            details = "actual_field_names=" + ",".join(safe_keys)
            request_args = actual.get("args") if path.endswith(".request") else None
            if isinstance(request_args, dict):
                arg_keys = sorted(key for key in request_args if isinstance(key, str) and
                                  re.fullmatch(r"[A-Za-z][A-Za-z0-9._:-]{0,100}", key))
                details += "; request_arg_names=" + ",".join(arg_keys)
            root_value = actual.get("root") if path.endswith(".request") else None
            root_request = root_value.get("request", {}) if isinstance(root_value, dict) else {}
            root_args = root_request.get("args", {}) if isinstance(root_request, dict) else {}
            if path.endswith(".request") and isinstance(root_args, dict):
                root_arg_keys = sorted(key for key in root_args if isinstance(key, str) and
                                       re.fullmatch(r"[A-Za-z][A-Za-z0-9._:-]{0,100}", key))
                details += "; root_request_arg_names=" + ",".join(root_arg_keys)
            return path + f" (object shape: actual_keys={len(actual)} expected_keys={len(expected)}; " + \
                details + ")"
        for key in expected:
            difference = provenance_difference(actual[key], expected[key], path + "." + key)
            if difference:
                return difference
    elif isinstance(expected, list):
        if len(actual) != len(expected):
            return path + " (list length)"
        for i, (a, e) in enumerate(zip(actual, expected, strict=True)):
            difference = provenance_difference(a, e, path + f"[{i}]")
            if difference:
                return difference
    elif actual != expected:
        return path + " (value)"
    return None


def offline_context_args(request):
    args = request.get("args")
    require(type(args) is dict and set(args) == {
        "context:podcairn-inputs", "frontend.caps", "sharedkey:localdir:podcairn-inputs",
    }, "unexpected offline build context argument shape")
    require(args["context:podcairn-inputs"] == "local:podcairn-inputs",
            "unexpected offline build context identity")
    require(args["frontend.caps"] == "moby.buildkit.frontend.contexts+forward",
            "unexpected offline build context capability")
    shared_key = args["sharedkey:localdir:podcairn-inputs"]
    key_shape = "type=" + type(shared_key).__name__
    if isinstance(shared_key, str):
        prefix = "podcairn-inputs:"
        suffix = shared_key[len(prefix):] if shared_key.startswith(prefix) else ""
        key_shape += (f",length={len(shared_key)},prefix_match={shared_key.startswith(prefix)},"
                      f"suffix_length={len(suffix)},suffix_hex={bool(re.fullmatch(r'[a-f0-9]+', suffix))},"
                      f"whole_hex={bool(re.fullmatch(r'[a-f0-9]+', shared_key))},"
                      f"whole_lower_alnum={bool(re.fullmatch(r'[a-z0-9]+', shared_key))},"
                      f"colon_count={shared_key.count(':')}")
    # Buildx derives this basename from the verified-inputs named-context
    # directory and appends its persisted 8-byte node identifier as hex.
    require(isinstance(shared_key, str)
            and re.fullmatch(r"verified-inputs:[a-f0-9]{16}", shared_key),
            "unexpected offline build session-key shape (" + key_shape + ")")
    return args


def provenance(stmt, subject, arch, revision, origin, *, offline_inputs=False, offline_dockerfile=None):
    # Exact schema of the pinned BuildKit minimal provenance, not a denylist.
    meta = stmt["predicate"]["runDetails"]["metadata"]
    invocation = meta["invocationId"]
    require(isinstance(invocation, str) and re.fullmatch(r"[a-z0-9]{25}", invocation),
            "unexpected invocation ID")
    vcs = {"localdir:context": ".", "localdir:dockerfile": ".",
           "revision": revision, "source": origin}
    context_args = (offline_context_args(stmt["predicate"]["buildDefinition"]["externalParameters"]
                                         ["request"]) if offline_inputs else None)
    config_path = Path(offline_dockerfile).name if offline_inputs else "Dockerfile"
    if offline_inputs:
        require(config_path == "Dockerfile.offline",
                "unexpected offline Dockerfile filename")
    require(isinstance(config_path, str) and config_path and "\0" not in config_path,
            "invalid provenance Dockerfile path")
    request_args = {"args": context_args} if context_args is not None else {}
    root_args = {"vcs:" + k: v for k, v in vcs.items()}
    if context_args is not None:
        root_args.update(context_args)
    locals_ = [{"name": "context"}, {"name": "dockerfile"}]
    if offline_inputs:
        locals_.append({"name": "podcairn-inputs"})
    expected = {
        "_type": "https://in-toto.io/Statement/v1",
        "predicateType": PREDICATE,
        "subject": [{"name": "pkg:docker/podcairn@candidate?platform=linux%2F" + arch,
                     "digest": {"sha256": subject[7:]}}],
        "predicate": {
            "buildDefinition": {
                "buildType": "https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md",
                "resolvedDependencies": [{
                    "uri": "pkg:docker/golang@1.27.5-alpine3.24?digest=sha256:" + BASE + "&platform=linux%2F" + arch,
                    "digest": {"sha256": BASE},
                }],
                "externalParameters": {
                    "configSource": {"path": config_path},
                    "request": {"frontend": "dockerfile.v0", **request_args,
                                "locals": locals_,
                                "root": {"configSource": {"path": config_path},
                                         "request": {"args": root_args}},
                                "compatibilityVersion": 30},
                },
                "internalParameters": {"builderPlatform": "linux/" + arch,
                                       "dockerfileVersion": "1.29.0",
                                       "targetPlatform": "linux/" + arch},
            },
            "runDetails": {
                "builder": {"id": ""},
                "metadata": {
                    "invocationId": invocation,
                    "startedOn": timestamp(meta["startedOn"]),
                    "finishedOn": timestamp(meta["finishedOn"]),
                    "buildkit_metadata": {"vcs": vcs},
                    "buildkit_completeness": {"request": False, "resolvedDependencies": False},
                },
            },
        },
    }
    # Canonical JSON equality distinguishes bools from integers.
    if json.dumps(stmt, sort_keys=True) != json.dumps(expected, sort_keys=True):
        raise ValueError("unexpected provenance metadata: " +
                         (provenance_difference(stmt, expected) or "canonical encoding"))


def runtime_config(config, arch, revision, version):
    keys(config, "architecture os config created history rootfs")
    require(config["architecture"] == arch and config["os"] == "linux",
            "image config platform mismatch")
    timestamp(config["created"])
    require(config["config"] == {
        "User": "nobody", "ExposedPorts": {"8080/tcp": {}},
        "Env": ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
                "CONFIG_DIR=/config", "MEDIA_DIR=/media"],
        "Entrypoint": ["/podcairn"], "WorkingDir": "/",
        "Labels": {"org.opencontainers.image.revision": revision, "org.opencontainers.image.version": version},
    }, "unexpected runtime configuration")
    keys(config["rootfs"], "type diff_ids")
    require(config["rootfs"]["type"] == "layers"
            and type(config["rootfs"]["diff_ids"]) is list
            and len(config["rootfs"]["diff_ids"]) == 6, "unexpected rootfs")
    require(type(config["history"]) is list and len(config["history"]) == len(HISTORY),
            "unexpected image history")
    for i, (item, command) in enumerate(zip(config["history"], HISTORY, strict=True)):
        expected = {"created": timestamp(item["created"]), "created_by": command,
                    "comment": "buildkit.dockerfile.v0"}
        if i >= 6:
            expected["empty_layer"] = True
        require(json.dumps(item, sort_keys=True) == json.dumps(expected, sort_keys=True),
                "unexpected history metadata")


def tarname(name):
    # Pinned exporter uses canonical relative POSIX paths.
    require(isinstance(name, str) and name and
            all(part not in {"", ".", ".."} for part in name.split("/")),
            "unsafe or noncanonical archive path")
    return name


def member_metadata(member, mode):
    require(member.uid == member.gid == 0 and member.uname == member.gname == ""
            and member.mode == mode and not member.pax_headers and not member.linkname
            and member.devmajor == member.devminor == 0 and
            type(member.mtime) is int and 0 <= member.mtime <= 4102444800,
            f"unexpected tar metadata for {member.name!r}: uid={member.uid} gid={member.gid} "
            f"uname={member.uname!r} gname={member.gname!r} mode={member.mode:o} "
            f"mtime={member.mtime!r} pax={member.pax_headers!r} link={member.linkname!r}")


def checked_members(tar):
    names = set()
    next_offset = 0
    for member in tar:
        name = tarname(member.name)
        require(name not in names and len(names) < MEMBERS, "duplicate or excess tar member")
        names.add(name)
        require(member.offset == next_offset and member.offset_data == member.offset + 512,
                "unexpected extended tar header")
        require(member.type in {tarfile.REGTYPE, tarfile.DIRTYPE}, "unexpected tar member type")
        tar.fileobj.seek(member.offset)
        header = tar.fileobj.read(512)
        canonical = (name + ("/" if member.isdir() and header[:100].rstrip(b"\0").endswith(b"/") else "")).encode()
        require(header[:100] == canonical.ljust(100, b"\0")
                and header[157:257] == bytes(100)
                and header[257:265] == b"ustar\x0000"
                and header[265:329] == bytes(64)
                and header[345:512] == bytes(167), "unexpected raw tar metadata")
        next_offset = member.offset_data + ((member.size + 511) // 512) * 512
        tar.fileobj.seek(member.offset_data + member.size)
        require(not any(tar.fileobj.read(next_offset - member.offset_data - member.size)),
                "nonzero tar padding")
        yield name, member
    require(not tar.pax_headers, "unexpected global tar metadata")
    # tarfile stops at the first end marker; reject concealed trailing bytes.
    tar.fileobj.seek(tar.offset)
    require(not any(tar.fileobj.read()), "nonzero trailing tar bytes")


def put(tar, name, data):
    entry = tarfile.TarInfo(name)
    entry.size = len(data)
    tar.addfile(entry, io.BytesIO(data))


def inspect(archive, expected, revision, source, arch=None, output=None, *, origin, native=None, evidence=None,
            offline_inputs=False, offline_dockerfile=None, layout=None):
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", expected), "invalid index digest")
    require(re.fullmatch(r"[0-9a-f]{40}", revision), "invalid source revision")
    version = (source / "pkg/podcairn/VERSION").read_text(encoding="ascii")
    require(re.fullmatch(r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\n", version), "invalid application version")
    version = version.strip()
    require(archive.stat().st_size <= LIMIT, "oversize OCI archive")
    require(re.fullmatch(r"https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", origin), "invalid public origin")
    with tarfile.open(archive, "r:") as tar:
        entries = {}
        for name, m in checked_members(tar):
            if m.isdir():
                require(name in {"blobs", "blobs/sha256"}, "unexpected OCI directory")
                member_metadata(m, 0o755)
                continue
            require(m.isfile() and name not in entries and 0 <= m.size <= LIMIT,
                    "invalid or duplicate OCI member")
            require(name in {"index.json", "oci-layout"} or
                    re.fullmatch(r"blobs/sha256/[0-9a-f]{64}", name), "unexpected OCI member")
            member_metadata(m, 0o644 if name == "index.json" else 0o444)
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

    require(decode(entries["oci-layout"]) == {"imageLayoutVersion": "1.0.0"},
            "unsupported OCI layout")
    raw = entries["index.json"]
    index = decode(raw)
    index_shape(index)
    require(len(index["manifests"]) == 1, "expected single OCI index reference")
    outer = index["manifests"][0]
    descriptor(outer, INDEX, "annotations")
    require(outer["digest"] == expected, "layout does not point to expected index")
    annotations = outer["annotations"]
    require(annotations == {
        "io.containerd.image.name": "docker.io/library/podcairn:candidate",
        "org.opencontainers.image.created": timestamp(annotations["org.opencontainers.image.created"]),
        "org.opencontainers.image.ref.name": "candidate",
    }, "unexpected layout annotations")
    raw = blob(outer)
    index = decode(raw)
    index_shape(index)
    platforms = {native} if native else {"amd64", "arm64"}
    require(platforms <= {"amd64", "arm64"}, "unexpected native platform")
    require(len(index["manifests"]) == 2 * len(platforms), "unexpected image and attestation inventory")
    if "blobs/sha256/" + expected[7:] in entries:
        require(entries["blobs/sha256/" + expected[7:]] == raw, "duplicate index mismatch")
        seen.add("blobs/sha256/" + expected[7:])
    require(digest(raw) == expected and index["schemaVersion"] == 2,
            "image index mismatch")
    images = {}
    attestations = {}
    # First inspect images; attestations are bound to exactly one of them.
    subjects = {}
    total = 0
    for desc in index["manifests"]:
        plat = desc["platform"]
        keys(plat, "os architecture")
        platform_arch = plat["architecture"]
        if plat == {"architecture": "unknown", "os": "unknown"}:
            continue
        descriptor(desc, MANIFEST, "platform")
        require(plat["os"] == "linux" and platform_arch in platforms and platform_arch not in images,
                "invalid or duplicate image platform")
        a = platform_arch
        manifest = decode(blob(desc))
        manifest_shape(manifest)
        descriptor(manifest["config"], CONFIG)
        config_raw = blob(manifest["config"])
        config = decode(config_raw)
        runtime_config(config, a, revision, version)
        subjects[desc["digest"]] = (a, {k: desc[k] for k in ("mediaType", "digest", "size")})
        layers = []
        files = {}
        for layer, diffid in zip(manifest["layers"], config["rootfs"]["diff_ids"], strict=True):
            descriptor(layer, LAYER)
            compressed = blob(layer)
            require(compressed[:10] == b"\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\xff",
                    "unexpected gzip metadata")
            decoder = zlib.decompressobj(wbits=31)
            data = decoder.decompress(compressed, LIMIT + 1)
            require(decoder.eof and not decoder.unused_data and not decoder.unconsumed_tail
                    and len(data) <= LIMIT and digest(data) == diffid, "layer diffID mismatch or invalid gzip stream")
            total += len(data)
            require(total <= LIMIT, "aggregate decompressed size exceeded")
            layers.append(data)
            with tarfile.open(fileobj=io.BytesIO(data), mode="r:") as fs:
                for name, member in checked_members(fs):
                    if member.isdir():
                        require(name in DIRS, "unexpected runtime directory")
                        member_metadata(member, 0o755)
                        continue
                    require(member.isfile() and name in FILES and name not in files,
                            "unexpected runtime file")
                    member_metadata(member, 0o755 if name in {"podcairn", "podcairn-ffmpeg"} else 0o644)
                    files[name] = fs.extractfile(member).read()
        require(set(files) == FILES, "runtime file inventory mismatch")
        for name in ("LICENSE", "THIRD_PARTY_NOTICES.md"):
            require(files["licenses/" + name] == (source / name).read_bytes(),
                    "notice mismatch")
        require(files["licenses/ffmpeg/PodCairn-MIT"] == (source / "LICENSE").read_bytes(), "decoder integration licence mismatch")
        for name, pin in NOTICE_HASHES.items():
            require(digest(files["licenses/ffmpeg/" + name]) == "sha256:" + pin, "decoder notice mismatch")
        _decoder.static_elf(files["podcairn-ffmpeg"], a)
        decoder_hash = digest(files["podcairn-ffmpeg"])
        if evidence is not None:
            evidence[a] = {"decoder": decoder_hash, "manifest": desc["digest"], "config": manifest["config"]["digest"]}
        print(a, "decoder", decoder_hash)
        require(files["podcairn"].startswith(b"\x7fELF"), "not an ELF binary")
        machine = int.from_bytes(files["podcairn"][18:20], "little")
        require(machine == {"amd64": 62, "arm64": 183}[a], "ELF architecture mismatch")
        require(digest(files["etc/passwd"]) == PASSWD and digest(files["etc/ssl/certs/ca-certificates.crt"]) == CA,
                "unexpected runtime user file or CA bundle")
        print(a, "manifest", desc["digest"], "config", manifest["config"]["digest"],
              "binary", digest(files["podcairn"]),
              "CA", digest(files["etc/ssl/certs/ca-certificates.crt"]))
        print(a, "rootfs", sorted(files))
        images[a] = (desc["digest"], manifest["config"]["digest"], config_raw, layers)

    require(set(images) == platforms, "required architecture inventory mismatch")
    for desc in index["manifests"]:
        if desc["platform"] != {"architecture": "unknown", "os": "unknown"}:
            continue
        descriptor(desc, MANIFEST, "platform annotations")
        subject = desc["annotations"]["vnd.docker.reference.digest"]
        require(desc["annotations"] == {"vnd.docker.reference.digest": subject,
                                       "vnd.docker.reference.type": "attestation-manifest"}
                and subject in subjects and subject not in attestations, "unexpected attestation descriptor")
        subject_arch, subject_descriptor = subjects[subject]
        manifest = decode(blob(desc))
        manifest_shape(manifest, True)
        require(manifest["artifactType"] == "application/vnd.docker.attestation.manifest.v1+json"
                and manifest["subject"] == subject_descriptor, "attestation manifest subject mismatch")
        descriptor(manifest["config"], "application/vnd.oci.empty.v1+json", "data")
        require(manifest["config"]["data"] == "e30=" and blob(manifest["config"]) == b"{}",
                "unexpected attestation config")
        require(len(manifest["layers"]) == 1, "expected one provenance statement")
        layer = manifest["layers"][0]
        descriptor(layer, "application/vnd.in-toto+json", "annotations")
        require(layer["annotations"] == {"in-toto.io/predicate-type": PREDICATE},
                "unexpected provenance annotation")
        provenance(decode(blob(layer)), subject, subject_arch, revision, origin,
                   offline_inputs=offline_inputs, offline_dockerfile=offline_dockerfile)
        attestations[subject] = True
    require(set(attestations) == {v[0] for v in images.values()}, "missing provenance")
    require(seen == {n for n in entries if n.startswith("blobs/")}, "unreferenced OCI blobs")
    if layout is not None:
        layout.update(entries=entries, outer=outer, descriptors=index["manifests"])
    print("verified image index", expected, "revision", revision)
    if output:
        _, config_digest, config_raw, layers = images[arch]
        config_name = config_digest[7:] + ".json"
        names = [f"layer-{i}.tar" for i in range(len(layers))]
        with tarfile.open(output, "x:") as tar:
            put(tar, config_name, config_raw)
            for name, data in zip(names, layers, strict=True):
                put(tar, name, data)
            put(tar, "manifest.json", json.dumps([{
                "Config": config_name, "RepoTags": ["podcairn:candidate"], "Layers": names
            }]).encode())
        print("expected loaded config", config_digest)
    return images


def materialize_layout(archive, expected, revision, source, target, *, origin):
    """Write verified OCI wrapper bytes, without applying archive ownership.

    This is not rootfs extraction: every path is the strict inspector's fixed
    OCI layout inventory, and every content-addressed blob is unchanged.
    A fresh private directory avoids Skopeo's archive unpack/chown behavior.
    """
    layout = {}
    inspect(archive, expected, revision, source, origin=origin, layout=layout)
    target.mkdir(mode=0o700)
    (target / "blobs").mkdir(mode=0o700)
    (target / "blobs/sha256").mkdir(mode=0o700)
    for name, data in layout["entries"].items():
        # inspect has already validated each name, including blob digests.
        with (target / name).open("xb") as out:
            out.write(data)
    print("Materialized verified OCI layout without archive ownership changes")


def main():
    p = argparse.ArgumentParser()
    p.add_argument("archive", type=Path)
    p.add_argument("index_digest")
    p.add_argument("revision")
    p.add_argument("--source", type=Path, default=Path("."))
    p.add_argument("--origin", required=True)
    p.add_argument("--arch", choices=["amd64", "arm64"])
    p.add_argument("--native", choices=["amd64", "arm64"], help="verify a single native producer archive, not a release candidate")
    p.add_argument("--docker-tar", type=Path)
    p.add_argument("--offline-inputs", action="store_true", help="require exact verified named-input context provenance")
    p.add_argument("--offline-dockerfile", help="temporary Dockerfile path; BuildKit records its filename")
    p.add_argument("--layout-directory", type=Path)
    a = p.parse_args()
    require(bool(a.arch) == bool(a.docker_tar), "arch and docker-tar must be paired")
    require(re.fullmatch(r"https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", a.origin),
            "expected public HTTPS origin without credentials")
    require(not a.native or not a.arch or a.native == a.arch, "native load architecture mismatch")
    require(not a.offline_inputs or a.native is not None, "offline input provenance requires native qualification")
    require(a.offline_inputs == (a.offline_dockerfile is not None),
            "offline input provenance requires its exact Dockerfile path")
    if a.layout_directory is not None:
        require(not a.native and not a.arch and not a.docker_tar, "layout materialization requires a complete candidate")
        materialize_layout(a.archive, a.index_digest, a.revision, a.source, a.layout_directory, origin=a.origin)
    else:
        inspect(a.archive, a.index_digest, a.revision, a.source, a.arch, a.docker_tar, origin=a.origin,
                native=a.native, offline_inputs=a.offline_inputs, offline_dockerfile=a.offline_dockerfile)


if __name__ == "__main__":
    main()
