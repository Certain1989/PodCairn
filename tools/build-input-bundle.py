#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Create and verify inert, lock-bound native build-input bundles."""
import argparse
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import socket
import subprocess
import tarfile
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
VERSION = 1
BUNDLE_LIMIT = 4 * 1024 * 1024 * 1024
APK_LIMIT = 128 * 1024 * 1024
SOURCE_LIMIT = 256 * 1024 * 1024
NATIVE_SOURCE_LIMIT = 321 * 1024 * 1024
FFMPEG = {
    "ffmpeg/ffmpeg-9.1.tar.xz": "1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433",
    "ffmpeg/ffmpeg-9.1.tar.xz.asc": "8c0bf6017492434e11766c6cc841b30e4a6b31e896eaf813de0acd05757fd50e",
    "ffmpeg/ffmpeg-devel.asc": "397b3becedcd5a98769967ff1ff8501ddc89f8368b8f766e4701377d7dbaabe5",
}
PLATFORMS = {"aarch64": "linux/arm64", "x86_64": "linux/amd64"}
RECIPE_FILES = (
    "Dockerfile", ".dockerignore", "go.mod", "go.sum",
    "tools/builder-apks.lock", "tools/patch-builder.sh",
    "tools/builder-fingerprint.sh", "tools/decoder/apks.lock",
    "tools/decoder/lock.awk", "tools/decoder/provision.sh",
    "tools/decoder/fetch-apk.sh", "tools/decoder/fetch-source.sh",
    "tools/decoder/build.sh", "tools/decoder/ffmpeg.patch",
    "tools/decoder/sandbox.h", "tools/decoder/native-notices.lock",
    "tools/decoder/native-inputs.lock", "tools/decoder/native-inputs.sh",
    "tools/decoder/native-source.py", "tools/decoder/verify-artifacts.py",
    "tools/build-input-bundle.py", "tools/build-inputs.Dockerfile",
    ".github/workflows/validate.yaml", "tools/decoder/qualify-native.sh",
)
NATIVE_SOURCE = "native/native-runtime-source.tar"
ALPINE_VERSION = "v3.24"
ALPINE_MIRRORS = (
    "https://dl-cdn.alpinelinux.org/alpine/",
    "https://ftp.halifax.rwth-aachen.de/alpine/",
    "https://mirror.fel.cvut.cz/alpine/",
    "https://mirror.latigo.net/alpine/",
)
SOURCE_URLS = {
    "ffmpeg/ffmpeg-9.1.tar.xz": "https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz",
    "ffmpeg/ffmpeg-9.1.tar.xz.asc": "https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz.asc",
    "ffmpeg/ffmpeg-devel.asc": "https://ffmpeg.org/ffmpeg-devel.asc",
}
APPROVED_SOURCE_HOSTS = {urllib.parse.urlsplit(url).hostname for url in ALPINE_MIRRORS}
APPROVED_SOURCE_HOSTS.update(urllib.parse.urlsplit(url).hostname for url in SOURCE_URLS.values())
APPROVED_SOURCE_HOSTS.add("raw.githubusercontent.com")


class ApprovedRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, response, code, message, headers, new_url):
        parsed = urllib.parse.urlsplit(new_url)
        require(parsed.scheme == "https" and parsed.hostname in APPROVED_SOURCE_HOSTS
                and not parsed.username and not parsed.password,
                "unapproved build-input redirect")
        return super().redirect_request(request, response, code, message, headers, new_url)


def require(condition, message):
    if not condition:
        raise ValueError(message)


def digest_file(path, limit):
    digest = hashlib.sha256()
    size = 0
    with path.open("rb") as source:
        while block := source.read(1024 * 1024):
            size += len(block)
            require(size <= limit, f"oversize build input: {path.name}")
            digest.update(block)
    require(size > 0, f"empty build input: {path.name}")
    return size, digest.hexdigest()


def locked_inputs(root=ROOT):
    expected = {}
    authority = {}
    builder_spec = importlib.util.spec_from_file_location("podcairn_builder_pins", root / "tools/builder_pins.py")
    builder_module = importlib.util.module_from_spec(builder_spec)
    builder_spec.loader.exec_module(builder_module)
    builder_locks = builder_module.parse((root / "tools/builder-apks.lock").read_text(encoding="ascii"))
    decoder_lock = (root / "tools/decoder/apks.lock").read_text(encoding="ascii")
    decoder_rows = {}
    for arch in PLATFORMS:
        manifest = subprocess.check_output(
            ["awk", "-v", "arch=" + arch, "-f", str(root / "tools/decoder/lock.awk")],
            input=decoder_lock, text=True, timeout=30)
        require(manifest, "empty decoder APK lock manifest")
        decoder_rows[arch] = {
            fields[2]: (fields[3], fields[1]) for line in decoder_lock.splitlines()
            if (fields := line.split())[0] == arch
        }
        require(all(decoder_rows[arch].get(name) == (version, digest)
                    for name, (version, digest) in builder_locks[arch].items()),
                "builder and decoder APK lock overlay differs")
    for lock_path in ("tools/builder-apks.lock", "tools/decoder/apks.lock"):
        seen = set()
        for line in (root / lock_path).read_text(encoding="ascii").splitlines():
            fields = line.split()
            require(len(fields) == 4, "invalid APK lock row")
            arch, digest, name, version = fields
            require(arch in PLATFORMS and re.fullmatch(r"[0-9a-f]{64}", digest)
                    and re.fullmatch(r"[a-z0-9][a-z0-9_+-]*", name)
                    and re.fullmatch(r"[0-9][0-9a-z._+~-]*-r[0-9]+", version),
                    "invalid APK lock identity")
            require((arch, name) not in seen, "duplicate APK lock identity")
            seen.add((arch, name))
            previous = authority.setdefault((arch, name), (digest, version))
            require(previous == (digest, version), "builder and decoder APK lock conflict")
            path = f"apks/{arch}/{name}-{version}.apk"
            previous = expected.setdefault(path, digest)
            require(previous == digest, "builder and decoder APK lock conflict")
    for path, digest in FFMPEG.items():
        expected[path] = digest
    for line in (root / "tools/decoder/native-notices.lock").read_text(encoding="ascii").splitlines():
        fields = line.split()
        require(len(fields) == 4 and re.fullmatch(r"[0-9a-f]{64}", fields[0])
                and fields[1] in ("gcc", "musl")
                and re.fullmatch(r"[A-Z][A-Z0-9.]+", fields[2])
                and re.fullmatch(r"[0-9a-f]{40}", fields[3]),
                "invalid native notice lock row")
        _, origin, name, _ = fields
        path = f"ffmpeg/native-notices/{origin}-{name}"
        require(path not in expected, "duplicate notice path")
        expected[path] = fields[0]
    expected[NATIVE_SOURCE] = None  # Verified by the native source-bundle reader.
    require(len(expected) <= 256, "too many pinned build inputs")
    return dict(sorted(expected.items()))


def build_identity(root, revision):
    require(isinstance(revision, str) and re.fullmatch(r"[0-9a-f]{40}", revision),
            "invalid source revision")
    actual_revision = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True, timeout=30).strip()
    require(actual_revision == revision, "source revision does not match the checked-out tree")
    status = subprocess.check_output(["git", "status", "--porcelain", "--untracked-files=all"],
                                     cwd=root, text=True, timeout=30)
    require(not status, "source tree must be clean before packaging inputs")
    dockerfile = (root / "Dockerfile").read_text(encoding="utf-8")
    base = re.findall(r"^FROM --platform=\$BUILDPLATFORM (golang:[^ ]+) AS builder-base$", dockerfile, re.M)
    require(len(base) == 1, "missing or ambiguous pinned builder base")
    require("golang:1.27.5-alpine3.24@sha256:" in base[0], "unexpected Go builder toolchain")
    buildkit_sources = ((root / ".github/workflows/validate.yaml").read_text(encoding="utf-8")
                        + (root / "tools/decoder/qualify-native.sh").read_text(encoding="utf-8"))
    buildkit = set(re.findall(r"moby/buildkit:(v[0-9.]+)@(sha256:[0-9a-f]{64})", buildkit_sources))
    require(len(buildkit) == 1, "missing or ambiguous pinned BuildKit identity")
    recipes = {}
    for name in RECIPE_FILES:
        path = root / name
        require(path.is_file() and not path.is_symlink(), "missing or unsafe build recipe")
        recipes[name] = hashlib.sha256(path.read_bytes()).hexdigest()
    lock_names = ("tools/builder-apks.lock", "tools/decoder/apks.lock",
                  "tools/decoder/native-notices.lock", "tools/decoder/native-inputs.lock")
    return {
        "format": VERSION,
        "source_revision": revision,
        "platforms": PLATFORMS,
        "builder_base": base[0],
        "toolchain": {"go": "go1.27.5", "alpine": "3.24", "buildkit": list(next(iter(buildkit)))},
        "locks": {name: hashlib.sha256((root / name).read_bytes()).hexdigest() for name in lock_names},
        "recipes": recipes,
    }


def verify_native_source(path):
    spec = importlib.util.spec_from_file_location("podcairn_native_source", ROOT / "tools/decoder/native-source.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    module.check_bundle(path)


def transient_url_error(error):
    reason = error.reason
    return (isinstance(reason, (TimeoutError, socket.timeout, ConnectionResetError,
                                ConnectionRefusedError, socket.gaierror))
            or isinstance(reason, str) and reason in {
                "timed out", "Connection reset by peer", "Connection refused",
                "Network is unreachable", "Temporary failure in name resolution",
            })


def fetch_object(destination, urls, expected, limit, label, deadline,
                 allow_missing_mirrors=False, opener=None):
    """Fetch one fixed HTTPS object with bounded streaming and no partial publication."""
    opener = urllib.request.build_opener(ApprovedRedirectHandler()).open if opener is None else opener
    require(not destination.exists() and not destination.is_symlink(),
            "acquisition destination must be new")
    destination.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    for endpoint, url in enumerate(urls):
        parsed = urllib.parse.urlsplit(url)
        require(parsed.scheme == "https" and parsed.hostname and not parsed.username
                and not parsed.password and not parsed.query and not parsed.fragment
                and parsed.hostname in APPROVED_SOURCE_HOSTS,
                "unsafe build-input source URL")
        for attempt in range(2):
            require(time.monotonic() < deadline, "build-input acquisition exceeds 30 minute limit")
            fd, temporary = tempfile.mkstemp(prefix=".build-input.", dir=destination.parent)
            os.fchmod(fd, 0o600)
            digest = hashlib.sha256()
            size = 0
            try:
                try:
                    with os.fdopen(fd, "wb") as output:
                        with opener(url, timeout=60) as response:
                            final_url = urllib.parse.urlsplit(response.geturl() if hasattr(response, "geturl") else url)
                            require(final_url.scheme == "https" and final_url.hostname in APPROVED_SOURCE_HOSTS
                                    and not final_url.username and not final_url.password,
                                    "unapproved build-input redirect")
                            while block := response.read(1024 * 1024):
                                size += len(block)
                                require(size <= limit, f"oversize build input: {label}")
                                require(time.monotonic() < deadline,
                                        "build-input acquisition exceeds 30 minute limit")
                                digest.update(block)
                                output.write(block)
                    require(size > 0, f"empty build input: {label}")
                    require(digest.hexdigest() == expected,
                            f"locked build input digest mismatch: {label}")
                    try:
                        os.link(temporary, destination)
                    except FileExistsError as error:
                        raise ValueError("acquisition destination appeared during download") from error
                    print(f"Acquired {label} from {parsed.hostname} ({size} bytes)")
                    return size
                except urllib.error.HTTPError as error:
                    status = error.code
                    error.close()
                    if status == 404 and allow_missing_mirrors and endpoint + 1 < len(urls):
                        print(f"Build input {label} endpoint {parsed.hostname}: not found; trying next approved mirror")
                        break
                    if status in (408, 425, 429, 500, 502, 503, 504) and attempt == 0:
                        print(f"Build input {label} endpoint {parsed.hostname}: transient HTTP {status}; retrying once")
                        time.sleep(2)
                        continue
                    if status in (408, 425, 429, 500, 502, 503, 504) and allow_missing_mirrors and endpoint + 1 < len(urls):
                        print(f"Build input {label} endpoint {parsed.hostname}: transient retries exhausted; trying next approved mirror")
                        break
                    raise ValueError(f"build input {label} endpoint {parsed.hostname}: HTTP {status}") from None
                except (TimeoutError, socket.timeout, ConnectionResetError,
                        ConnectionRefusedError, socket.gaierror) as error:
                    if attempt == 0:
                        print(f"Build input {label} endpoint {parsed.hostname}: transient transport failure; retrying once")
                        time.sleep(2)
                        continue
                    if allow_missing_mirrors and endpoint + 1 < len(urls):
                        print(f"Build input {label} endpoint {parsed.hostname}: transient retries exhausted; trying next approved mirror")
                        break
                    raise ValueError(f"build input {label} endpoint {parsed.hostname}: transport retries exhausted") from error
                except urllib.error.URLError as error:
                    if transient_url_error(error):
                        if attempt == 0:
                            print(f"Build input {label} endpoint {parsed.hostname}: transient transport failure; retrying once")
                            time.sleep(2)
                            continue
                        if allow_missing_mirrors and endpoint + 1 < len(urls):
                            print(f"Build input {label} endpoint {parsed.hostname}: transient retries exhausted; trying next approved mirror")
                            break
                        raise ValueError(f"build input {label} endpoint {parsed.hostname}: transport retries exhausted") from error
                    raise ValueError(f"build input {label} endpoint {parsed.hostname}: transport refused") from error
            finally:
                Path(temporary).unlink(missing_ok=True)
    raise ValueError(f"no approved source endpoint for build input: {label}")


def acquire_inputs(destination, native_source, root=ROOT, opener=None):
    """Acquire the exact locked union for local qualification; never publishes it."""
    require(not destination.exists() and not destination.is_symlink(),
            "build-input staging directory must be new")
    require(destination.parent.is_dir(), "build-input staging parent must already exist")
    source = source_file(native_source.parent, native_source.name)
    expected = locked_inputs(root)
    notice_urls = {}
    for line in (root / "tools/decoder/native-notices.lock").read_text(encoding="ascii").splitlines():
        _, origin, name, commit = line.split()
        repository = "ifduyue/musl" if origin == "musl" else "gcc-mirror/gcc"
        path = f"ffmpeg/native-notices/{origin}-{name}"
        notice_urls[path] = f"https://raw.githubusercontent.com/{repository}/{commit}/{name}"
    destination.mkdir(mode=0o700)
    started = time.monotonic()
    deadline = started + 1800
    per_arch_bytes = {"x86_64": 0, "aarch64": 0}
    total_bytes = 0
    try:
        for name, digest in expected.items():
            target = destination.joinpath(*PurePosixPath(name).parts)
            if name == NATIVE_SOURCE:
                target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                fd, temporary = tempfile.mkstemp(prefix=".native-source.", dir=target.parent)
                os.fchmod(fd, 0o600)
                size = 0
                try:
                    with source.open("rb") as incoming, os.fdopen(fd, "wb") as outgoing:
                        while block := incoming.read(1024 * 1024):
                            size += len(block)
                            require(size <= NATIVE_SOURCE_LIMIT, "native source bundle exceeds size limit")
                            outgoing.write(block)
                    require(size > 0, "native source bundle is empty")
                    os.link(temporary, target)
                finally:
                    Path(temporary).unlink(missing_ok=True)
                verify_native_source(target)
            elif name.startswith("apks/"):
                _, arch, filename = name.split("/")
                relative = f"{ALPINE_VERSION}/main/{arch}/{filename}"
                urls = [mirror + relative for mirror in ALPINE_MIRRORS]
                size = fetch_object(target, urls, digest, APK_LIMIT, f"{arch}/{filename}", deadline,
                                    allow_missing_mirrors=True, opener=opener)
                per_arch_bytes[arch] += size
                require(per_arch_bytes[arch] <= 2 * 1024 * 1024 * 1024,
                        f"APK inputs for {arch} exceed 2 GiB aggregate limit")
            else:
                url = notice_urls.get(name) or SOURCE_URLS.get(name)
                require(url is not None, f"no pinned source URL for build input: {name}")
                size = fetch_object(target, [url], digest, SOURCE_LIMIT, name, deadline, opener=opener)
            total_bytes += size
            require(total_bytes <= BUNDLE_LIMIT, "build-input bundle exceeds 4 GiB")
            require(time.monotonic() < deadline, "build-input acquisition exceeds 30 minute limit")
        entry_inventory(destination, expected)
        elapsed = time.monotonic() - started
        print(f"Acquired exact build-input union: {total_bytes} bytes across {len(expected)} objects; "
              f"amd64 APKs={per_arch_bytes['x86_64']} bytes; arm64 APKs={per_arch_bytes['aarch64']} bytes; "
              f"elapsed={elapsed:.1f}s")
    except BaseException as error:
        try:
            shutil.rmtree(destination)
        except OSError as cleanup_error:
            raise cleanup_error from error
        raise
    return total_bytes


def acquire_locked_apks(destination, root=ROOT, opener=None):
    """Acquire only exact locked APKs so licensing evidence survives source outages."""
    require(not destination.exists() and not destination.is_symlink(),
            "build-input staging directory must be new")
    require(destination.parent.is_dir(), "build-input staging parent must already exist")
    expected = {name: digest for name, digest in locked_inputs(root).items()
                if name.startswith("apks/")}
    destination.mkdir(mode=0o700)
    started = time.monotonic()
    deadline = started + 1800
    per_arch_bytes = {"x86_64": 0, "aarch64": 0}
    total_bytes = 0
    try:
        for name, digest in expected.items():
            _, arch, filename = name.split("/")
            target = destination.joinpath(*PurePosixPath(name).parts)
            relative = f"{ALPINE_VERSION}/main/{arch}/{filename}"
            urls = [mirror + relative for mirror in ALPINE_MIRRORS]
            size = fetch_object(target, urls, digest, APK_LIMIT, f"{arch}/{filename}", deadline,
                                allow_missing_mirrors=True, opener=opener)
            per_arch_bytes[arch] += size
            total_bytes += size
            require(per_arch_bytes[arch] <= 2 * 1024 * 1024 * 1024,
                    f"APK inputs for {arch} exceed 2 GiB aggregate limit")
            require(total_bytes <= BUNDLE_LIMIT, "build-input APK inventory exceeds 4 GiB")
            require(time.monotonic() < deadline, "build-input acquisition exceeds 30 minute limit")
        entry_inventory(destination, expected)
        elapsed = time.monotonic() - started
        print(f"Acquired exact locked APKs: {total_bytes} bytes across {len(expected)} objects; "
              f"amd64 APKs={per_arch_bytes['x86_64']} bytes; arm64 APKs={per_arch_bytes['aarch64']} bytes; "
              f"elapsed={elapsed:.1f}s")
    except BaseException as error:
        try:
            shutil.rmtree(destination)
        except OSError as cleanup_error:
            raise cleanup_error from error
        raise
    return total_bytes


def offline_dockerfile(destination, root=ROOT):
    """Write a build recipe whose APK and native-source fetch steps are offline."""
    dockerfile = (root / "Dockerfile").read_text(encoding="utf-8")
    replacements = {
        "RUN sh /tmp/patch-builder.sh fetch": (
            "RUN --network=none --mount=type=bind,from=podcairn-inputs,target=/podcairn-build-inputs,ro "
            "PODCAIRN_BUILD_INPUTS=/podcairn-build-inputs sh /tmp/patch-builder.sh fetch"),
        "RUN sh tools/decoder/provision.sh fetch /tmp/decoder-apks": (
            "RUN --network=none --mount=type=bind,from=podcairn-inputs,target=/podcairn-build-inputs,ro "
            "PODCAIRN_BUILD_INPUTS=/podcairn-build-inputs "
            "sh tools/decoder/provision.sh fetch /tmp/decoder-apks"),
        "RUN sh tools/decoder/fetch-source.sh /tmp/decoder-source": (
            "RUN --network=none --mount=type=bind,from=podcairn-inputs,target=/podcairn-build-inputs,ro "
            "PODCAIRN_BUILD_INPUTS=/podcairn-build-inputs "
            "sh tools/decoder/fetch-source.sh /tmp/decoder-source"),
    }
    for original, replacement in replacements.items():
        require(dockerfile.count(original) == 1, "unexpected Dockerfile acquisition recipe")
        dockerfile = dockerfile.replace(original, replacement)
    require(not destination.exists() and not destination.is_symlink(),
            "offline Dockerfile destination must be new")
    destination.write_text(dockerfile, encoding="utf-8", newline="\n")


def source_file(root, name):
    path = root.joinpath(*PurePosixPath(name).parts)
    require(path.is_file() and not path.is_symlink(), f"missing or unsafe input: {name}")
    return path


def entry_inventory(root, expected):
    expected_names = set(expected)
    actual_names = set()
    allowed_directories = set()
    for name in expected_names:
        parent = PurePosixPath(name).parent
        while parent != PurePosixPath("."):
            allowed_directories.add(parent.as_posix())
            parent = parent.parent
    for path in root.rglob("*"):
        require(not path.is_symlink(), "symlinks are not allowed in build-inputs")
        relative = path.relative_to(root).as_posix()
        if path.is_file():
            actual_names.add(relative)
        else:
            require(path.is_dir() and relative in allowed_directories,
                    "special or unexpected build-input path")
    require(actual_names == expected_names, "missing or extra build-input file")
    entries = []
    total = 0
    for name, pin in expected.items():
        path = source_file(root, name)
        limit = (APK_LIMIT if name.startswith("apks/") else
                 NATIVE_SOURCE_LIMIT if name == NATIVE_SOURCE else SOURCE_LIMIT)
        size, digest = digest_file(path, limit)
        require(pin is None or digest == pin, f"locked build input digest mismatch: {name}")
        total += size
        require(total <= BUNDLE_LIMIT, "build-input bundle exceeds 4 GiB")
        entries.append({"path": name, "size": size, "sha256": digest})
    return entries


def create_bundle(input_root, destination, revision, root=ROOT):
    require(input_root.is_dir() and not input_root.is_symlink(), "input directory must be a real directory")
    require(destination.parent.is_dir() and not destination.exists() and not destination.is_symlink(),
            "bundle destination must be new in an existing directory")
    manifest = build_identity(root, revision)
    expected = locked_inputs(root)
    entries = entry_inventory(input_root, expected)
    verify_native_source(source_file(input_root, NATIVE_SOURCE))
    manifest["entries"] = entries
    encoded = (json.dumps(manifest, sort_keys=True, indent=2) + "\n").encode("utf-8")

    fd, temporary = tempfile.mkstemp(prefix=".podcairn-build-inputs.", dir=destination.parent)
    os.close(fd)
    os.chmod(temporary, 0o600)
    try:
        with tarfile.open(temporary, mode="w", format=tarfile.USTAR_FORMAT) as archive:
            add_bytes(archive, "manifest.json", encoded)
            for entry in entries:
                name = entry["path"]
                add_file(archive, "inputs/" + name, source_file(input_root, name))
        size = Path(temporary).stat().st_size
        require(size <= BUNDLE_LIMIT, "serialized build-input bundle exceeds 4 GiB")
        read_bundle(Path(temporary), expected_revision=revision, root=root)
        try:
            os.link(temporary, destination)
        except FileExistsError as error:
            raise ValueError("bundle destination appeared during creation") from error
        print(f"Created format {VERSION} build-input bundle ({size} bytes), source {revision}")
    finally:
        Path(temporary).unlink(missing_ok=True)


def add_bytes(archive, name, data):
    info = tarfile.TarInfo(name)
    info.size = len(data)
    info.mode = 0o644
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    info.mtime = 0
    archive.addfile(info, io.BytesIO(data))


def add_file(archive, name, path):
    info = tarfile.TarInfo(name)
    info.size = path.stat().st_size
    info.mode = 0o644
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    info.mtime = 0
    with path.open("rb") as source:
        archive.addfile(info, source)


def check_tar_padding(bundle, members):
    with bundle.open("rb") as source:
        for index, member in enumerate(members):
            require(member.type == tarfile.REGTYPE and member.mode == 0o644
                    and member.uid == member.gid == member.mtime == 0
                    and member.uname == member.gname == "", "noncanonical tar member metadata")
            require(member.offset_data == member.offset + 512, "noncanonical tar header")
            data_end = member.offset_data + member.size
            data_end_padded = member.offset_data + ((member.size + 511) // 512) * 512
            next_header = members[index + 1].offset if index + 1 < len(members) else data_end_padded
            require(next_header == data_end_padded, "noncanonical tar member boundary")
            source.seek(data_end)
            remaining = data_end_padded - data_end
            while remaining:
                block = source.read(min(1024 * 1024, remaining))
                require(block and not any(block), "nonzero tar member padding")
                remaining -= len(block)
        end = members[-1].offset_data + ((members[-1].size + 511) // 512) * 512
        source.seek(end)
        trailer = source.read()
        require(len(trailer) >= 1024 and not any(trailer), "invalid tar end marker or trailer")


def read_bundle(bundle, destination=None, expected_revision=None, root=ROOT):
    require(bundle.is_file() and not bundle.is_symlink() and 0 < bundle.stat().st_size <= BUNDLE_LIMIT,
            "invalid build-input bundle size")
    expected = locked_inputs(root)
    identity = build_identity(root, expected_revision) if expected_revision else None
    with tarfile.open(bundle, mode="r:") as archive:
        members = archive.getmembers()
        require(0 < len(members) <= 258 and all(m.isfile() for m in members),
                "invalid build-input member types")
        names = [m.name for m in members]
        require(names == ["manifest.json", *("inputs/" + name for name in expected)],
                "incomplete, extra or noncanonical build-input members")
        require(len(set(names)) == len(names), "duplicate build-input member")
        canonical_size = 1024 + sum(512 + ((member.size + 511) // 512) * 512 for member in members)
        canonical_size = 10240 * ((canonical_size + 10239) // 10240)
        require(bundle.stat().st_size == canonical_size, "trailing or noncanonical tar data")
        check_tar_padding(bundle, members)
        manifest_member = members[0]
        require(manifest_member.size <= 1024 * 1024, "oversize build-input manifest")
        manifest_raw = archive.extractfile(manifest_member).read(1024 * 1024 + 1)
        manifest = json.loads(manifest_raw)
        require(type(manifest) is dict, "invalid build-input manifest type")
        require(manifest_raw == (json.dumps(manifest, sort_keys=True, indent=2) + "\n").encode(),
                "noncanonical build-input manifest")
        require(set(manifest) == {"format", "source_revision", "platforms", "builder_base", "toolchain",
                                  "locks", "recipes", "entries"} and manifest["format"] == VERSION,
                "unknown build-input manifest format")
        require(type(manifest["format"]) is int, "invalid build-input format value")
        require(manifest["platforms"] == PLATFORMS, "wrong build-input platform map")
        require(identity is None or {k: v for k, v in manifest.items() if k != "entries"} == identity,
                "build-input source revision or build recipe mismatch")
        revision = manifest["source_revision"]
        current_identity = build_identity(root, revision)
        require({k: v for k, v in manifest.items() if k != "entries"} == current_identity,
                "build-input source revision or build recipe mismatch")
        require(type(manifest["entries"]) is list and len(manifest["entries"]) == len(expected),
                "build-input manifest inventory mismatch")
        temporary = None
        if destination is not None:
            require(not destination.exists() and not destination.is_symlink(),
                    "extract destination must be new")
            require(destination.parent.is_dir(), "extract parent must already exist")
            destination.mkdir(mode=0o700)
            os.chmod(destination, 0o700)
            temporary = destination
        native_validation = None
        total = 0
        try:
            native_validation = Path(tempfile.mkdtemp(prefix="podcairn-native-input.")).resolve()
            native_validation_path = native_validation / "native-runtime-source.tar"
            for member, entry, name in zip(members[1:], manifest["entries"], expected, strict=True):
                require(type(entry) is dict, "invalid build-input entry type")
                require(set(entry) == {"path", "size", "sha256"} and entry["path"] == name,
                        "noncanonical build-input entry")
                require(type(entry["size"]) is int and isinstance(entry["sha256"], str)
                        and re.fullmatch(r"[0-9a-f]{64}", entry["sha256"]),
                        "invalid build-input entry digest or size")
                require(member.name == "inputs/" + name and member.size == entry["size"],
                        "build-input size or path mismatch")
                limit = (APK_LIMIT if name.startswith("apks/") else
                         NATIVE_SOURCE_LIMIT if name == NATIVE_SOURCE else SOURCE_LIMIT)
                require(0 < member.size <= limit, "build-input member exceeds limit")
                total += member.size
                require(total <= BUNDLE_LIMIT, "expanded build-input bundle exceeds 4 GiB")
                stream = archive.extractfile(member)
                digest = hashlib.sha256()
                count = 0
                output_path = None
                if temporary is not None:
                    output_path = temporary.joinpath(*PurePosixPath(name).parts)
                    output_path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
                with (output_path.open("xb") if output_path else open(os.devnull, "wb")) as output:
                    with (native_validation_path.open("xb") if name == NATIVE_SOURCE else open(os.devnull, "wb")) as native_output:
                        while block := stream.read(1024 * 1024):
                            count += len(block)
                            require(count <= member.size and count <= limit, "oversize build-input member")
                            digest.update(block)
                            output.write(block)
                            if name == NATIVE_SOURCE:
                                native_output.write(block)
                require(count == member.size and digest.hexdigest() == entry["sha256"],
                        f"build-input member digest mismatch: {name}")
                pin = expected[name]
                require(pin is None or entry["sha256"] == pin,
                        f"locked build input digest mismatch: {name}")
                if output_path:
                    os.chmod(output_path, 0o600)
            verify_native_source(native_validation_path)
            if temporary is not None:
                temporary = None
        finally:
            if temporary is not None:
                shutil.rmtree(temporary)
            if native_validation is not None:
                shutil.rmtree(native_validation)
    print(f"Verified format {VERSION} build-input bundle for source {revision}")
    return manifest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    create = commands.add_parser("create")
    create.add_argument("input_directory", type=Path)
    create.add_argument("bundle", type=Path)
    create.add_argument("revision")
    verify = commands.add_parser("verify")
    verify.add_argument("bundle", type=Path)
    verify.add_argument("--revision")
    verify.add_argument("--extract", type=Path)
    offline = commands.add_parser("offline-dockerfile")
    offline.add_argument("destination", type=Path)
    acquire = commands.add_parser("acquire")
    acquire.add_argument("input_directory", type=Path)
    acquire.add_argument("--native-source", required=True, type=Path)
    acquire_apks = commands.add_parser("acquire-apks")
    acquire_apks.add_argument("input_directory", type=Path)
    args = parser.parse_args()
    try:
        if args.command == "create":
            create_bundle(args.input_directory, args.bundle, args.revision)
        elif args.command == "verify":
            read_bundle(args.bundle, args.extract, args.revision)
        elif args.command == "offline-dockerfile":
            offline_dockerfile(args.destination)
        elif args.command == "acquire-apks":
            acquire_locked_apks(args.input_directory)
        else:
            acquire_inputs(args.input_directory, args.native_source)
    except (OSError, ValueError, tarfile.TarError, json.JSONDecodeError) as error:
        parser.exit(1, f"Build-input bundle refused: {error}\n")


if __name__ == "__main__":
    main()
