#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Verify and merge app-only OCI outputs built from admitted component pins."""
import argparse
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
spec = importlib.util.spec_from_file_location("podcairn_oci_inspector", HERE.parent / "inspect-oci.py")
oci = importlib.util.module_from_spec(spec)
spec.loader.exec_module(oci)
native_spec = importlib.util.spec_from_file_location("application_native_handoff", HERE / "native-handoff.py")
native_handoff = importlib.util.module_from_spec(native_spec)
native_spec.loader.exec_module(native_handoff)
ARCHES = ("amd64", "arm64")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def canonical(value):
    return json.dumps(value, ensure_ascii=True, separators=(",", ":"), sort_keys=True).encode("ascii")


def identity(revision, run, attempt):
    native_handoff.context(revision, run, attempt)


def index_digest(archive):
    with tarfile.open(archive, "r:") as tar:
        entries = {item.name: tar.extractfile(item).read() for item in tar
                   if item.isfile() and item.name in {"index.json", "oci-layout"}}
    index = oci.decode(entries["index.json"])
    oci.index_shape(index)
    require(len(index["manifests"]) == 1, "application OCI archive must have one outer descriptor")
    return index["manifests"][0]["digest"]


def verify_component_package(package, arch):
    component_spec = importlib.util.spec_from_file_location("app_handoff_component", HERE / "component.py")
    component_module = importlib.util.module_from_spec(component_spec)
    component_spec.loader.exec_module(component_module)
    return component_module.verify_package(package, arch, require_fresh=False)


def evidence(archive, component_packages, arch, revision, run, attempt, origin, index,
             archive_sha256, builder_fingerprint, output, source=ROOT, component_lock=None):
    identity(revision, run, attempt)
    require(arch in ARCHES and re.fullmatch(r"sha256:[a-f0-9]{64}", index)
            and re.fullmatch(r"[a-f0-9]{64}", archive_sha256)
            and re.fullmatch(r"[a-f0-9]{64}", builder_fingerprint),
            "invalid application component evidence identity")
    require(hashlib.sha256(archive.read_bytes()).hexdigest() == archive_sha256,
            "application candidate archive digest mismatch")
    inspected = {}
    # This evidence is emitted from the merged two-platform candidate. Inspect
    # the complete index and attestations, then bind the requested platform.
    oci.inspect(archive, index, revision, source, origin=origin, evidence=inspected,
                decoder_component="admitted", component_lock=component_lock)
    package = component_packages / arch
    manifest = verify_component_package(package, arch)
    consumer_spec = importlib.util.spec_from_file_location("app_handoff_consumer", HERE / "component-consumer.py")
    consumer = importlib.util.module_from_spec(consumer_spec)
    consumer_spec.loader.exec_module(consumer)
    pin = consumer.pin_for(component_lock or consumer.DEFAULT_LOCK, arch)
    manifest_raw = (package / "component.json").read_bytes()
    require(hashlib.sha256(manifest_raw).hexdigest() == pin["manifest_sha256"]
            and manifest["executable"]["sha256"] == inspected[arch]["decoder"][7:],
            "application component evidence differs from final image bytes")
    component_evidence_raw = (package / "qualification/native-evidence.json").read_bytes()
    component_evidence = oci.decode(component_evidence_raw)
    producer = component_evidence["producer"]
    require(producer["decoder_sha256"] == manifest["executable"]["sha256"]
            and producer["revision"] == manifest["qualification"]["revision"]
            and producer["run"] == manifest["qualification"]["run"]
            and producer["attempt"] == manifest["qualification"]["attempt"],
            "component native evidence does not match manifest")
    payload = {
        "schema": "org.podcairn.application-component-evidence", "schema_version": 1,
        "application": {"architecture": arch, "revision": revision, "index": index,
                         "archive_sha256": archive_sha256, "run_id": run, "run_attempt": attempt,
                         "builder_fingerprint": builder_fingerprint,
                         "decoder_sha256": inspected[arch]["decoder"],
                         "manifest": inspected[arch]["manifest"], "runtime_config": inspected[arch]["config"]},
        "component": {"manifest_sha256": pin["manifest_sha256"], "manifest": manifest,
                      "native_evidence": component_evidence},
    }
    output.write_bytes(canonical(payload) + b"\n")


def record(archive, output, arch, revision, run, attempt, origin, builder_fingerprint,
           source=ROOT, component_lock=None):
    identity(revision, run, attempt)
    require(re.fullmatch(r"[a-f0-9]{64}", builder_fingerprint), "invalid app builder fingerprint")
    require(arch in ARCHES and archive.is_file() and not archive.is_symlink()
            and output.is_dir() and not output.is_symlink(), "invalid application qualification paths")
    expected = index_digest(archive)
    evidence, layout = {}, {}
    oci.inspect(archive, expected, revision, source, origin=origin, native=arch,
                evidence=evidence, layout=layout, decoder_component="admitted", component_lock=component_lock)
    item = {"schema": "org.podcairn.application-qualification", "schema_version": 1,
            "revision": revision, "run": run, "attempt": attempt, "arch": arch,
            "index": expected, "archive_sha256": hashlib.sha256(archive.read_bytes()).hexdigest(),
            "decoder_sha256": evidence[arch]["decoder"],
            "builder_fingerprint": builder_fingerprint,
            "platform_manifest": evidence[arch]["manifest"]}
    (output / "application.json").write_bytes(canonical(item) + b"\n")
    (output / "platform.oci.tar").write_bytes(archive.read_bytes())
    print(f"Verified admitted-component app image for {arch}: {expected}")


def merge(directories, output, revision, run, attempt, origin, source=ROOT, component_lock=None,
          component_packages=None):
    identity(revision, run, attempt)
    entries, descriptors, created, records = {}, [], [], {}
    for arch in ARCHES:
        directory = directories / arch
        require(directory.is_dir() and not directory.is_symlink()
                and {p.name for p in directory.iterdir()} == {"application.json", "platform.oci.tar"},
                "unexpected app-only artifact inventory")
        raw = (directory / "application.json").read_bytes()
        item = oci.decode(raw)
        require(canonical(item) + b"\n" == raw and type(item) is dict
                and set(item) == {"schema", "schema_version", "revision", "run", "attempt", "arch",
                                  "index", "archive_sha256", "decoder_sha256", "builder_fingerprint", "platform_manifest"}
                and item["schema"] == "org.podcairn.application-qualification"
                and item["schema_version"] == 1 and item["revision"] == revision
                and item["run"] == run and item["attempt"] == attempt and item["arch"] == arch,
                "app-only artifact belongs to another revision or attempt")
        require(re.fullmatch(r"[a-f0-9]{64}", item["builder_fingerprint"]),
                "invalid app-only builder fingerprint")
        archive = directory / "platform.oci.tar"
        require(hashlib.sha256(archive.read_bytes()).hexdigest() == item["archive_sha256"],
                "app-only archive digest mismatch")
        evidence, layout = {}, {}
        oci.inspect(archive, item["index"], revision, source, origin=origin, native=arch,
                    evidence=evidence, layout=layout, decoder_component="admitted", component_lock=component_lock)
        require(evidence[arch]["decoder"] == item["decoder_sha256"]
                and evidence[arch]["manifest"] == item["platform_manifest"],
                "app-only decoder or platform image changed")
        require(component_packages is not None, "admitted component package evidence is required")
        package = component_packages / arch
        component_manifest = verify_component_package(package, arch)
        consumer_spec = importlib.util.spec_from_file_location("app_handoff_consumer", HERE / "component-consumer.py")
        consumer = importlib.util.module_from_spec(consumer_spec)
        consumer_spec.loader.exec_module(consumer)
        pin = consumer.pin_for(component_lock or consumer.DEFAULT_LOCK, arch)
        manifest_raw = (package / "component.json").read_bytes()
        require(hashlib.sha256(manifest_raw).hexdigest() == pin["manifest_sha256"]
                and item["decoder_sha256"] == "sha256:" + component_manifest["executable"]["sha256"],
                "application image decoder differs from admitted component package")
        descriptors.extend(layout["descriptors"])
        created.append(layout["outer"]["annotations"]["org.opencontainers.image.created"])
        for name, data in layout["entries"].items():
            if not name.startswith("blobs/") or name == "blobs/sha256/" + item["index"][7:]:
                continue
            require(name not in entries or entries[name] == data, "conflicting app OCI content-addressed blobs")
            entries[name] = data
        records[arch] = item
    index_raw = canonical({"schemaVersion": 2, "mediaType": oci.INDEX, "manifests": descriptors})
    index = oci.digest(index_raw)
    entries["blobs/sha256/" + index[7:]] = index_raw
    outer = {"mediaType": oci.INDEX, "digest": index, "size": len(index_raw), "annotations": {
        "io.containerd.image.name": "docker.io/library/podcairn:candidate",
        "org.opencontainers.image.created": max(created), "org.opencontainers.image.ref.name": "candidate"}}
    files = {"index.json": canonical({"schemaVersion": 2, "mediaType": oci.INDEX, "manifests": [outer]}),
             "oci-layout": canonical({"imageLayoutVersion": "1.0.0"}), **entries}
    require(sum(len(data) for data in files.values()) + 1024 * (len(files) + 10) <= oci.LIMIT,
            "oversize merged app OCI candidate")
    with tarfile.open(output, "x:", format=tarfile.USTAR_FORMAT) as tar:
        for name, data in sorted(files.items()):
            info = tarfile.TarInfo(name)
            info.mode = 0o644 if name == "index.json" else 0o444
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    evidence = {}
    oci.inspect(output, index, revision, source, origin=origin, evidence=evidence,
                decoder_component="admitted", component_lock=component_lock)
    for arch in ARCHES:
        require(evidence[arch]["decoder"] == records[arch]["decoder_sha256"],
                "merged app candidate decoder mismatch")
    print(f"Merged admitted-component application candidate {index}")
    return index, {arch: records[arch]["builder_fingerprint"] for arch in ARCHES}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("record", "merge", "evidence"))
    parser.add_argument("directory", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--arch", choices=ARCHES)
    parser.add_argument("--revision", default="")
    parser.add_argument("--run", default=os.environ.get("GITHUB_RUN_ID", ""))
    parser.add_argument("--attempt", default=os.environ.get("GITHUB_RUN_ATTEMPT", ""))
    parser.add_argument("--origin", default="")
    parser.add_argument("--builder-fingerprint", default="")
    parser.add_argument("--components", type=Path)
    parser.add_argument("--index", default="")
    parser.add_argument("--archive-sha256", default="")
    args = parser.parse_args()
    revision = args.revision or subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    origin = args.origin or subprocess.check_output(["git", "remote", "get-url", "origin"], cwd=ROOT, text=True).strip().removesuffix(".git")
    if args.mode == "record":
        require(args.arch is not None, "record requires platform architecture")
        record(args.directory, args.output, args.arch, revision, args.run, args.attempt,
               origin, args.builder_fingerprint)
    elif args.mode == "evidence":
        require(args.arch is not None and args.components is not None,
                "evidence requires an architecture and component packages")
        evidence(args.directory, args.components, args.arch, revision, args.run, args.attempt, origin,
                 args.index, args.archive_sha256, args.builder_fingerprint, args.output)
    else:
        index, fingerprints = merge(args.directory, args.output, revision, args.run, args.attempt, origin,
                                    component_packages=args.components)
        with open(os.environ["GITHUB_OUTPUT"], "a", encoding="ascii") as output:
            output.write(f"index={index}\nbuilder-fingerprint={canonical(fingerprints).decode()}\n")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, json.JSONDecodeError, tarfile.TarError,
            subprocess.SubprocessError) as error:
        raise SystemExit("application handoff failed (" + type(error).__name__ + ")") from None
