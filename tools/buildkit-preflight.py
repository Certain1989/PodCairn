#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bounded normal-access diagnostic for an exact multi-platform builder image."""
import hashlib
import json
import os
import platform
import re
import subprocess
import sys

DIGEST = re.compile(r"sha256:[0-9a-f]{64}\Z")
INDEX_TYPES = {"application/vnd.oci.image.index.v1+json",
               "application/vnd.docker.distribution.manifest.list.v2+json"}
MANIFEST_TYPES = {"application/vnd.oci.image.manifest.v1+json",
                  "application/vnd.docker.distribution.manifest.v2+json"}


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def failure_category(data):
    message = data.lower()
    if any(x in message for x in (b"toomanyrequests", b"too many requests", b"too many failed login", b"429 too many requests", b"status: 429", b"rate limit")):
        return "registry throttling"
    if any(x in message for x in (b"unauthorized", b"incorrect username", b"authentication required", b"pull access denied", b"401 unauthorized", b"403 forbidden")):
        return "registry authorization"
    if any(x in message for x in (b"no such host", b"could not resolve", b"temporary failure in name resolution", b"lookup ")):
        return "DNS"
    if any(x in message for x in (b"tls", b"x509", b"certificate")):
        return "TLS"
    if any(x in message for x in (b"manifest unknown", b"not found", b"404 not found")):
        return "not found"
    if any(x in message for x in (b"digest mismatch", b"unexpected digest", b"verification failed")):
        return "digest verification"
    return "unclassified Docker error"


def docker(stage, args, timeout):
    try:
        result = subprocess.run(["docker", *args], capture_output=True, timeout=timeout, check=False)
    except subprocess.TimeoutExpired:
        raise ValueError(f"{stage}: timeout") from None
    if result.returncode:
        # Never publish registry responses or client configuration contents.
        raise ValueError(f"{stage}: {failure_category(result.stderr + result.stdout)}")
    return result.stdout


def manifest(raw, expected, size=None):
    # Some CLI versions add a final newline when rendering raw JSON. Only
    # accept bytes whose digest (and descriptor size, if present) match.
    candidates = [raw]
    if raw.endswith(b"\n"):
        candidates.append(raw[:-1])
    for data in candidates:
        if "sha256:" + hashlib.sha256(data).hexdigest() == expected and (size is None or len(data) == size):
            value = json.loads(data)
            require(isinstance(value, dict) and value.get("schemaVersion") == 2, "unsupported manifest schema")
            return value
    raise ValueError("manifest digest or size mismatch")


def descriptor(value):
    require(isinstance(value, dict) and isinstance(value.get("digest"), str)
            and DIGEST.fullmatch(value["digest"]) and type(value.get("size")) is int
            and value["size"] > 0, "invalid OCI descriptor")
    return value["digest"], value["size"]


def verify(image, arch, run=docker):
    match = re.fullmatch(r"(moby/buildkit):v[0-9]+\.[0-9]+\.[0-9]+@(sha256:[0-9a-f]{64})", image)
    require(match and arch in ("amd64", "arm64"), "expected pinned BuildKit image and architecture")
    repo, index_digest = match.groups()
    index = manifest(run("index", ["buildx", "imagetools", "inspect", "--raw", image], 30), index_digest)
    require(index.get("mediaType") in INDEX_TYPES, "expected multi-platform index")
    entries = index.get("manifests", [])
    require(isinstance(entries, list), "invalid index")
    selected = [entry for entry in entries if isinstance(entry, dict)
                and isinstance(entry.get("platform"), dict)
                and entry["platform"].get("os") == "linux"
                and entry["platform"].get("architecture") == arch]
    require(len(selected) == 1, "missing or ambiguous native platform")
    digest, size = descriptor(selected[0])
    require(selected[0].get("mediaType") in MANIFEST_TYPES, "unsupported platform manifest type")
    native = manifest(run("platform manifest", ["buildx", "imagetools", "inspect", "--raw", f"{repo}@{digest}"], 30), digest, size)
    require(native.get("mediaType") == selected[0]["mediaType"], "platform manifest type mismatch")
    config, _ = descriptor(native.get("config"))
    layers = native.get("layers")
    require(isinstance(layers, list) and layers, "missing image layers")
    for layer in layers:
        descriptor(layer)
    # Normal Docker pull uses the existing client and daemon trust settings,
    # validates the manifest and content digests, and fetches native blobs.
    run("image pull", ["pull", "--platform", f"linux/{arch}", image], 90)
    result = json.loads(run("local image identity", ["image", "inspect", "--format", "{{json .}}", image], 15))
    require(result.get("Id") == config and result.get("Os") == "linux" and result.get("Architecture") == arch,
            "pulled image config or platform mismatch")
    diff_ids = result.get("RootFS", {}).get("Layers", [])
    require(isinstance(diff_ids, list) and len(diff_ids) == len(layers)
            and all(isinstance(item, str) and DIGEST.fullmatch(item) for item in diff_ids), "pulled image layer inventory mismatch")
    print(f"BuildKit input verified: index={index_digest} platform={digest} config={config} layers={len(layers)} arch={arch}")


def main():
    try:
        require(len(sys.argv) == 3, "usage: buildkit-preflight.py IMAGE ARCH")
        image, arch = sys.argv[1:]
        require({"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine()) == arch, "native runner architecture mismatch")
        configured = os.environ.get("DOCKER_CONFIG")
        default = os.path.join(os.path.expanduser("~"), ".docker")
        different = bool(configured and os.path.abspath(configured) != os.path.abspath(default))
        print(f"Docker client configuration differs from HOME default: {'yes' if different else 'no'}", flush=True)
        verify(image, arch)
    except (ValueError, OSError, TypeError, KeyError, AttributeError) as error:
        # JSON parsing and OS errors may carry arbitrary source data; report
        # only their types, and our controlled ValueError messages.
        message = str(error) if type(error) is ValueError else type(error).__name__
        print(f"BuildKit input preflight failed: {message}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
