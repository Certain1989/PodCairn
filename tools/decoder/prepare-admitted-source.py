#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Prepare fresh source-security evidence from exact admitted component packages."""
import argparse
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import shutil

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


component = load("admitted_source_component", HERE / "component.py")
consumer = load("admitted_source_consumer", HERE / "component-consumer.py")
handoff = load("admitted_source_handoff", HERE / "native-handoff.py")
source = load("admitted_source_material", HERE / "native-source.py")
security = load("admitted_source_security", HERE / "native-security.py")
evidence = load("admitted_source_evidence", HERE / "native-evidence.py")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def prepare(packages, output, revision, run, attempt, lock=consumer.DEFAULT_LOCK):
    require(re.fullmatch(r"[a-f0-9]{40}", revision or "") is not None
            and re.fullmatch(r"[1-9][0-9]{0,19}", run or "")
            and re.fullmatch(r"[1-9][0-9]{0,19}", attempt or ""),
            "invalid admitted source evidence identity")
    require(not output.exists() and not output.is_symlink() and output.parent.is_dir(),
            "admitted source evidence destination must be new")
    identities = []
    source_members = {}
    for arch in ("amd64", "arm64"):
        package = packages / arch
        pin = consumer.pin_for(lock, arch)
        manifest_path = package / "component.json"
        manifest = component.verify_package(package, arch, require_fresh=False)
        raw_manifest = component.read_regular(manifest_path, 1024 * 1024)
        require(hashlib.sha256(raw_manifest).hexdigest() == pin["manifest_sha256"],
                "admitted component package differs from exact manifest pin")
        require(component.identity_digests(manifest["recipe"], manifest["qualification_policy"])
                == {key: pin[key] for key in ("recipe_sha256", "qualification_policy_sha256")},
                "admitted component package differs from exact recipe and policy pins")
        runtime = package / "corresponding-source/runtime"
        record = evidence.check_source(runtime, manifest["qualification"]["revision"],
                                       manifest["qualification"]["run"],
                                       manifest["qualification"]["attempt"], require_fresh=False)
        require(record["runtime_source_sha256"] == manifest["qualification"]["runtime_source_sha256"],
                "admitted runtime source differs from component qualification")
        archive, members = handoff.check_source(
            package / "ffmpeg-source.tar.gz", manifest["executable"]["sha256"], arch,
            include_contents=True)
        require(archive == manifest["source"]["source_package_sha256"],
                "admitted FFmpeg source differs from component manifest")
        bundle = runtime / "native-runtime-source.tar"
        bundle_digest = source.check_bundle(bundle)
        require(bundle_digest == record["runtime_source_sha256"],
                "admitted runtime source bundle digest mismatch")
        identities.append(component.identity_digests(manifest["recipe"], manifest["qualification_policy"]))
        source_members[arch] = (bundle.read_bytes(), members["ffmpeg-9.1.tar.xz"])
    require(identities[0] == identities[1], "admitted component identities differ across platforms")
    common = source_members["amd64"][0]
    require(source_members["arm64"][0] == common,
            "admitted platform runtime source differs across architectures")

    output.mkdir(mode=0o700)
    material = output.parent / (output.name + ".material")
    try:
        with (output / "native-runtime-source.tar").open("xb") as stream:
            stream.write(common)
        bundle_digest = source.materialize_bundle(output / "native-runtime-source.tar", material)
        ffmpeg_archive = material / "ffmpeg/ffmpeg-9.1.tar.xz"
        require(hashlib.sha256(source_members["amd64"][1]).hexdigest()
                == source.verify.SOURCE["ffmpeg-9.1.tar.xz"],
                "admitted FFmpeg archive differs from immutable source pin")
        advisories = security.query(material, ffmpeg_archive=ffmpeg_archive)
        require(not any(row.get("unresolved") for row in advisories.get("components", {}).values()),
                "admitted source advisory scan has unresolved findings")
        with (output / "native-advisories.json").open("x", encoding="utf-8") as stream:
            json.dump(advisories, stream, sort_keys=True, indent=2)
            stream.write("\n")
        evidence.record_source(output, revision, run, attempt)
        require(evidence.check_source(output, revision, run, attempt)["runtime_source_sha256"] == bundle_digest,
                "fresh source evidence changed the admitted runtime source identity")
    except BaseException:
        shutil.rmtree(output, ignore_errors=True)
        raise
    finally:
        shutil.rmtree(material, ignore_errors=True)
    print("Fresh native advisory evidence bound to exact admitted two-platform source packages")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("packages", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("revision")
    parser.add_argument("run")
    parser.add_argument("attempt")
    parser.add_argument("--lock", type=Path, default=consumer.DEFAULT_LOCK)
    args = parser.parse_args()
    prepare(args.packages, args.output, args.revision, args.run, args.attempt, args.lock)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, json.JSONDecodeError) as error:
        raise SystemExit("Admitted source qualification failed closed (" + type(error).__name__ + ")") from None
