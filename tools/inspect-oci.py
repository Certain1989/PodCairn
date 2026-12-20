#!/usr/bin/env python3
"""Inspect a direct OCI candidate, and optionally make a single-platform Docker load tar.

The original OCI archive and index are never changed. The load tar carries
the exact image config and uncompressed layer bytes; Docker must subsequently
report the same config digest. This is build tooling, not application runtime code.
"""
import argparse
import hashlib
import io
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
# Release consumers verify FFmpeg's own notices by content; Debian package
# notices are pinned with the detached source verifier.
NOTICE_HASHES = {
    "COPYING.LGPLv2.1": "246041b6ecf9bc32d718a62c57877c78b5eb397b6467e74ed7ae2626ab189c30",
    "COPYING.LGPLv3": "da7eabb7bafdf7d3ae5e9f223aa5bdc1eece45ac569dc21b3b037520b4464768",
    "LICENSE.md": "e6dc72d5665a1ebd6dcc841de59278dad4ca77ecc47b03f1064a55c3e9ea8bb8",
    "CREDITS": "28ecc96d495fa5ad48c76739a8f8d2c8980548d7a171585a6eb3f27a9ac8e4a2",
}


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
            f"unexpected tar metadata for {member.name}: uid={member.uid} gid={member.gid} "
            f"uname={member.uname!r} gname={member.gname!r} mode={member.mode:o} "
            f"pax={member.pax_headers!r} link={member.linkname!r} "
            f"dev={member.devmajor}:{member.devminor} mtime={member.mtime!r}")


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


def inspect_fixed(archive, expected, revision, source, entries, outer, *, origin, version,
                  arch=None, output=None, evidence=None, layout=None, load_tag=None):
    """Check direct OCI against its externally approved index and revision."""
    import runpy
    fixed = runpy.run_path(str(Path(__file__).with_name('runtime-oci.py')))
    def blob(row):
        return entries[fixed['blob_path'](row['digest'])]
    index = decode(blob(outer))
    producers, layers, assembly = {}, {}, None
    for row in index['manifests']:
        if row.get('platform') != {'architecture': 'unknown', 'os': 'unknown'}:
            continue
        manifest = decode(blob(row))
        require(len(manifest['layers']) == 1, 'invalid fixed OCI attestation extent')
        statement = decode(blob(manifest['layers'][0]))
        predicate = statement['predicate']
        candidate = predicate['assembly']
        if assembly is not None:
            require(candidate == assembly, 'mixed fixed OCI assembly identities')
        assembly = candidate
        producer = predicate['producer']
        platform = producer['architecture']
        require(platform not in producers, 'duplicate fixed native producer')
        producers[platform] = producer
        layers[platform] = predicate['layer']
    require(assembly is not None and assembly['revision'] == revision and assembly['origin'] == origin
            and assembly['version'] == version, 'fixed OCI assembly differs from approved source')
    require(set(producers) == {'amd64', 'arm64'}, 'fixed OCI platform inventory mismatch')
    with archive.open('rb') as stream:
        archive_digest = fixed['archive_identity'](stream, archive.stat().st_size)
        fixed['verify'](stream, assembly, producers, layers, expected, archive_digest)
    images = {}
    for desc in index['manifests']:
        platform = desc['platform']['architecture']
        if platform not in producers:
            continue
        manifest = decode(blob(desc))
        config = blob(manifest['config'])
        layer = layers[platform]
        files = producers[platform]['files']
        for name in ('LICENSE', 'THIRD_PARTY_NOTICES.md'):
            require(files['licenses/'+name] == digest((source/name).read_bytes()), 'fixed image license differs')
        for name, value in fixed['LAYER']['PROOF']['DEBIAN_NOTICES'].items():
            require(files['licenses/ffmpeg/debian-'+name] == 'sha256:'+value, 'fixed Debian notice differs')
        for name in set(NOTICE_HASHES) & set(fixed['LAYER']['VERIFY']['NOTICES']):
            require(files['licenses/ffmpeg/'+name] == 'sha256:'+NOTICE_HASHES[name], 'fixed decoder notice differs')
        image_config = manifest['config']['digest']
        images[platform] = (desc['digest'], image_config, config, [])
        if evidence is not None:
            evidence[platform] = {'decoder': files['podcairn-ffmpeg'],
                                  'manifest': desc['digest'], 'config': image_config}
        print(platform, 'build-root', producers[platform]['materials']['native_root'])
        print(platform, 'native-source', producers[platform]['materials']['corresponding_source'])
        print(platform, 'decoder', files['podcairn-ffmpeg'])
        print(platform, 'manifest', desc['digest'], 'config', image_config,
              'binary', files['podcairn'], 'CA', files['etc/ssl/certs/ca-certificates.crt'])
        if output and platform == arch:
            data = blob(manifest['layers'][0])
            fixed['write_load_wrapper'](io.BytesIO(data), config, layer['diff_id'], output, load_tag)
            print('expected loaded config', image_config)
    require(not output or arch in images, 'requested load architecture is absent')
    if layout is not None:
        layout.update(entries=entries, outer=outer, descriptors=index['manifests'])
    print('verified image index', expected, 'revision', revision)
    return images


def inspect(archive, expected, revision, source, arch=None, output=None, *, origin,
            evidence=None, layout=None, load_tag="podcairn:candidate"):
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", expected), "invalid index digest")
    require(re.fullmatch(r"[0-9a-f]{40}", revision), "invalid source revision")
    version = (source / "pkg/podcairn/VERSION").read_text(encoding="ascii")
    require(re.fullmatch(r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:alpha|beta|rc)\.[1-9][0-9]{0,3})?\n", version),
            "invalid application version")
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

    require(decode(entries["oci-layout"]) == {"imageLayoutVersion": "1.0.0"},
            "unsupported OCI layout")
    raw = entries["index.json"]
    index = decode(raw)
    index_shape(index)
    require(len(index["manifests"]) == 1, "expected single OCI index reference")
    outer = index["manifests"][0]
    descriptor(outer, INDEX, "annotations")
    require(outer["digest"] == expected, "layout does not point to expected index")
    require(set(outer['annotations']) == {'io.containerd.image.name', 'org.opencontainers.image.ref.name'},
            "unexpected layout annotations")
    return inspect_fixed(archive, expected, revision, source, entries, outer, origin=origin, version=version,
                         arch=arch, output=output, evidence=evidence, layout=layout, load_tag=load_tag)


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
    p.add_argument("--docker-tar", type=Path)
    p.add_argument("--load-tag", default="podcairn:candidate")
    p.add_argument("--layout-directory", type=Path)
    a = p.parse_args()
    require(a.docker_tar or a.load_tag == "podcairn:candidate", "load tag requires docker tar output")
    require(bool(a.arch) == bool(a.docker_tar), "arch and docker-tar must be paired")
    require(re.fullmatch(r"https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", a.origin),
            "expected public HTTPS origin without credentials")
    if a.layout_directory is not None:
        require(not a.arch and not a.docker_tar, "layout materialization requires a complete candidate")
        materialize_layout(a.archive, a.index_digest, a.revision, a.source, a.layout_directory, origin=a.origin)
    else:
        inspect(a.archive, a.index_digest, a.revision, a.source, a.arch, a.docker_tar,
                origin=a.origin, load_tag=a.load_tag)


if __name__ == "__main__":
    main()
