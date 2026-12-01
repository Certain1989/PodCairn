"""Read the exact, architecture-specific Alpine builder overlay lock."""
from pathlib import Path
import re
import json
import sys

ARCHES = ("x86_64", "aarch64")


def parse(text):
    pins = {arch: {} for arch in ARCHES}
    for line in text.splitlines():
        fields = line.split()
        if len(fields) != 4:
            raise ValueError("invalid builder APK lock row")
        arch, digest, name, version = fields
        if (arch not in pins or not re.fullmatch(r"[a-f0-9]{64}", digest)
                or not re.fullmatch(r"[a-z0-9][a-z0-9_-]*", name)
                or not re.fullmatch(r"[0-9][0-9a-z.]*-r[0-9]+", version)
                or name in pins[arch]):
            raise ValueError("invalid or duplicate builder APK pin")
        pins[arch][name] = (version, digest)
    versions = [{name: version for name, (version, _) in pins[arch].items()} for arch in ARCHES]
    if not versions[0] or versions[0] != versions[1]:
        raise ValueError("builder APK versions diverge across architectures")
    return pins


def versions(root=Path(__file__).parent):
    pins = parse((root / "builder-apks.lock").read_text(encoding="ascii"))
    return {name: version for name, (version, _) in pins[ARCHES[0]].items()}


def ca_version(overlay):
    values = re.findall(r"^ca_version=([0-9]+-r[0-9]+)$", overlay, re.M)
    if len(values) != 1:
        raise ValueError("missing or inconsistent CA version")
    return values[0]


def expected(root=Path(__file__).parent):
    ca = ca_version((root / "patch-builder.sh").read_text())
    return {**versions(root), "ca-certificates": ca, "ca-certificates-bundle": ca}


def check_sbom(path):
    obj = json.loads(path.read_text())
    components = obj["components"]
    for name, version in expected().items():
        actual = [p.get("version") for p in components if p.get("name") == name]
        if actual != [version]:
            raise ValueError(f"builder SBOM package identity mismatch: {name}")


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] != "check-sbom":
        raise SystemExit("usage: builder_pins.py check-sbom SBOM")
    check_sbom(Path(sys.argv[2]))
