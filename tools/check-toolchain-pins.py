#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Check shared native/application toolchain and scanner pins without network access."""
from pathlib import Path
import re
import json
import sys

FILES = (
    "Dockerfile", ".github/workflows/validate.yaml",
    ".github/workflows/maintenance.yaml", "tools/decoder/qualify-native.sh",
    "tools/oci-transport.sh", "tools/go-vulndb.py", "tools/release-scan-evidence.py",
    "tools/debian-probe.sh", "tools/debian-inputs.json", "tools/native-trivy.sh", "tools/native-go-sdk.json",
)
BUILDKIT_PATHS = ("tools/decoder/qualify-native.sh", "tools/debian-probe.sh")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def values(pattern, text, label):
    found = re.findall(pattern, text, re.M)
    require(found, "missing " + label + " pin")
    return found


def check(sources):
    require(set(sources) == set(FILES), "toolchain pin source inventory mismatch")
    sdk = json.loads(sources['tools/native-go-sdk.json'])
    require(re.fullmatch(r'go[0-9]+\.[0-9]+\.[0-9]+', sdk['version']) and set(sdk['linux']) == {'amd64', 'arm64'}
            and all(re.fullmatch(r'[0-9a-f]{64}', value) for value in sdk['linux'].values()),
            'invalid official native Go SDK pin')
    go_version = sdk['version'][2:]
    workflow_versions = values(r"^\s*go-version: '([0-9]+\.[0-9]+\.[0-9]+)'$",
                                sources[".github/workflows/validate.yaml"], "validation Go")
    maintenance_versions = values(r"^\s*go-version: '([0-9]+\.[0-9]+\.[0-9]+)'$",
                                   sources[".github/workflows/maintenance.yaml"], "maintenance Go")
    debian_versions = values(r'go env GOVERSION\)"\s*=\s*go([0-9]+\.[0-9]+\.[0-9]+)',
                             sources["Dockerfile"], "Debian Go builder")
    debian_spec = json.loads(sources["tools/debian-inputs.json"])
    go_images = [name for name in debian_spec['images'] if name.startswith('docker.io/library/golang:')]
    require(go_images == ['docker.io/library/golang:' + go_version + '-trixie'],
            "Debian Go base and SDK versions diverge")
    require(set(workflow_versions + maintenance_versions + debian_versions) == {go_version},
            "Go workflow, builder and SDK versions diverge")

    buildkit = {}
    for path in BUILDKIT_PATHS:
        refs = values(r"moby/buildkit:(v[0-9]+\.[0-9]+\.[0-9]+)@(sha256:[a-f0-9]{64})",
                      sources[path], "BuildKit")
        buildkit[path] = set(refs)
    require(all(len(refs) == 1 for refs in buildkit.values())
            and len(set.union(*buildkit.values())) == 1,
            "BuildKit tag and digest consumers diverge")

    go_scanners = values(r"govulncheck@(v[0-9]+\.[0-9]+\.[0-9]+)",
                         sources[".github/workflows/validate.yaml"], "govulncheck")
    go_receipt = values(r'^SCANNER = "(v[0-9]+\.[0-9]+\.[0-9]+)"$',
                        sources["tools/go-vulndb.py"], "Go scanner receipt")
    release_go_receipt = values(r'go_scanner.*?== "(v[0-9]+\.[0-9]+\.[0-9]+)"',
                                sources["tools/release-scan-evidence.py"], "release Go scanner receipt")
    require(set(go_scanners + go_receipt + release_go_receipt) == {go_scanners[0]},
            "govulncheck and receipt versions diverge")
    trivy_versions = values(r"trivy/releases/download/(v[0-9]+\.[0-9]+\.[0-9]+)/",
                            sources["tools/native-trivy.sh"], "Trivy")
    release_trivy_receipt = values(r'image_scanner.*== "(v[0-9]+\.[0-9]+\.[0-9]+)"',
                                   sources["tools/release-scan-evidence.py"], "release Trivy receipt")
    debian_trivy = values(r"trivy/releases/download/(v[0-9]+\.[0-9]+\.[0-9]+)/",
                           sources["tools/debian-probe.sh"], "Debian Trivy")
    require(set(trivy_versions + release_trivy_receipt + debian_trivy) == {trivy_versions[0]},
            "Trivy and receipt versions diverge")
    return {"go": go_version, "buildkit": next(iter(set.union(*buildkit.values()))),
            "govulncheck": go_scanners[0], "trivy": trivy_versions[0]}


def check_tree(root=Path(__file__).resolve().parents[1]):
    result = check({path: (root / path).read_text(encoding="utf-8") for path in FILES})
    print("Shared Go, BuildKit and scanner pins agree: "
          + ", ".join(f"{key}={value}" for key, value in result.items()))
    return result


if __name__ == "__main__":
    try:
        check_tree(Path(sys.argv[1]) if len(sys.argv) > 1 else Path(__file__).resolve().parents[1])
    except (OSError, ValueError, AttributeError) as error:
        print("Toolchain pin consistency failed: " + str(error), file=sys.stderr)
        raise SystemExit(1) from None
