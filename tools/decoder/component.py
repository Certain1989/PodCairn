#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Create and verify an immutable, source-bound native decoder component."""
import argparse
import hashlib
import importlib.util
import io
import json
from pathlib import Path, PurePosixPath
import re
import shutil
import stat
import subprocess
import tarfile

ROOT = Path(__file__).resolve().parents[2]
HERE = Path(__file__).resolve().parent
ARCHES = {"amd64": "x86_64", "arm64": "aarch64"}
MAX_FILE = 512 * 1024 * 1024
MAX_TOTAL = 768 * 1024 * 1024
MANIFEST = "component.json"
RECIPE_FILES = (
    ".dockerignore", "LICENSE", "tools/decoder/Dockerfile.component", "tools/patch-builder.sh", "tools/builder-apks.lock",
    "tools/builder-fingerprint.sh", "tools/decoder/build.sh", "tools/decoder/component.py",
    "tools/decoder/Dockerfile.component-image", "tools/decoder/build-component-image.sh",
    "tools/decoder/verify-component-image.sh",
    "tools/decoder/ffmpeg.patch", "tools/decoder/sandbox.h", "tools/decoder/lock.awk",
    "tools/decoder/provision.sh", "tools/decoder/fetch-apk.sh", "tools/decoder/fetch-source.sh",
    "tools/decoder/apks.lock", "tools/decoder/native-inputs.sh",
    "tools/decoder/native-inputs.lock", "tools/decoder/native-notices.lock",
)
QUALIFICATION_FILES = (
    "tools/decoder/qualification-route.py", "tools/decoder/qualify-native.sh",
    "tools/decoder/native-evidence.py", "tools/decoder/native-handoff.py",
    "tools/decoder/native-security.py", "tools/maintenance-report.py", "tools/builder_pins.py",
    "tools/decoder/native-source.py", "tools/decoder/prepare-admitted-source.py",
    "tools/decoder/fetch-component-package.sh", "tools/decoder/verify-artifacts.py",
    "tools/inspect-oci.py", "tools/decoder/component-consumer.py",
    "tools/release-sources.py", "tools/decoder/test-decoder.py",
    "tools/decoder/test-fetch-source.py", "tools/decoder/test-lock.py",
    "tools/decoder/test-native-artifacts.py", "tools/decoder/test-native-evidence.py",
    "tools/decoder/test-native-handoff.py", "tools/decoder/test-native-security.py",
    "tools/decoder/test-native-source.py", "tools/decoder/test-component.py",
    "tools/decoder/test-component-consumer.py",
)
WORKFLOW_PATH = ".github/workflows/validate.yaml"
WORKFLOW_IDENTITY_PATH = WORKFLOW_PATH + "#native-qualification-projection"
WORKFLOW_IDENTITY_TOP_LEVEL = ("on", "permissions", "defaults", "env")
WORKFLOW_IDENTITY_JOBS = ("classify", "source-security", "qualification")


class ComponentValidationError(ValueError):
    """A fixed, safe component-validation reason suitable for CI diagnostics."""


def require(ok, message):
    if not ok:
        raise ComponentValidationError(message)


def safe_validation_reason(error):
    message = str(error)
    if len(message) <= 160 and re.fullmatch(r"[A-Za-z][A-Za-z0-9 ,.():'-]*", message):
        return message
    return type(error).__name__


def canonical(value):
    return json.dumps(value, ensure_ascii=True, separators=(",", ":"), sort_keys=True).encode("ascii")


def sha(data):
    return hashlib.sha256(data).hexdigest()


def read_json(path, limit=16 * 1024 * 1024):
    raw = read_regular(path, limit)
    value = json.loads(raw)
    require(canonical(value) + b"\n" == raw, "component evidence JSON is not canonical")
    return value


def safe_path(name):
    p = PurePosixPath(name)
    require(name and not p.is_absolute() and "\\" not in name and
            all(part not in ("", ".", "..") and not part.startswith(".") for part in p.parts),
            "unsafe component path")
    return p


def read_regular(path, limit=MAX_FILE):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and 0 < info.st_size <= limit,
            "component input is missing, linked or oversized")
    data = path.read_bytes()
    require(len(data) == info.st_size, "component input changed while reading")
    return data


def files(root):
    result = {}
    for path in sorted(root.rglob("*")):
        if path.is_dir() and not path.is_symlink():
            continue
        rel = path.relative_to(root).as_posix()
        if rel == MANIFEST:
            continue
        safe_path(rel)
        data = read_regular(path)
        mode = stat.S_IMODE(path.stat().st_mode)
        expected_mode = 0o555 if rel == "podcairn-ffmpeg" else 0o444
        require(mode == expected_mode, "component file mode mismatch")
        result[rel] = {"sha256": sha(data), "size": len(data), "mode": format(mode, "04o")}
        require(sum(row["size"] for row in result.values()) <= MAX_TOTAL, "component package too large")
    return result


def load_module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def source_id(source_tar, arch, native):
    handoff = load_module("decoder_handoff", HERE / "native-handoff.py")
    require(type(native) is dict and native.get("arch") == arch, "native qualification architecture mismatch")
    package_sha256 = handoff.check_source(source_tar, native["decoder_sha256"], arch)
    return {"source_sha256": package_sha256, "decoder_sha256": native["decoder_sha256"]}


def recipe_identity():
    return {path: sha(read_regular(ROOT / path)) for path in RECIPE_FILES}


def native_workflow_projection(data):
    """Keep the native producer's actual workflow contract, excluding app-only jobs."""
    require(type(data) is bytes and data and not data.startswith(b"\xef\xbb\xbf"),
            "invalid native workflow source")
    lines = data.decode("utf-8", "strict").splitlines(keepends=True)

    def block(start, indent):
        result = []
        for offset, line in enumerate(lines[start:]):
            if offset and line.strip() and len(line) - len(line.lstrip(" ")) <= indent:
                break
            result.append(line)
        return "".join(result).encode("utf-8")

    top = {}
    for index, line in enumerate(lines):
        match = re.fullmatch(r"([A-Za-z][A-Za-z0-9_-]*):\n?", line.rstrip("\n"))
        if match and match[1] in WORKFLOW_IDENTITY_TOP_LEVEL:
            require(match[1] not in top, "duplicate native workflow top-level section")
            top[match[1]] = block(index, 0)
        if line.rstrip("\n") == "jobs:":
            jobs_start = index + 1
            break
    else:
        raise ValueError("native workflow jobs section is missing")
    jobs = {}
    index = jobs_start
    while index < len(lines):
        match = re.fullmatch(r"  ([A-Za-z][A-Za-z0-9_-]*):\n?", lines[index].rstrip("\n"))
        if not match:
            index += 1
            continue
        name = match[1]
        end = index + 1
        while end < len(lines):
            if re.fullmatch(r"  [A-Za-z][A-Za-z0-9_-]*:\n?", lines[end].rstrip("\n")):
                break
            end += 1
        if name in WORKFLOW_IDENTITY_JOBS:
            require(name not in jobs, "duplicate native workflow job")
            jobs[name] = "".join(lines[index:end]).encode("utf-8")
        index = end
    require(set(jobs) == set(WORKFLOW_IDENTITY_JOBS), "native workflow contract is incomplete")
    projection = {"top_level/" + name: hashlib.sha256(top[name]).hexdigest()
                  for name in WORKFLOW_IDENTITY_TOP_LEVEL if name in top}
    projection.update({"jobs/" + name: hashlib.sha256(jobs[name]).hexdigest()
                       for name in WORKFLOW_IDENTITY_JOBS})
    return canonical(projection)


def qualification_identity():
    files = set(QUALIFICATION_FILES)
    media = ROOT / "pkg/podcairn/testdata/media"
    require(media.is_dir() and not media.is_symlink(), "decoder qualification media fixtures are missing")
    for path in media.rglob("*"):
        require(not path.is_symlink(), "decoder qualification media fixtures contain a link")
        if path.is_file():
            files.add(path.relative_to(ROOT).as_posix())
    result = {path: sha(read_regular(ROOT / path)) for path in sorted(files)}
    result[WORKFLOW_IDENTITY_PATH] = sha(native_workflow_projection(read_regular(ROOT / WORKFLOW_PATH)))
    return result


def identity_digests(recipe=None, qualification=None):
    return {"recipe_sha256": sha(canonical(recipe_identity() if recipe is None else recipe)),
            "qualification_policy_sha256": sha(canonical(qualification_identity() if qualification is None else qualification))}


def verify_static_elf(data, arch):
    load_module("decoder_verify_artifacts", HERE / "verify-artifacts.py").static_elf(data, arch)


def verify_runtime_source(directory, native, require_fresh=True):
    evidence = load_module("decoder_native_evidence", HERE / "native-evidence.py")
    return evidence.check_source(directory, native["revision"], native["run"], native["attempt"],
                                 require_fresh=require_fresh)


def permitted_files():
    verify = load_module("decoder_verify_artifacts", HERE / "verify-artifacts.py")
    return {
        "podcairn-ffmpeg", "ffmpeg-source.tar.gz", "sbom.json",
        "qualification/native.json", "qualification/native-evidence.json",
        "corresponding-source/runtime/native-runtime-source.tar",
        "corresponding-source/runtime/native-advisories.json",
        "corresponding-source/runtime/native-source-record.json",
        *("notices/" + name for name in (*verify.NOTICES, *verify.native_notice_pins())),
    }


def verify_notices(root):
    verify = load_module("decoder_verify_artifacts", HERE / "verify-artifacts.py")
    handoff = load_module("decoder_handoff", HERE / "native-handoff.py")
    source = root / "ffmpeg-source.tar.gz"
    raw = read_regular(source, handoff.MAX_SOURCE)
    with tarfile.open(fileobj=io.BytesIO(raw), mode="r:gz") as package:
        members = {member.name: member for member in package if member.isfile()}
        archive_member = members.get("ffmpeg-9.1.tar.xz")
        require(archive_member is not None and 0 < archive_member.size <= verify.MAX_FILE,
                "component FFmpeg corresponding source is incomplete")
        archive_bytes = package.extractfile(archive_member).read(verify.MAX_FILE + 1)
    require(len(archive_bytes) == archive_member.size and
            verify.sha(archive_bytes) == verify.SOURCE["ffmpeg-9.1.tar.xz"],
            "component FFmpeg source archive mismatch")
    with tarfile.open(fileobj=io.BytesIO(archive_bytes), mode="r:xz") as upstream:
        for name in verify.NOTICES[:-1]:
            member = upstream.getmember("ffmpeg-9.1/" + name)
            require(member.isfile() and 0 < member.size <= verify.MAX_FILE,
                    "invalid component upstream notice")
            expected = upstream.extractfile(member).read(verify.MAX_FILE + 1)
            require(read_regular(root / "notices" / name, verify.MAX_FILE) == expected,
                    "component upstream notice mismatch")
    require(read_regular(root / "notices/PodCairn-MIT") == read_regular(ROOT / "LICENSE"),
            "component MIT notice mismatch")
    for name, pin in verify.native_notice_pins().items():
        require(sha(read_regular(root / "notices" / name)) == pin,
                "component native notice mismatch")


def source_revision():
    return subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()


def require_current_source(native):
    require(type(native) is dict and native.get("revision") == source_revision(),
            "native component was produced from a different source revision")


def make_manifest(root, arch, native, native_evidence, require_fresh=True, recipe=None, qualification_policy=None):
    require(arch in ARCHES, "unsupported decoder architecture")
    decoder = read_regular(root / "podcairn-ffmpeg")
    verify_static_elf(decoder, arch)
    source = source_id(root / "ffmpeg-source.tar.gz", arch, native)
    handoff = load_module("decoder_native_handoff", HERE / "native-handoff.py")
    handoff.check_receipt(native, arch, native["revision"], native["run"], native["attempt"])
    verify = load_module("decoder_verify_artifacts", HERE / "verify-artifacts.py")
    runtime_source = verify_runtime_source(root / "corresponding-source/runtime", native,
                                          require_fresh=require_fresh)
    require(type(native_evidence) is dict and
            set(native_evidence) == {"producer", "runtime_source", "platform", "sbom", "advisory_dispositions"} and
            native_evidence.get("runtime_source") == runtime_source and
            native_evidence.get("producer") == native and
            type(native_evidence.get("platform")) is dict and
            set(native_evidence["platform"]) == {"decoder", "manifest", "config"} and
            native_evidence["platform"].get("decoder") == "sha256:" + native["decoder_sha256"],
            "native qualification evidence does not bind to producer bytes")
    require(sha(decoder) == source["decoder_sha256"], "decoder differs from native receipt")
    require(native["arch"] == arch and native["decoder_sha256"] == sha(decoder)
            and native["source_sha256"] == source["source_sha256"], "native receipt mismatch")
    evidence = load_module("decoder_native_evidence", HERE / "native-evidence.py")
    require(all(type(native_evidence["platform"].get(key)) is str and
                re.fullmatch(r"sha256:[a-f0-9]{64}", native_evidence["platform"][key])
                for key in ("manifest", "config")),
            "native platform digest is malformed")
    evidence.check_platform_record(native_evidence, {
        "architecture": arch, "revision": native["revision"], "run_id": native["run"],
        "run_attempt": native["attempt"], "decoder_sha256": native["decoder_sha256"],
        "native_builder": native["builder_fingerprint"],
        "manifest": native_evidence["platform"].get("manifest"),
        "runtime_config": native_evidence["platform"].get("config"),
    }, source_package=root / "ffmpeg-source.tar.gz",
       runtime_source_dir=root / "corresponding-source/runtime", require_fresh=require_fresh)
    expected_sbom = evidence.sbom(native, runtime_source)
    require(native_evidence.get("sbom") == expected_sbom and
            read_json(root / "sbom.json") == expected_sbom,
            "SBOM semantics do not match independently recomputed native evidence")
    verify_notices(root)
    recipe = recipe_identity() if recipe is None else recipe
    require(type(recipe) is dict and recipe
            and all(type(path) is str and type(value) is str and re.fullmatch(r"[a-f0-9]{64}", value)
                    for path, value in recipe.items()),
            "invalid historical recipe identity")
    qualification_policy = qualification_identity() if qualification_policy is None else qualification_policy
    require(type(qualification_policy) is dict and qualification_policy
            and all(type(path) is str and type(value) is str and re.fullmatch(r"[a-f0-9]{64}", value)
                    for path, value in qualification_policy.items()),
            "invalid historical qualification identity")
    return {
        "schema": "org.podcairn.decoder-component",
        "schema_version": 2,
        "component": {"name": "podcairn-confined-ffmpeg", "version": "9.1", "architecture": arch},
        "source": {"archive_sha256": verify.SOURCE["ffmpeg-9.1.tar.xz"],
                   "source_package_sha256": sha(read_regular(root / "ffmpeg-source.tar.gz"))},
        "recipe": recipe,
        "qualification_policy": qualification_policy,
        "native_inputs": {"apk_lock_sha256": recipe["tools/decoder/apks.lock"],
                          "link_input_lock_sha256": recipe["tools/decoder/native-inputs.lock"],
                          "notice_lock_sha256": recipe["tools/decoder/native-notices.lock"]},
        "executable": {"path": "podcairn-ffmpeg", "size": len(decoder), "sha256": sha(decoder)},
        "qualification": {"native": "qualification/native.json",
                          "native_evidence": "qualification/native-evidence.json",
                          "revision": native["revision"], "run": native["run"], "attempt": native["attempt"],
                          "builder_fingerprint": native["builder_fingerprint"],
                          "native_oci_index": native["index"], "native_oci_archive_sha256": native["archive_sha256"],
                          "runtime_source_sha256": runtime_source["runtime_source_sha256"]},
        "notices": sorted(path.relative_to(root).as_posix() for path in (root / "notices").rglob("*") if path.is_file()),
        "files": files(root),
    }


def verify_package(root, arch, require_fresh=True):
    require(root.is_dir() and not root.is_symlink(), "component path is not a directory")
    manifest_path = root / MANIFEST
    manifest_info = manifest_path.lstat()
    require(stat.S_ISREG(manifest_info.st_mode) and manifest_info.st_nlink == 1
            and stat.S_IMODE(manifest_info.st_mode) == 0o444,
            "component manifest mode or type mismatch")
    manifest = read_json(manifest_path, 1024 * 1024)
    expected_keys = {"schema", "schema_version", "component", "source", "recipe", "qualification_policy", "native_inputs", "executable", "qualification", "notices", "files"}
    require(type(manifest) is dict and set(manifest) == expected_keys, "unknown component manifest fields")
    require(manifest["schema"] == "org.podcairn.decoder-component"
            and type(manifest["schema_version"]) is int and manifest["schema_version"] == 2,
            "unsupported decoder component schema")
    require(manifest["component"] == {"name": "podcairn-confined-ffmpeg", "version": "9.1", "architecture": arch},
            "decoder component identity or architecture mismatch")
    require(type(manifest["files"]) is dict and set(manifest["files"]) == permitted_files(),
            "component file inventory is not the permitted inventory")
    require(type(manifest["notices"]) is list and manifest["notices"] and
            manifest["notices"] == sorted(set(manifest["notices"])) and
            all(type(name) is str and name.startswith("notices/") for name in manifest["notices"]),
            "component notices are incomplete or unsafe")
    actual = files(root)
    require(actual == manifest["files"], "component has missing, extra or changed files")
    expected_dirs = {"notices", "qualification", "corresponding-source",
                     "corresponding-source/runtime"}
    actual_dirs = set()
    for path in root.rglob("*"):
        if path.is_dir():
            require(not path.is_symlink(), "component contains a linked directory")
            actual_dirs.add(path.relative_to(root).as_posix())
    require(actual_dirs == expected_dirs, "component has missing or extra directories")
    native = read_json(root / "qualification/native.json", 4096)
    evidence = read_json(root / "qualification/native-evidence.json")
    expected = make_manifest(root, arch, native, evidence, require_fresh=require_fresh,
                             recipe=None if require_fresh else manifest["recipe"],
                             qualification_policy=None if require_fresh else manifest["qualification_policy"])
    require(canonical(manifest) == canonical(expected),
            "component manifest does not match verified source and evidence")
    return manifest


def create(args):
    require(args.output.is_absolute() and not args.output.exists() and not args.output.is_symlink(),
            "component output must be a new absolute directory")
    require(args.arch in ARCHES, "unsupported decoder architecture")
    native_dir = args.native_dir
    producer_dir = args.native_producer or native_dir
    native = read_json(native_dir / "native.json", 4096)
    producer = read_json(producer_dir / "native.json", 4096)
    require(producer == native, "component input receipt differs from native producer")
    evidence = read_json(args.native_evidence)
    require_current_source(native)
    require(native["arch"] == args.arch, "native producer architecture mismatch")
    native_evidence = load_module("decoder_native_evidence", HERE / "native-evidence.py")
    origin = subprocess.check_output(
        ["git", "remote", "get-url", "origin"], cwd=ROOT, text=True
    ).strip().removesuffix(".git")
    inspected = native_evidence.platform_identity(
        producer_dir, evidence["runtime_source"], args.arch, native["revision"], native["run"],
        native["attempt"], origin, source_dir=args.runtime_source)
    require(inspected == evidence,
            "native evidence does not match the independently inspected producer OCI")
    args.output.mkdir(mode=0o755, parents=False)
    try:
        shutil.copyfile(native_dir / "podcairn-ffmpeg", args.output / "podcairn-ffmpeg")
        (args.output / "podcairn-ffmpeg").chmod(0o555)
        shutil.copyfile(native_dir / "ffmpeg-source.tar.gz", args.output / "ffmpeg-source.tar.gz")
        (args.output / "qualification").mkdir()
        (args.output / "corresponding-source/runtime").mkdir(parents=True)
        expected_source_files = {"native-runtime-source.tar", "native-advisories.json", "native-source-record.json"}
        require({path.name for path in args.runtime_source.iterdir()} == expected_source_files,
                "unexpected native source evidence inventory")
        for path in args.runtime_source.iterdir():
            shutil.copyfile(path, args.output / "corresponding-source/runtime" / path.name)
        shutil.copyfile(native_dir / "native.json", args.output / "qualification/native.json")
        shutil.copyfile(args.native_evidence, args.output / "qualification/native-evidence.json")
        (args.output / "sbom.json").write_bytes(canonical(evidence["sbom"]) + b"\n")
        shutil.copytree(native_dir / "notices", args.output / "notices", symlinks=False)
        for path in args.output.rglob("*"):
            if path.is_file():
                path.chmod(0o555 if path.name == "podcairn-ffmpeg" else 0o444)
            elif path.is_dir():
                path.chmod(0o755)
        manifest = make_manifest(args.output, args.arch, native, evidence)
        (args.output / MANIFEST).write_bytes(canonical(manifest) + b"\n")
        (args.output / MANIFEST).chmod(0o444)
        verify_package(args.output, args.arch)
    except BaseException:
        shutil.rmtree(args.output)
        raise
    payload_bytes = sum(item["size"] for item in manifest["files"].values())
    print(f"Verified {args.arch} decoder component manifest-sha256:{sha((args.output / MANIFEST).read_bytes())} payload-bytes={payload_bytes}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    create_parser = sub.add_parser("create")
    create_parser.add_argument("native_dir", type=Path)
    create_parser.add_argument("native_evidence", type=Path)
    create_parser.add_argument("runtime_source", type=Path)
    create_parser.add_argument("output", type=Path)
    create_parser.add_argument("--arch", choices=ARCHES, required=True)
    create_parser.add_argument("--native-producer", type=Path)
    verify_parser = sub.add_parser("verify")
    verify_parser.add_argument("directory", type=Path)
    verify_parser.add_argument("--arch", choices=ARCHES, required=True)
    consume_parser = sub.add_parser("verify-consumed")
    consume_parser.add_argument("directory", type=Path)
    consume_parser.add_argument("--arch", choices=ARCHES, required=True)
    args = parser.parse_args()
    if args.command == "create":
        create(args)
    elif args.command == "verify-consumed":
        result = verify_package(args.directory, args.arch, require_fresh=False)
        print(f"Verified consumed {args.arch} decoder component executable sha256:{result['executable']['sha256']}")
    else:
        result = verify_package(args.directory, args.arch)
        payload_bytes = sum(item["size"] for item in result["files"].values())
        print(f"Verified {args.arch} decoder component executable sha256:{result['executable']['sha256']} payload-bytes={payload_bytes}")


if __name__ == "__main__":
    try:
        main()
    except ValueError as error:
        raise SystemExit(f"decoder component validation failed: {safe_validation_reason(error)}") from None
    except (OSError, KeyError, TypeError, tarfile.TarError, subprocess.SubprocessError) as error:
        raise SystemExit(f"decoder component verification failed ({type(error).__name__})") from None
