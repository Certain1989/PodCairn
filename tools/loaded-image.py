#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Print the daemon reference of a just-loaded image after binding its content.

The classic Docker image store identifies an image by its config digest. The
containerd image store (the Docker 29 default) reports the digest of the
manifest it records instead. Either way, bind the loaded image to the exact
config in the verified load archive: platform, DiffIDs and runtime config.
"""
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys
import tarfile

DIGEST = re.compile(r'sha256:[0-9a-f]{64}\Z')
FIELD = re.compile(r'[A-Za-z]{1,40}\Z')
LIMIT = 1024 * 1024
EMPTY = (None, '', [], {}, False)


def require(ok, message):
    if not ok:
        raise ValueError(message)


def archive_config(path):
    """Return the config digest and decoded config named by a docker-save archive."""
    with tarfile.open(path, mode='r:') as tar:
        manifest = tar.extractfile('manifest.json')
        require(manifest is not None, 'load archive has no manifest')
        rows = json.loads(manifest.read(LIMIT))
        require(type(rows) is list and len(rows) == 1 and type(rows[0].get('Config')) is str,
                'load archive must hold exactly one image')
        member = tar.getmember(rows[0]['Config'])
        require(member.isfile() and member.size <= LIMIT, 'invalid load archive config')
        raw = tar.extractfile(member).read()
    return 'sha256:' + hashlib.sha256(raw).hexdigest(), json.loads(raw)


def image_store(info):
    """Classify a supported daemon image store, refusing anything else."""
    status = info.get('DriverStatus') or []
    require(type(status) is list and all(type(row) is list and len(row) == 2 for row in status),
            'invalid storage driver status')
    if ['driver-type', 'io.containerd.snapshotter.v1'] in status:
        require(info.get('Driver') == 'overlayfs', 'unsupported containerd image store snapshotter')
        return 'containerd'
    require(info.get('Driver') == 'overlay2', 'unsupported classic image store driver')
    return 'classic'


def config_differences(actual, wanted):
    """Name every execution config field that differs, absent and empty alike.

    A field the verified config does not set must be absent or empty in the
    daemon's view, so nothing can be added to how a container starts.
    """
    require(type(actual) is dict and type(wanted) is dict, 'invalid image runtime config')
    norm = lambda value: None if value in EMPTY else value
    differ = sorted(key for key in set(actual) | set(wanted) if norm(actual.get(key)) != norm(wanted.get(key)))
    return [key if FIELD.fullmatch(str(key)) else 'unnamed' for key in differ]


def bind(image, config_digest, config, arch, store):
    """Verify a loaded image against its exact config and return its immutable ID.

    The classic store identifies an image by its config digest. The containerd
    image store (the Docker 29 default) reports the digest of the manifest it
    records instead; then the platform, DiffIDs and complete config bind it.
    """
    reference = image.get('Id')
    require(DIGEST.fullmatch(str(reference)) and DIGEST.fullmatch(str(config_digest)) and
            (store == 'containerd' or (store == 'classic' and reference == config_digest)),
            'loaded image identity differs from the verified load archive')
    require(image.get('Os') == config.get('os') == 'linux' and
            image.get('Architecture') == config.get('architecture') == arch and
            image.get('RootFS', {}).get('Layers') == config.get('rootfs', {}).get('diff_ids'),
            'loaded image platform or layers differ from the verified load archive')
    differ = config_differences(image.get('Config') or {}, config.get('config') or {})
    require(not differ, 'loaded image config differs from the verified load archive: ' + ','.join(differ))
    return reference


def docker_json(*args):
    out = subprocess.run(['docker', *args, '--format', '{{json .}}'], check=True, capture_output=True,
                         timeout=60).stdout
    return json.loads(out)


def main(archive, tag, arch, expected):
    try:
        print(loaded(archive, tag, arch, expected))
    except ValueError as error:
        raise SystemExit(str(error)) from None


def loaded(archive, tag, arch, expected):
    require(DIGEST.fullmatch(expected) and arch in ('amd64', 'arm64'), 'invalid request')
    config_digest, config = archive_config(Path(archive))
    require(config_digest == expected, 'load archive config differs from the verified candidate')
    store = image_store(docker_json('info'))
    return bind(docker_json('image', 'inspect', tag), config_digest, config, arch, store)


if __name__ == '__main__':
    if len(sys.argv) != 5:
        raise SystemExit('usage: loaded-image.py ARCHIVE TAG ARCH EXPECTED_CONFIG')
    main(*sys.argv[1:])
