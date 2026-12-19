"""Retain original CycloneDX bytes and bind them to exact scan receipts.

Authenticity comes from the qualified Actions artifact, not this JSON record.
Preserve scanner digest properties verbatim; module h1 sums are not archive SHA-256 values.
"""
import base64
import hashlib
import json
from pathlib import Path
import re
import sys

LIMIT = 4 * 1024 * 1024
BUNDLE_LIMIT = 12 * 1024 * 1024
ARCHES = ("amd64", "arm64")
NATIVE_LIMIT = 128 * 1024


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
    decoder = inspection_digest(inspection, arch, 'decoder')
    require(decoder is not None, 'missing inspected decoder digest')
    result.update(receipt_sha256=sha(raw), manifest=fields[2], runtime_config=fields[4], decoder_sha256=decoder[7:])
    root = inspection_digest(inspection, arch, 'build-root')
    source = inspection_digest(inspection, arch, 'native-source')
    require(root == result['builder_config'] and source is not None,
            'OCI build root or corresponding source does not match scan evidence')
    result['corresponding_source'] = source
    return result


def inspection_digest(inspection, arch, field):
    rows = [line.split() for line in inspection.read_text().splitlines() if line.startswith(f'{arch} {field} ')]
    if not rows:
        return None
    require(len(rows) == 1 and len(rows[0]) == 3 and re.fullmatch(r'sha256:[0-9a-f]{64}', rows[0][2]),
            'invalid platform digests in OCI inspection evidence')
    return rows[0][2]


NATIVE_FIELDS = {'format', 'revision', 'architecture', 'run_id', 'run_attempt', 'decoder_sha256', 'source_sha256',
                 'native_root', 'runtime_image', 'debian_linked', 'ffmpeg', 'sbom', 'ffmpeg_advisory_record'}


def check_fixed_native(evidence, expected):
    require(type(evidence) is dict and NATIVE_FIELDS <= set(evidence)
            and all(type(evidence[k]) is dict for k in ('debian_linked', 'ffmpeg', 'sbom', 'ffmpeg_advisory_record')),
            'incomplete native evidence')
    require(evidence['format'] == 'fixed-native-v1'
            and all(evidence[k] == expected[k] for k in ('revision', 'architecture', 'run_id', 'run_attempt'))
            and evidence['decoder_sha256'] == 'sha256:'+expected['decoder_sha256']
            and evidence['source_sha256'] == expected['corresponding_source']
            and evidence['native_root'] == expected['builder_config']
            and evidence['runtime_image'] == expected['runtime_config']
            and evidence['debian_linked']['unresolved'] == 0 and not evidence['ffmpeg']['unresolved']
            and evidence['sbom']['bomFormat'] == 'CycloneDX'
            and {row['name'] for row in evidence['sbom']['components']} == {'glibc', 'gcc-14'},
            'fixed native SBOM or linked disposition does not identify the candidate')
    component = evidence['sbom']['metadata']['component']
    require(component['hashes'] == [{'alg': 'SHA-256', 'content': expected['decoder_sha256']}]
            and {'name': 'podcairn:corresponding-source', 'value': evidence['source_sha256']} in component['properties'],
            'fixed native SBOM does not bind the exact decoder and source')
    return evidence['ffmpeg_advisory_record']


def record(directory, inspection, arch, builder_id):
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", builder_id), "invalid builder image ID")
    result = identity(directory / f"{arch}.json", inspection, arch)
    require(result["builder_config"] == builder_id, "SBOM builder differs from scan receipt")
    evidence = object_json(read(directory / f"{arch}-native-evidence.json", NATIVE_LIMIT))
    check_fixed_native(evidence, result)
    result["native"] = evidence
    result["sboms"] = {"runtime": sbom(read(directory / f"{arch}-runtime.cdx.json", LIMIT))}
    with (directory / f"{arch}-sboms.json").open("x") as f:
        json.dump(result, f, sort_keys=True)


def check(directory, inspection, output):
    verified = {}
    source_records = []
    for arch in ARCHES:
        expected = identity(directory / f"{arch}.json", inspection, arch)
        bundle = object_json(read(directory / f"{arch}-sboms.json", BUNDLE_LIMIT))
        require(set(bundle) == set(expected) | {"sboms", "native"}
                and all(bundle[key] == value for key, value in expected.items()), "SBOM binding mismatch")
        require(re.fullmatch(r"sha256:[0-9a-f]{64}", bundle["builder_config"]), "invalid builder identity")
        require(set(bundle["sboms"]) == {"runtime"}, "missing SBOM kind")
        for kind, obj in bundle["sboms"].items():
            require(set(obj) == {"sha256", "base64"}, "invalid SBOM payload")
            data = base64.b64decode(obj["base64"], validate=True)
            require(sbom(data) == obj, "SBOM checksum or format mismatch")
            verified[f"{arch}-{kind}.cdx.json"] = data
            del obj["base64"]
        evidence = bundle["native"]
        source_records.append(check_fixed_native(evidence, expected))
        verified[f"{arch}-native.cdx.json"] = (json.dumps(evidence["sbom"], sort_keys=True, indent=2) + "\n").encode()
        verified[f"{arch}-native-evidence.json"] = (json.dumps(evidence, sort_keys=True, indent=2) + "\n").encode()
        verified[f"{arch}-sbom-binding.json"] = (json.dumps(bundle, sort_keys=True, indent=2) + "\n").encode()
    require(source_records[0] == source_records[1], "native platforms use different FFmpeg advisory evidence")
    if output is not None:
        output.mkdir(mode=0o700)
        for name, data in verified.items():
            with (output / name).open("xb") as f:
                f.write(data)
    print("Both platform runtime and native SBOMs bound to exact scan evidence")


if __name__ == "__main__":
    mode, directory, inspection, *args = sys.argv[1:]
    if mode == "record" and len(args) == 2:
        record(Path(directory), Path(inspection), *args)
    elif mode == "check" and len(args) <= 1:
        check(Path(directory), Path(inspection), Path(args[0]) if args else None)
    else:
        raise SystemExit("invalid SBOM evidence operation")
