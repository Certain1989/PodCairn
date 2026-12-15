#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Collect exact Alpine native runtime source recipes and notices without executing them."""
import argparse
import errno
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import shutil
import socket
import tarfile
import tempfile
import time
import urllib.request
import urllib.error
from urllib.parse import urlsplit

# Origins and revisions from the locked, signed native APKs. Hash the recipe
# itself before trusting its sha512sums, not the current aports branch.
COMPONENTS = {
    "musl": {
        "version": "1.2.6-r3", "commit": "8f79d39391b46d6dbf1800fb68b8212a21d5ee2e",
        "recipe_sha256": "22c5adb3f3b68ab84e5ff7d20df68447063d1ecb5c7b39afd5a04a1dfd444a35",
        "archive": "musl-1.2.6.tar.gz", "urls": (
            "https://musl.libc.org/releases/musl-1.2.6.tar.gz",
            "https://distfiles.alpinelinux.org/distfiles/v3.24/musl-1.2.6.tar.gz",
        ),
        "root": "musl-1.2.6", "notices": ("COPYRIGHT",), "entries": 12,
    },
    "gcc": {
        "version": "15.2.0-r5", "commit": "423a8ad043d07f2c7546c8ec3e2b0384cda360ae",
        "recipe_sha256": "71d831dbef88c2b0ff7b36b7422e878a07751419583a44b06cda2e561cdb82d4",
        "archive": "gcc-15.2.0.tar.xz", "urls": (
            "https://gcc.gnu.org/pub/gcc/releases/gcc-15.2.0/gcc-15.2.0.tar.xz",
        ),
        "root": "gcc-15.2.0", "notices": ("COPYING", "COPYING3", "COPYING.LIB", "COPYING3.LIB", "COPYING.RUNTIME"),
        "entries": 45,
    },
}
RECIPE_LIMIT = 128 * 1024
PATCH_LIMIT = 4 * 1024 * 1024
ARCHIVE_LIMIT = 256 * 1024 * 1024
NOTICE_LIMIT = 128 * 1024
TOTAL_LIMIT = 320 * 1024 * 1024
LOCK = Path(__file__).with_name("apks.lock")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def fetch(url, dest, algorithm, expected, limit):
    # Fixed public URLs only; no tokens, shell, local paths or publisher input.
    require(urlsplit(url).scheme == "https", "non-HTTPS source")
    digest = hashlib.new(algorithm)
    size = 0
    request = urllib.request.Request(url, headers={"User-Agent": "PodCairn-source-collector/1"})
    with urllib.request.urlopen(request, timeout=60) as response:
        require(urlsplit(response.geturl()).scheme == "https", "non-HTTPS source redirect")
        with dest.open("xb") as output:
            while block := response.read(256 * 1024):
                size += len(block)
                require(size <= limit, "source download exceeds limit")
                digest.update(block)
                output.write(block)
    require(size > 0 and digest.hexdigest() == expected, "source hash mismatch")
    return size


def failure_kind(error):
    # Never print a network error body, redirect URL, local path or server text.
    if isinstance(error, urllib.error.HTTPError):
        return f"HTTP {error.code}" if 100 <= error.code <= 599 else "HTTP failure"
    if isinstance(error, urllib.error.URLError):
        reason = error.reason
        if isinstance(reason, OSError):
            return f"network failure ({type(reason).__name__} errno={reason.errno})"
        if isinstance(reason, BaseException):
            return f"network failure ({type(reason).__name__})"
        return "network failure (unclassified reason)"
    if isinstance(error, TimeoutError):
        return "timeout"
    if isinstance(error, OSError):
        return "I/O failure"
    if isinstance(error, ValueError):
        return "content or checksum refused"
    return "source retrieval failed"


def transient_failure(error):
    if isinstance(error, urllib.error.HTTPError):
        return error.code in {408, 425, 429, 500, 502, 503, 504}
    reason = error.reason if isinstance(error, urllib.error.URLError) else error
    if isinstance(reason, OSError) and reason.errno in {
        errno.ECONNABORTED, errno.ECONNREFUSED, errno.ECONNRESET, errno.EHOSTUNREACH,
        errno.ENETUNREACH, errno.ETIMEDOUT,
    }:
        return True
    return (isinstance(reason, (TimeoutError, socket.timeout, ConnectionResetError,
                                ConnectionRefusedError, socket.gaierror))
            or isinstance(reason, str) and reason in {
                "timed out", "Connection reset by peer", "Connection refused",
                "Network is unreachable", "Temporary failure in name resolution",
            })


def retrieve(urls, dest, algorithm, expected, limit, download):
    # Each endpoint is pinned to the same immutable bytes; a failed fetch
    # cannot authorize different source or bypass the checksum.
    require(not dest.exists() and not dest.is_symlink(), "source file already exists")
    for number, url in enumerate(urls, 1):
        for attempt in range(2):
            try:
                return download(url, dest, algorithm, expected, limit)
            except (OSError, ValueError) as error:
                dest.unlink(missing_ok=True)
                if transient_failure(error) and attempt == 0:
                    print(f"Source {dest.parent.name}/{dest.name}, endpoint {number}: transient failure; "
                          f"retrying once ({failure_kind(error)})", flush=True)
                    time.sleep(2)
                    continue
                print(f"Source {dest.parent.name}/{dest.name}, endpoint {number}: {failure_kind(error)}", flush=True)
                break
    raise ValueError("all pinned source endpoints failed")


def manifest(recipe, component):
    require(hashlib.sha256(recipe).hexdigest() == component["recipe_sha256"], "recipe hash mismatch")
    text = recipe.decode("utf-8")
    matches = re.findall(r'^sha512sums="\n([\s\S]*?)\n"$', text, re.M)
    require(len(matches) == 1, "unexpected recipe checksum manifest")
    result = {}
    for line in matches[0].splitlines():
        match = re.fullmatch(r"([0-9a-f]{128})[ \t]+([A-Za-z0-9_][A-Za-z0-9._+-]{0,159})", line)
        require(match is not None, "invalid recipe checksum entry")
        digest, name = match.groups()
        require(name not in result and name != "APKBUILD", "duplicate or reserved recipe filename")
        result[name] = digest
    require(len(result) == component["entries"] and component["archive"] in result,
            "incomplete recipe checksum manifest")
    return result


def notices(archive_path, destination, component):
    # Do not extract an entire upstream tar or follow any archive links.
    wanted = {component["root"] + "/" + name: name for name in component["notices"]}
    found = set()
    destination.mkdir()
    with tarfile.open(archive_path, mode="r|*") as archive:
        for member in archive:
            if member.name not in wanted:
                continue
            name = wanted[member.name]
            require(name not in found and member.isfile() and 0 < member.size <= NOTICE_LIMIT,
                    "invalid upstream notice")
            value = archive.extractfile(member).read(NOTICE_LIMIT + 1)
            require(len(value) == member.size, "truncated upstream notice")
            (destination / name).write_bytes(value)
            found.add(name)
            if found == set(component["notices"]):
                break
    require(found == set(component["notices"]), "missing upstream notice")


def check_lock(path=LOCK):
    packages = {}
    for line in path.read_text().splitlines():
        arch, digest, name, version = line.split()
        require((arch, name) not in packages, "duplicate locked native package")
        packages[arch, name] = version
    for arch in ("x86_64", "aarch64"):
        for origin, names in (("musl", ("musl", "musl-dev")), ("gcc", ("gcc", "libgcc-static"))):
            for name in names:
                require(packages.get((arch, name)) == COMPONENTS[origin]["version"],
                        "native source recipe version differs from package lock")


def collect(destination, download=fetch, components=COMPONENTS):
    require(not destination.exists() and not destination.is_symlink() and destination.parent.is_dir(),
            "source destination must be new")
    staging = Path(tempfile.mkdtemp(prefix="native-source-", dir=destination.parent))
    receipt = {}
    total = 0
    try:
        for name, component in components.items():
            print(f"Collecting pinned {name} {component['version']}", flush=True)
            directory = staging / name
            directory.mkdir()
            suffix = f"{component['commit']}/main/{name}/"
            bases = ("https://raw.githubusercontent.com/alpinelinux/aports/" + suffix,
                     "https://gitlab.alpinelinux.org/alpine/aports/-/raw/" + suffix)
            total += retrieve(tuple(base + "APKBUILD" for base in bases), directory / "APKBUILD",
                              "sha256", component["recipe_sha256"], RECIPE_LIMIT, download)
            checksums = manifest((directory / "APKBUILD").read_bytes(), component)
            for filename, digest in checksums.items():
                print(f"Checking {name}/{filename}", flush=True)
                upstream = filename == component["archive"]
                urls = component["urls"] if upstream else tuple(base + filename for base in bases)
                total += retrieve(urls, directory / filename, "sha512", digest,
                                  ARCHIVE_LIMIT if upstream else PATCH_LIMIT, download)
                require(total <= TOTAL_LIMIT, "combined source size exceeds limit")
            notices(directory / component["archive"], directory / "notices", component)
            receipt[name] = {"version": component["version"], "aports_commit": component["commit"],
                             "recipe_sha256": component["recipe_sha256"], "source_sha512": checksums,
                             "notice_sha256": {notice: hashlib.sha256((directory / "notices" / notice).read_bytes()).hexdigest()
                                               for notice in component["notices"]}}
        inventory = (json.dumps(receipt, sort_keys=True, indent=2) + "\n").encode()
        (staging / "source-inventory.json").write_bytes(inventory)
        staging.rename(destination)
        print("Native source inventory sha256=" + hashlib.sha256(inventory).hexdigest())
    finally:
        if staging.exists():
            shutil.rmtree(staging)
    print("Verified native source recipes, upstream archives, downstream source files and selected licence notices")


def verify_notice_material(destination, pins=None):
    if pins is None:
        spec = importlib.util.spec_from_file_location("decoder_verify", Path(__file__).with_name("verify-artifacts.py"))
        verifier = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(verifier)
        pins = verifier.native_notice_pins()
    expected = {origin + "-" + name for origin, component in COMPONENTS.items() for name in component["notices"]}
    require(set(pins) == expected, "native notice source inventory differs from image pins")
    for key, digest in pins.items():
        origin, name = key.split("-", 1)
        value = (destination / origin / "notices" / name).read_bytes()
        require(0 < len(value) <= NOTICE_LIMIT and hashlib.sha256(value).hexdigest() == digest,
                "native source notice differs from image pin")
    print("Image native notice pins match exact upstream source archives")

def material_inventory(read, components, pins):
    """Derive the exact file inventory from verified recipe bytes, never archive names."""
    expected = {}
    inventory = {}
    for origin, component in components.items():
        recipe = origin + '/APKBUILD'
        expected[recipe] = ('sha256', component['recipe_sha256'], RECIPE_LIMIT)
        checksums = manifest(read(recipe, RECIPE_LIMIT), component)
        for name, digest in checksums.items():
            expected[origin + '/' + name] = ('sha512', digest,
                ARCHIVE_LIMIT if name == component['archive'] else PATCH_LIMIT)
        notice_hashes = {name: pins[origin + '-' + name] for name in component['notices']}
        for name, digest in notice_hashes.items():
            expected[origin + '/notices/' + name] = ('sha256', digest, NOTICE_LIMIT)
        inventory[origin] = {'version': component['version'], 'aports_commit': component['commit'],
            'recipe_sha256': component['recipe_sha256'], 'source_sha512': checksums,
            'notice_sha256': notice_hashes}
    data = (json.dumps(inventory, sort_keys=True, indent=2) + '\n').encode()
    expected['source-inventory.json'] = ('sha256', hashlib.sha256(data).hexdigest(), RECIPE_LIMIT)
    return expected


def notice_pins():
    spec = importlib.util.spec_from_file_location('decoder_verify', Path(__file__).with_name('verify-artifacts.py'))
    verifier = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(verifier)
    return verifier.native_notice_pins()


def check_stream(stream, size, algorithm, expected, limit):
    require(0 < size <= limit, 'invalid native source member size')
    digest = hashlib.new(algorithm)
    count = 0
    while block := stream.read(256 * 1024):
        count += len(block)
        require(count <= size, 'oversize native source member')
        digest.update(block)
    require(count == size and digest.hexdigest() == expected, 'native source bundle checksum mismatch')


def check_bundle(bundle, components=COMPONENTS, pins=None):
    pins = notice_pins() if pins is None else pins
    size = bundle.stat().st_size
    require(bundle.is_file() and not bundle.is_symlink() and 0 < size <= TOTAL_LIMIT + 1024 * 1024,
            'invalid native source bundle size')
    with tarfile.open(bundle, mode='r:') as archive:
        members = []
        for member in archive:
            require(len(members) < 128, 'oversize native source member inventory')
            members.append(member)
        require(0 < len(members) <= 128 and len({m.name for m in members}) == len(members),
                'invalid native source member inventory')
        by_name = {m.name: m for m in members}
        def read(name, limit):
            require(name in by_name, 'missing native source recipe member')
            m = by_name[name]
            require(m.isfile() and 0 < m.size <= limit, 'invalid native source recipe member')
            return archive.extractfile(m).read(limit + 1)
        expected = material_inventory(read, components, pins)
        require(set(by_name) == set(expected), 'unexpected native source bundle member')
        require([m.name for m in members] == sorted(expected), 'noncanonical native source member order')
        offset = 0
        for m in members:
            require(m.isfile() and not m.pax_headers and not m.linkname and m.mode == 0o644
                    and m.uid == m.gid == m.mtime == 0 and not m.uname and not m.gname
                    and m.offset == offset and m.offset_data == offset + 512,
                    'noncanonical native source member')
            header = tarfile.TarInfo(m.name)
            header.mode = 0o644
            header.size = m.size
            with bundle.open('rb') as raw:
                raw.seek(offset)
                require(raw.read(512) == header.tobuf(format=tarfile.USTAR_FORMAT), 'noncanonical native source header')
                raw.seek(m.offset_data + m.size)
                require(not any(raw.read((-m.size) % 512)), 'nonzero native source member padding')
            algorithm, digest, limit = expected[m.name]
            with archive.extractfile(m) as stream:
                check_stream(stream, m.size, algorithm, digest, limit)
            offset = m.offset_data + ((m.size + 511) // 512) * 512
        require(size == ((offset + 1024 + 10239) // 10240) * 10240,
                'noncanonical native source bundle extent')
        with bundle.open('rb') as raw:
            raw.seek(offset)
            require(not any(raw.read()), 'unexpected trailing native source bundle bytes')
    with bundle.open('rb') as raw:
        return hashlib.file_digest(raw, 'sha256').hexdigest()


def pack_bundle(directory, bundle, components=COMPONENTS, pins=None):
    pins = notice_pins() if pins is None else pins
    require(not bundle.exists() and not bundle.is_symlink(), 'native source bundle already exists')
    def read(name, limit):
        p = directory / name
        require(p.is_file() and not p.is_symlink() and 0 < p.stat().st_size <= limit,
                'invalid native source recipe file')
        return p.read_bytes()
    expected = material_inventory(read, components, pins)
    created = False
    try:
        with tarfile.open(bundle, mode='x:', format=tarfile.USTAR_FORMAT) as archive:
            created = True
            for name in sorted(expected):
                p = directory / name
                require(p.is_file() and not p.is_symlink() and p.resolve().is_relative_to(directory.resolve()),
                        'invalid native source material file')
                m = tarfile.TarInfo(name)
                m.mode = 0o644
                m.size = p.stat().st_size
                require(0 < m.size <= expected[name][2], 'invalid native source material size')
                with p.open('rb') as stream:
                    archive.addfile(m, stream)
        return check_bundle(bundle, components, pins)
    except BaseException:
        if created:
            bundle.unlink(missing_ok=True)
        raise


def materialize_bundle(bundle, destination, components=COMPONENTS, pins=None):
    """Expand a checked immutable source bundle into a fresh scan workspace."""
    require(not destination.exists() and not destination.is_symlink()
            and destination.parent.is_dir(), "native source workspace must be new")
    pins = notice_pins() if pins is None else pins
    bundle_digest = check_bundle(bundle, components, pins)
    destination.mkdir(mode=0o700)
    created = []
    try:
        with tarfile.open(bundle, mode="r:") as archive:
            expected_members = {member.name: member for member in archive}
            require(len(expected_members) <= 128 and all(member.isfile() for member in expected_members.values()),
                    "invalid native source workspace inventory")
            def read(name, limit):
                member = expected_members.get(name)
                require(member is not None and 0 < member.size <= limit,
                        "invalid native source workspace member")
                with archive.extractfile(member) as stream:
                    return stream.read(limit + 1)
            expected = material_inventory(read, components, pins)
            require(set(expected_members) == set(expected), "native source workspace inventory mismatch")
            for name in sorted(expected):
                member = expected_members[name]
                target = destination.joinpath(*member.name.split("/"))
                target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                with archive.extractfile(member) as source_file, target.open("xb") as output:
                    shutil.copyfileobj(source_file, output, 1024 * 1024)
                target.chmod(0o600)
                created.append(target)
    except BaseException:
        for path in reversed(created):
            path.unlink(missing_ok=True)
        shutil.rmtree(destination)
        raise
    return bundle_digest


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("destination", type=Path)
    parser.add_argument("--bundle", type=Path)
    parser.add_argument("--check-bundle", action="store_true")
    parser.add_argument("--materialize", type=Path,
                        help="expand a checked bundle into a new workspace instead of fetching upstream")
    args = parser.parse_args()
    try:
        check_lock()
        if args.check_bundle:
            require(args.bundle is None and args.materialize is None, "unexpected bundle output")
            print("Verified native source bundle sha256=" + check_bundle(args.destination))
        elif args.materialize is not None:
            require(args.bundle is None, "unexpected bundle output")
            print("Verified native source bundle sha256=" + materialize_bundle(args.destination, args.materialize))
        else:
            require(args.materialize is None, "unexpected materialization destination")
            collect(args.destination)
            verify_notice_material(args.destination)
            if args.bundle is not None:
                print("Verified native source bundle sha256=" + pack_bundle(args.destination, args.bundle))
    except (OSError, ValueError, UnicodeError, tarfile.TarError):
        raise SystemExit("Native source collection failed; no source inventory admitted") from None
