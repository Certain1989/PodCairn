#!/usr/bin/env python3
"""Require positive inventory evidence before accepting a clean Trivy image scan."""
import json
from pathlib import Path
import re
import sys
import subprocess


LIMIT = 64 * 1024 * 1024
MAIN_MODULE = "github.com/Certain1989/PodCairn"


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def unique(items):
    result = {}
    for key, value in items:
        require(key not in result, "duplicate Trivy report key")
        result[key] = value
    return result


def linked_inventory(info):
    require(info.get("Path") == MAIN_MODULE and info.get("Main", {}).get("Path") == MAIN_MODULE,
            "unexpected Go main module")
    version = info["Main"].get("Version")
    require(version == "(devel)", "unqualified Go main version representation")
    require(not info["Main"].get("Replace"), "unqualified Go module replacement")
    toolchain = info.get("GoVersion", "")
    require(re.fullmatch(r"go[0-9]+\.[0-9]+\.[0-9]+", toolchain), "unqualified Go toolchain representation")
    deps = info.get("Deps")
    require(type(deps) is list and deps, "missing linked dependency inventory")
    pairs = [(MAIN_MODULE, ""), ("stdlib", "v" + toolchain[2:])]
    for dep in deps:
        name, version = dep.get("Path"), dep.get("Version")
        require(isinstance(name, str) and name and isinstance(version, str) and version.startswith("v")
                and not dep.get("Replace"), "unqualified Go dependency representation")
        pairs.append((name, version))
    return unique(pairs)


def check_runtime_sbom(sbom, expected):
    components = sbom.get("components")
    require(sbom.get("bomFormat") == "CycloneDX" and type(components) is list and components,
            "missing runtime SBOM components")
    modules = []
    for component in components:
        if component.get("purl", "").startswith("pkg:golang/"):
            name = component.get("name")
            version = component.get("version")
            # Trivy serializes the local main module without a version.
            if name == MAIN_MODULE and version is None:
                version = ""
            modules.append((name, version))
    require(unique(modules) == expected, "runtime SBOM linked module inventory mismatch")


def validate(report, target, image_id, expected_runtime, sbom):
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", image_id), "invalid scan identity")
    require(report.get("SchemaVersion") == 2 and report.get("ArtifactType") == "container_image"
            and report.get("ArtifactName") == target
            and report.get("Metadata", {}).get("ImageID") == image_id,
            "Trivy report does not identify expected image")
    results = report.get("Results")
    require(type(results) is list and results, "missing Trivy results")
    require(expected_runtime and sbom is not None, "missing exact linked module or SBOM evidence")
    check_runtime_sbom(sbom, expected_runtime)
    found = False
    for result in results:
        name, cls, typ = (result.get(key) for key in ("Target", "Class", "Type"))
        require(all(isinstance(value, str) and value for value in (name, cls, typ)), "invalid Trivy scan target")
        packages = result.get("Packages")
        require(type(packages) is list and packages, "missing Trivy package inventory")
        # A local go build embeds (devel) for its own main module. Trivy
        # normalizes that version to empty; the exact candidate image ID
        # already binds our own code. Never allow versionless dependencies.
        for package in packages:
            package_name = package.get("Name")
            version = package.get("Version", "")
            require(isinstance(package_name, str) and package_name and isinstance(version, str),
                    "invalid Trivy package inventory")
            require(bool(version) or (cls == "lang-pkgs" and typ == "gobinary" and package_name == MAIN_MODULE),
                    "invalid Trivy package inventory")
        # Trivy omits the vulnerabilities field for an empty list. Accept that
        # only with positive inventory evidence; explicit null is not a list.
        vulnerabilities = result.get("Vulnerabilities", [])
        require(type(vulnerabilities) is list, "invalid Trivy vulnerability results")
        require(not vulnerabilities, "Trivy vulnerability findings require review")
        if cls == "lang-pkgs" and typ == "gobinary" and name.lstrip("/") == "podcairn":
            require(not found, "duplicate runtime scan target")
            actual = unique((p["Name"], p.get("Version", "")) for p in packages)
            # Some scanner representations omit the versionless main module
            # from vulnerability inventories; it is required in the SBOM.
            require(actual == expected_runtime or actual == {k: v for k, v in expected_runtime.items() if k != MAIN_MODULE},
                    "runtime scan linked module inventory mismatch")
            found = True
    require(found, "Trivy did not detect the expected runtime components")
    print("Trivy exact image and expected component inventory verified; no reported vulnerabilities")


def read_json(path):
    path = Path(path)
    require(0 < path.stat().st_size <= LIMIT, "Trivy evidence size invalid")
    return json.loads(path.read_bytes(), object_pairs_hook=unique)


def main(path, target, image_id, binary, sbom_path):
    info = subprocess.check_output(["go", "version", "-m", "-json", binary], timeout=30)
    inventory = linked_inventory(json.loads(info, object_pairs_hook=unique))
    validate(read_json(path), target, image_id, inventory, read_json(sbom_path))


if __name__ == "__main__":
    try:
        main(*sys.argv[1:])
    except (OSError, ValueError, KeyError, TypeError, AttributeError, subprocess.SubprocessError) as e:
        raise SystemExit(f"Trivy report qualification failed: {e}") from None
