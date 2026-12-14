#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Resolve admitted decoder component pins and stage verified local packages."""
import argparse
import gzip
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import shutil
import tarfile

HERE = Path(__file__).resolve().parent
DEFAULT_LOCK = HERE / "components.lock.json"
ARCHES = {"amd64", "arm64"}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def canonical(value):
    return json.dumps(value, ensure_ascii=True, separators=(",", ":"), sort_keys=True).encode("ascii")


def read_lock(path):
    raw = path.read_bytes()
    value = json.loads(raw)
    require(canonical(value) + b"\n" == raw, "component pin lock is not canonical")
    require(type(value) is dict and set(value) == {"schema", "schema_version", "repository", "components"}
            and value["schema"] == "org.podcairn.decoder-component-pins"
            and type(value["schema_version"]) is int and value["schema_version"] in (1, 2),
            "unknown component pin lock schema or fields")
    require(type(value["components"]) is dict and set(value["components"]) == ARCHES,
            "component pins must list exactly amd64 and arm64")
    if value["schema_version"] == 1:
        require(value["repository"] is None and value["components"] == {"amd64": None, "arm64": None},
                "legacy component pin lock cannot admit unbound component identities")
    else:
        require(all(type(pin) is dict and set(pin) == {"digest", "manifest_sha256", "recipe_sha256",
                                                        "qualification_policy_sha256"}
                    for pin in value["components"].values()),
                "component pins must bind recipe and qualification policy identities")
    repository = value["repository"]
    require(type(repository) is str and re.fullmatch(r"ghcr\.io/[a-z0-9._/-]+", repository)
            and ".." not in repository and "//" not in repository and not repository.endswith("/"),
            "component repository is not owner-admitted")
    return value


def pin_for(lock_path, arch):
    require(arch in ARCHES, "unsupported decoder architecture")
    lock = read_lock(lock_path)
    pin = lock["components"][arch]
    require(type(pin) is dict and set(pin) == {"digest", "manifest_sha256", "recipe_sha256",
                                               "qualification_policy_sha256"},
            "decoder component digest has not been admitted for " + arch)
    require(type(pin["digest"]) is str and re.fullmatch(r"sha256:[a-f0-9]{64}", pin["digest"])
            and pin["digest"] != "sha256:" + "0" * 64,
            "component image digest must be an admitted immutable sha256 digest")
    require(type(pin["manifest_sha256"]) is str and re.fullmatch(r"[a-f0-9]{64}", pin["manifest_sha256"])
            and pin["manifest_sha256"] != "0" * 64,
            "component manifest digest is not admitted")
    require(all(type(pin[name]) is str and re.fullmatch(r"[a-f0-9]{64}", pin[name]) and pin[name] != "0" * 64
                for name in ("recipe_sha256", "qualification_policy_sha256")),
            "component recipe or qualification policy identity is invalid")
    return {"arch": arch, "image": lock["repository"] + "@" + pin["digest"], **pin}


def load_component_module():
    spec = importlib.util.spec_from_file_location("podcairn_component", HERE / "component.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def stage(package, arch, manifest_sha256, output, lock_path=DEFAULT_LOCK, *, require_admitted=True):
    component = load_component_module()
    manifest = component.verify_package(package, arch, require_fresh=False)
    manifest_bytes = (package / "component.json").read_bytes()
    require(hashlib.sha256(manifest_bytes).hexdigest() == manifest_sha256,
            "component manifest does not match the admitted pin")
    if require_admitted:
        pin = pin_for(lock_path, arch)
        require(manifest_sha256 == pin["manifest_sha256"],
                "component manifest does not match the admitted pin")
        require(component.identity_digests(manifest["recipe"], manifest["qualification_policy"]) ==
                {name: pin[name] for name in ("recipe_sha256", "qualification_policy_sha256")},
                "component recipe or qualification policy differs from its admitted pin")
    require(not output.exists() and not output.is_symlink(), "component stage output already exists")
    output.mkdir(mode=0o755, parents=False)
    try:
        binary = package / "podcairn-ffmpeg"
        shutil.copyfile(binary, output / binary.name)
        (output / binary.name).chmod(0o555)
        shutil.copyfile(package / "component.json", output / "component.json")
        (output / "component.json").chmod(0o444)
        shutil.copytree(package / "notices", output / "notices", symlinks=False)
        for path in (output / "notices").rglob("*"):
            if path.is_file():
                path.chmod(0o444)
        require(manifest["component"]["architecture"] == arch, "staged component architecture mismatch")
    except BaseException:
        shutil.rmtree(output)
        raise
    print("Staged verified " + arch + " decoder component " + manifest_sha256)


def image_layer(image_tar, arch, image_id, output):
    """Recover the one scratch-image layer from a Docker image-save archive.

    Container export also contains daemon-created initialization files, not
    just image bytes. Save reads the stored image without those additions.
    Verify both the stored blob and its uncompressed config diff ID before
    passing the complete layer to the ordinary strict package validator.
    """
    component = load_component_module()
    limit = component.MAX_TOTAL * 2
    require(re.fullmatch(r"sha256:[a-f0-9]{64}", image_id), "invalid saved component image ID")
    require(image_tar.is_file() and not image_tar.is_symlink()
            and image_tar.stat().st_size <= limit + 16 * 1024 * 1024,
            "component image archive is missing or oversized")
    require(not output.exists() and not output.is_symlink(), "component layer output already exists")

    def unique(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, "duplicate saved image JSON key")
            result[key] = value
        return result

    def read_json_member(archive, member):
        require(member.size <= 1024 * 1024, "saved image metadata too large")
        data = archive.extractfile(member).read()
        require(len(data) == member.size, "saved image metadata size mismatch")
        return data, json.loads(data, object_pairs_hook=unique)

    with tarfile.open(image_tar, mode="r:") as archive:
        members = {}
        for member in archive:
            name = member.name
            if name.startswith("./"):
                name = name[2:]
            if member.isdir() and name in ("", ".", "blobs", "blobs/sha256"):
                continue
            require(member.isfile() and not member.linkname and not getattr(member, "sparse", None)
                    and name not in members and 0 <= member.size <= limit
                    and (name in ("manifest.json", "index.json", "oci-layout", "repositories")
                         or re.fullmatch(r"blobs/sha256/[a-f0-9]{64}", name)),
                    "unexpected or duplicate saved image archive member")
            members[name] = member
            require(len(members) <= 64, "too many saved image archive members")
        require("manifest.json" in members, "saved image manifest is missing")
        _, manifest = read_json_member(archive, members["manifest.json"])
        require(type(manifest) is list and len(manifest) == 1 and type(manifest[0]) is dict,
                "expected one saved component image")
        entry = manifest[0]
        config_path = "blobs/sha256/" + image_id[7:]
        layers = entry.get("Layers")
        require(entry.get("Config") == config_path and config_path in members
                and type(layers) is list and len(layers) == 1 and type(layers[0]) is str
                and re.fullmatch(r"blobs/sha256/[a-f0-9]{64}", layers[0])
                and layers[0] in members and layers[0] != config_path,
                "saved component image must have its exact config and one layer")
        config_bytes, config = read_json_member(archive, members[config_path])
        require("sha256:" + hashlib.sha256(config_bytes).hexdigest() == image_id,
                "saved component image config digest mismatch")
        require(type(config) is dict and config.get("os") == "linux"
                and config.get("architecture") == arch, "saved component image platform mismatch")
        rootfs = config.get("rootfs")
        require(type(rootfs) is dict and rootfs.get("type") == "layers"
                and type(rootfs.get("diff_ids")) is list and len(rootfs["diff_ids"]) == 1
                and isinstance(rootfs["diff_ids"][0], str)
                and re.fullmatch(r"sha256:[a-f0-9]{64}", rootfs["diff_ids"][0]),
                "saved component image diff ID is missing or invalid")
        member = members[layers[0]]
        with archive.extractfile(member) as source:
            digest = hashlib.file_digest(source, "sha256").hexdigest()
            require(digest == layers[0].rsplit("/", 1)[1], "saved component layer blob digest mismatch")
            source.seek(0)
            compressed = source.read(2) == b"\x1f\x8b"
            source.seek(0)
            reader = gzip.GzipFile(fileobj=source) if compressed else source
            digest = hashlib.sha256()
            total = 0
            # Only a successfully opened new output belongs to this invocation.
            with output.open("xb") as target:
                try:
                    while chunk := reader.read(1024 * 1024):
                        total += len(chunk)
                        require(total <= limit, "saved component layer expands beyond limit")
                        digest.update(chunk)
                        target.write(chunk)
                    require(total > 0 and "sha256:" + digest.hexdigest() == rootfs["diff_ids"][0],
                            "saved component layer diff ID mismatch")
                except BaseException:
                    output.unlink()
                    raise
                finally:
                    if compressed:
                        reader.close()


def unpack_and_stage(rootfs_tar, arch, manifest_sha256, output, package_output=None, lock_path=DEFAULT_LOCK,
                     *, require_admitted=True):
    component = load_component_module()
    require(rootfs_tar.is_file() and not rootfs_tar.is_symlink()
            and rootfs_tar.stat().st_size <= component.MAX_TOTAL * 2,
            "component image rootfs archive is missing or oversized")
    package = output.parent / (output.name + ".verified-package")
    require(not package.exists() and not package.is_symlink(), "temporary package path already exists")
    if package_output is not None:
        require(not package_output.exists() and not package_output.is_symlink(),
                "verified component package output already exists")
    package.mkdir(mode=0o700)
    total = 0
    seen = set()
    try:
        with tarfile.open(rootfs_tar, mode="r:") as archive:
            for member in archive:
                name = member.name
                if name == "." and member.isdir():
                    require(member.mode & ~0o777 == 0, "special component directory mode")
                    continue
                if name.startswith("./"):
                    name = name[2:]
                # PurePosixPath normalizes repeated separators and dot segments.
                # Reject those spellings before normalization so distinct tar
                # names cannot alias the same staged path.
                parts = name.split("/")
                if member.isdir() and parts[-1] == "":
                    parts.pop()
                require(parts and all(part not in ("", ".", "..") for part in parts),
                        "non-canonical component image path")
                safe = component.safe_path("/".join(parts))
                name = safe.as_posix()
                require(name not in seen and set(member.pax_headers) <= {"mtime"}
                        and not member.linkname and not getattr(member, "sparse", None),
                        "duplicate, linked or sparse component image member")
                seen.add(name)
                target = package.joinpath(*safe.parts)
                if member.isdir():
                    require(member.mode & ~0o777 == 0, "special component directory mode")
                    target.mkdir(mode=0o755, parents=True, exist_ok=True)
                    target.chmod(0o755)
                    continue
                require(member.isfile() and member.size > 0 and member.size <= component.MAX_FILE,
                        "unsupported or oversized component image member")
                require(member.mode & ~0o777 == 0, "special component file mode")
                total += member.size
                require(total <= component.MAX_TOTAL, "component image expands beyond limit")
                target.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
                source = archive.extractfile(member)
                require(source is not None, "component image member cannot be read")
                data = source.read(member.size + 1)
                require(len(data) == member.size, "component image member size mismatch")
                with target.open("xb") as output_file:
                    output_file.write(data)
                target.chmod(member.mode)
        stage(package, arch, manifest_sha256, output, lock_path=lock_path,
              require_admitted=require_admitted)
        if package_output is not None:
            shutil.copytree(package, package_output, symlinks=False)
    finally:
        shutil.rmtree(package, ignore_errors=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="command", required=True)
    resolve = subs.add_parser("resolve")
    resolve.add_argument("--lock", type=Path, default=DEFAULT_LOCK)
    resolve.add_argument("--arch", choices=sorted(ARCHES), required=True)
    local = subs.add_parser("stage")
    local.add_argument("package", type=Path)
    local.add_argument("output", type=Path)
    local.add_argument("--arch", choices=sorted(ARCHES), required=True)
    local.add_argument("--manifest-sha256", required=True)
    local.add_argument("--lock", type=Path, default=DEFAULT_LOCK)
    saved = subs.add_parser("extract-image-layer")
    saved.add_argument("image_tar", type=Path)
    saved.add_argument("output", type=Path)
    saved.add_argument("--arch", choices=sorted(ARCHES), required=True)
    saved.add_argument("--image-id", required=True)
    image = subs.add_parser("stage-rootfs")
    image.add_argument("rootfs_tar", type=Path)
    image.add_argument("output", type=Path)
    image.add_argument("--arch", choices=sorted(ARCHES), required=True)
    image.add_argument("--manifest-sha256", required=True)
    image.add_argument("--package-output", type=Path)
    image.add_argument("--lock", type=Path, default=DEFAULT_LOCK)
    local_image = subs.add_parser("verify-rootfs")
    local_image.add_argument("rootfs_tar", type=Path)
    local_image.add_argument("output", type=Path)
    local_image.add_argument("--arch", choices=sorted(ARCHES), required=True)
    local_image.add_argument("--manifest-sha256", required=True)
    local_image.add_argument("--package-output", type=Path)
    args = parser.parse_args()
    try:
        if args.command == "resolve":
            print(canonical(pin_for(args.lock, args.arch)).decode("ascii"))
        elif args.command == "extract-image-layer":
            image_layer(args.image_tar, args.arch, args.image_id, args.output)
        elif args.command == "stage":
            require(re.fullmatch(r"[a-f0-9]{64}", args.manifest_sha256) is not None,
                    "invalid component manifest digest")
            stage(args.package, args.arch, args.manifest_sha256, args.output, args.lock)
        elif args.command == "stage-rootfs":
            require(re.fullmatch(r"[a-f0-9]{64}", args.manifest_sha256) is not None,
                    "invalid component manifest digest")
            unpack_and_stage(args.rootfs_tar, args.arch, args.manifest_sha256, args.output,
                             package_output=args.package_output, lock_path=args.lock)
        else:
            require(re.fullmatch(r"[a-f0-9]{64}", args.manifest_sha256) is not None,
                    "invalid component manifest digest")
            unpack_and_stage(args.rootfs_tar, args.arch, args.manifest_sha256, args.output,
                             package_output=args.package_output, require_admitted=False)
    except (OSError, ValueError, EOFError, tarfile.TarError) as error:
        raise SystemExit("decoder component consumer failed: " + str(error)) from None


if __name__ == "__main__":
    main()
