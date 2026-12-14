"""Retain original CycloneDX bytes and bind them to exact scan receipts.

Authenticity comes from the qualified Actions artifact, not this JSON record.
Builder SBOM describes the separately scanned pinned builder, not the runtime.
Preserve scanner digest properties verbatim; module h1 sums are not archive SHA-256 values.
"""
import base64
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import sys

LIMIT = 4 * 1024 * 1024
BUNDLE_LIMIT = 12 * 1024 * 1024
ARCHES = ("amd64", "arm64")
KINDS = ("runtime", "builder")
_spec = importlib.util.spec_from_file_location("native_evidence", Path(__file__).with_name("decoder") / "native-evidence.py")
native = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(native)


def require(ok, message):
    if not ok:
        raise ValueError(message)


def read(path, cap):
    require(0 < path.stat().st_size <= cap, "invalid SBOM evidence size")
    return path.read_bytes()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def object_json(data):
    def unique(items):
        result = {}
        for key, value in items:
            require(key not in result, "duplicate SBOM evidence field")
            result[key] = value
        return result
    value = json.loads(data, object_pairs_hook=unique)
    require(type(value) is dict, "expected JSON object")
    return value


def sbom(data):
    require(0 < len(data) <= LIMIT, "invalid SBOM size")
    obj = object_json(data)
    require(obj.get("bomFormat") == "CycloneDX" and isinstance(obj.get("specVersion"), str)
            and type(obj.get("components")) is list and obj["components"]
            and type(obj.get("metadata", {}).get("component")) is dict,
            "incomplete CycloneDX evidence")
    return {"sha256": sha(data), "base64": base64.b64encode(data).decode("ascii")}


def identity(receipt, inspection, arch):
    raw = read(receipt, 16384)
    item = object_json(raw)
    matches = [line.split() for line in inspection.read_text().splitlines()
               if line.startswith(arch + " manifest ")]
    require(arch in ARCHES and len(matches) == 1 and len(matches[0]) == 9,
            "missing inspected platform")
    fields = matches[0]
    require(fields[3] == "config" and fields[5] == "binary" and item["architecture"] == arch
            and fields[6] == "sha256:" + item["binary_sha256"]
            and all(re.fullmatch(r"sha256:[0-9a-f]{64}", fields[i]) for i in (2, 4, 6)),
            "platform receipt mismatch")
    result = {key: item[key] for key in ("architecture", "revision", "index", "archive_sha256", "run_id", "run_attempt", "image_scanner", "candidate_builder", "native_builder", "builder_config")}
    decoders = [line.split() for line in inspection.read_text().splitlines() if line.startswith(arch + " decoder ")]
    require(len(decoders) == 1 and len(decoders[0]) == 3 and re.fullmatch(r"sha256:[0-9a-f]{64}", decoders[0][2]),
            "missing inspected decoder digest")
    result.update(receipt_sha256=sha(raw), manifest=fields[2], runtime_config=fields[4], decoder_sha256=decoders[0][2][7:])
    return result


def native_record(evidence, expected, component_lock=None):
    if not (type(evidence) is dict and evidence.get("schema") == "org.podcairn.application-component-evidence"):
        return native.check_platform_record(evidence, expected)
    require(type(evidence.get("schema_version")) is int and evidence.get("schema_version") == 1
            and set(evidence) == {"schema", "schema_version", "application", "component"},
            "invalid admitted-component evidence wrapper")
    app = evidence["application"]
    require(type(app) is dict and set(app) == {"architecture", "revision", "index", "archive_sha256",
            "run_id", "run_attempt", "builder_fingerprint", "decoder_sha256", "manifest", "runtime_config"}
            and app["architecture"] == expected["architecture"] and app["revision"] == expected["revision"]
            and app["index"] == expected["index"] and app["archive_sha256"] == expected["archive_sha256"]
            and app["run_id"] == expected["run_id"] and app["run_attempt"] == expected["run_attempt"]
            and app["builder_fingerprint"] == expected["candidate_builder"]
            and app["decoder_sha256"] == "sha256:" + expected["decoder_sha256"]
            and app["manifest"] == expected["manifest"] and app["runtime_config"] == expected["runtime_config"],
            "admitted-component evidence does not bind to exact application candidate")
    component = evidence["component"]
    require(type(component) is dict and set(component) == {"manifest_sha256", "manifest", "native_evidence"},
            "invalid admitted component manifest evidence")
    manifest = component["manifest"]
    raw_manifest = (json.dumps(manifest, ensure_ascii=True, separators=(",", ":"), sort_keys=True) + "\n").encode("ascii")
    consumer = native.handoff.consumer
    pin = consumer.pin_for(component_lock or consumer.DEFAULT_LOCK, expected["architecture"])
    component_module = native.handoff.module("sbom_component", native.handoff.HERE / "component.py")
    evidence_raw = (json.dumps(component["native_evidence"], ensure_ascii=True,
                               separators=(",", ":"), sort_keys=True) + "\n").encode("ascii")
    require(type(manifest) is dict and type(manifest.get("schema_version")) is int
            and manifest.get("schema_version") == 2
            and hashlib.sha256(raw_manifest).hexdigest() == component["manifest_sha256"] == pin["manifest_sha256"]
            and component_module.identity_digests(manifest.get("recipe"), manifest.get("qualification_policy"))
            == {key: pin[key] for key in ("recipe_sha256", "qualification_policy_sha256")}
            and manifest["component"]["architecture"] == expected["architecture"]
            and manifest["executable"]["sha256"] == expected["decoder_sha256"],
            "admitted component manifest does not match final application decoder")
    evidence_row = manifest.get("files", {}).get("qualification/native-evidence.json")
    require(type(evidence_row) is dict and evidence_row == {
                "sha256": hashlib.sha256(evidence_raw).hexdigest(), "size": len(evidence_raw), "mode": "0444"},
            "admitted native evidence bytes do not match the pinned package inventory")
    component_evidence = component["native_evidence"]
    producer = component_evidence["producer"]
    qualification = manifest["qualification"]
    source = manifest["source"]
    runtime_source = component_evidence["runtime_source"]
    require(all(producer[key] == qualification[key] for key in ("revision", "run", "attempt", "builder_fingerprint"))
            and producer["index"] == qualification["native_oci_index"]
            and producer["archive_sha256"] == qualification["native_oci_archive_sha256"]
            and producer["decoder_sha256"] == manifest["executable"]["sha256"]
            and producer["source_sha256"] == source["source_package_sha256"]
            and runtime_source["runtime_source_sha256"] == qualification["runtime_source_sha256"]
            and runtime_source["revision"] == producer["revision"]
            and runtime_source["run"] == producer["run"]
            and runtime_source["attempt"] == producer["attempt"],
            "component native evidence differs from its manifest")
    component_identity = {
        "architecture": expected["architecture"], "revision": producer["revision"],
        "run_id": producer["run"], "run_attempt": producer["attempt"],
        "decoder_sha256": producer["decoder_sha256"], "native_builder": producer["builder_fingerprint"],
        "manifest": component_evidence["platform"]["manifest"],
        "runtime_config": component_evidence["platform"]["config"],
    }
    return native.check_platform_record(component_evidence, component_identity)


def record(directory, inspection, arch, builder_id):
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", builder_id), "invalid builder image ID")
    result = identity(directory / f"{arch}.json", inspection, arch)
    require(result["builder_config"] == builder_id, "SBOM builder differs from scan receipt")
    evidence = object_json(read(directory / f"{arch}-native-evidence.json", native.JSON_LIMIT))
    native_record(evidence, result)
    result["native"] = evidence
    result["sboms"] = {kind: sbom(read(directory / f"{arch}-{kind}.cdx.json", LIMIT)) for kind in KINDS}
    with (directory / f"{arch}-sboms.json").open("x") as f:
        json.dump(result, f, sort_keys=True)


def check(directory, inspection, output, *, admitted=False):
    verified = {}
    source_records = []
    for arch in ARCHES:
        expected = identity(directory / f"{arch}.json", inspection, arch)
        bundle = object_json(read(directory / f"{arch}-sboms.json", BUNDLE_LIMIT))
        require(set(bundle) == set(expected) | {"sboms", "native"}
                and all(bundle[key] == value for key, value in expected.items()), "SBOM binding mismatch")
        require(re.fullmatch(r"sha256:[0-9a-f]{64}", bundle["builder_config"]), "invalid builder identity")
        require(set(bundle["sboms"]) == set(KINDS), "missing SBOM kind")
        for kind, obj in bundle["sboms"].items():
            require(set(obj) == {"sha256", "base64"}, "invalid SBOM payload")
            data = base64.b64decode(obj["base64"], validate=True)
            require(sbom(data) == obj, "SBOM checksum or format mismatch")
            verified[f"{arch}-{kind}.cdx.json"] = data
            del obj["base64"]
        evidence = bundle["native"]
        if admitted:
            require(evidence.get("schema") == "org.podcairn.application-component-evidence", "release requires admitted component evidence")
        source_records.append(native_record(evidence, expected))
        verified[f"{arch}-native.cdx.json"] = (json.dumps((evidence["component"]["native_evidence"] if evidence.get("schema") == "org.podcairn.application-component-evidence" else evidence)["sbom"], sort_keys=True, indent=2) + "\n").encode()
        verified[f"{arch}-native-evidence.json"] = (json.dumps(evidence, sort_keys=True, indent=2) + "\n").encode()
        verified[f"{arch}-sbom-binding.json"] = (json.dumps(bundle, sort_keys=True, indent=2) + "\n").encode()
    require(source_records[0] == source_records[1], "native platforms use different runtime source or advisory evidence")
    if output is not None:
        output.mkdir(mode=0o700)
        for name, data in verified.items():
            with (output / name).open("xb") as f:
                f.write(data)
    print("Both platform runtime, builder and native SBOMs bound to exact scan evidence")


if __name__ == "__main__":
    mode, directory, inspection, *args = sys.argv[1:]
    if mode == "record" and len(args) == 2:
        record(Path(directory), Path(inspection), *args)
    elif mode in ("check", "check-admitted") and len(args) <= 1:
        check(Path(directory), Path(inspection), Path(args[0]) if args else None, admitted=mode == "check-admitted")
    else:
        raise SystemExit("invalid SBOM evidence operation")
