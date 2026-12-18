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
FIELDS = ('Env', 'Cmd', 'Entrypoint', 'User', 'WorkingDir', 'Labels', 'ExposedPorts', 'StopSignal')
LIMIT = 1024 * 1024


def require(ok, message):
    if not ok:
        raise SystemExit(message)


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
    status = info.get('DriverStatus') or []
    require(type(status) is list and all(type(row) is list and len(row) == 2 for row in status),
            'invalid storage driver status')
    return 'containerd' if ['driver-type', 'io.containerd.snapshotter.v1'] in status else 'classic'


def bind(image, config_digest, config, arch, store):
    """Verify a loaded image against its exact config and return its reference."""
    reference = image.get('Id')
    wanted = config.get('config') or {}
    actual = image.get('Config') or {}
    require(DIGEST.fullmatch(str(reference)) and image.get('Os') == config.get('os') == 'linux' and
            image.get('Architecture') == config.get('architecture') == arch and
            image.get('RootFS', {}).get('Layers') == config.get('rootfs', {}).get('diff_ids') and
            all(actual.get(key) == wanted.get(key) for key in FIELDS if wanted.get(key) not in (None, '', [], {})) and
            (reference == config_digest if store == 'classic' else store == 'containerd'),
            'loaded image differs from the verified load archive')
    return reference


def docker_json(*args):
    out = subprocess.run(['docker', *args, '--format', '{{json .}}'], check=True, capture_output=True,
                         timeout=60).stdout
    return json.loads(out)


def main(archive, tag, arch, expected):
    require(DIGEST.fullmatch(expected) and arch in ('amd64', 'arm64'), 'invalid request')
    config_digest, config = archive_config(Path(archive))
    require(config_digest == expected, 'load archive config differs from the verified candidate')
    store = image_store(docker_json('info'))
    print(bind(docker_json('image', 'inspect', tag), config_digest, config, arch, store))


if __name__ == '__main__':
    require(len(sys.argv) == 5, 'usage: loaded-image.py ARCHIVE TAG ARCH EXPECTED_CONFIG')
    main(*sys.argv[1:])
