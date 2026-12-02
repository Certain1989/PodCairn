#!/usr/bin/env python3
"""Require positive inventory evidence before accepting a clean Trivy image scan."""
import json
from pathlib import Path
import re
import sys

import builder_pins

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


def validate(report, target, image_id, kind):
    require(kind in ("runtime", "builder") and re.fullmatch(r"sha256:[0-9a-f]{64}", image_id),
            "invalid scan identity")
    require(report.get("SchemaVersion") == 2 and report.get("ArtifactType") == "container_image"
            and report.get("ArtifactName") == target
            and report.get("Metadata", {}).get("ImageID") == image_id,
            "Trivy report does not identify expected image")
    results = report.get("Results")
    require(type(results) is list and results, "missing Trivy results")
    expected = ({"modernc.org/sqlite", "golang.org/x/crypto"} if kind == "runtime" else
                set(builder_pins.expected()))
    found = False
    for result in results:
        name, cls, typ = (result.get(key) for key in ("Target", "Class", "Type"))
        require(all(isinstance(value, str) and value for value in (name, cls, typ)), "invalid Trivy scan target")
        packages = result.get("Packages")
        require(type(packages) is list and packages, "missing Trivy package inventory")
        # A local go build embeds (devel) for its own main module. Trivy
        # 0.76.2 normalizes that version to empty; the exact candidate image
        # ID already binds our own code. Never allow versionless dependencies.
        for package in packages:
            package_name = package.get("Name")
            version = package.get("Version", "")
            require(isinstance(package_name, str) and package_name and isinstance(version, str),
                    "invalid Trivy package inventory")
            require(bool(version) or (kind == "runtime" and cls == "lang-pkgs"
                    and typ == "gobinary" and package_name == MAIN_MODULE),
                    "invalid Trivy package inventory")
        # Trivy omits the vulnerabilities field for an empty list. Accept that
        # only with positive inventory evidence; explicit null is not a list.
        vulnerabilities = result.get("Vulnerabilities", [])
        require(type(vulnerabilities) is list, "invalid Trivy vulnerability results")
        require(not vulnerabilities, "Trivy vulnerability findings require review")
        if ((kind == "runtime" and cls == "lang-pkgs" and typ == "gobinary" and name.lstrip("/") == "podcairn")
                or (kind == "builder" and cls == "os-pkgs" and typ == "alpine")):
            if expected <= {p["Name"] for p in packages}:
                if kind == "builder":
                    # Confirm the scanner sees the exact locked package versions,
                    # not a clean report about different package bytes.
                    for package_name, version in builder_pins.expected().items():
                        require([p.get("Version") for p in packages if p["Name"] == package_name] == [version],
                                "Trivy builder overlay version mismatch")
                found = True
    require(found, "Trivy did not detect the expected runtime or builder components")
    print("Trivy exact image and expected component inventory verified; no reported vulnerabilities")


def main(path, target, image_id, kind):
    path = Path(path)
    require(0 < path.stat().st_size <= LIMIT, "Trivy report size invalid")
    validate(json.loads(path.read_bytes(), object_pairs_hook=unique), target, image_id, kind)


if __name__ == "__main__":
    try:
        main(*sys.argv[1:])
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as e:
        raise SystemExit(f"Trivy report qualification failed: {e}") from None
