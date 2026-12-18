#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Stage the pinned upstream Go SDK for a read-only native build mount."""
import argparse
import hashlib
import json
from pathlib import Path, PurePosixPath
import re
import resource
import shutil
import stat
import subprocess
import tarfile
import tempfile

LOCK = Path(__file__).with_name('native-go-sdk.json')
ARCHES = ('amd64', 'arm64')
MAX_ARCHIVE = 100 * 1024 * 1024
MAX_EXPANDED = 400 * 1024 * 1024
MAX_FILES = 32_000


def require(ok, message):
    if not ok:
        raise ValueError(message)


def locked_sdk(arch):
    require(arch in ARCHES, 'unknown native Go architecture')
    lock = json.loads(LOCK.read_bytes())
    version, digest = lock['version'], lock['linux'][arch]
    require(set(lock) == {'version', 'linux'} and set(lock['linux']) == set(ARCHES)
            and re.fullmatch(r'go[0-9]+\.[0-9]+\.[0-9]+', version) and re.fullmatch(r'[0-9a-f]{64}', digest),
            'invalid upstream Go SDK lock')
    return version, digest


def stage(archive, destination, arch):
    version, digest = locked_sdk(arch)
    st = archive.lstat()
    require(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and 0 < st.st_size <= MAX_ARCHIVE,
            'invalid Go SDK archive type or size')
    with archive.open('rb') as raw:
        require(hashlib.file_digest(raw, 'sha256').hexdigest() == digest,
                'Go SDK archive differs from official lock')
        raw.seek(0)
        destination.mkdir(mode=0o700)
        try:
            seen, total = set(), 0
            with tarfile.open(fileobj=raw, mode='r|gz') as package:
                for member in package:
                    path = PurePosixPath(member.name)
                    total += member.size
                    require(len(seen) < MAX_FILES and total <= MAX_EXPANDED
                            and path.parts and path.parts[0] == 'go' and '..' not in path.parts
                            and path.as_posix() == member.name.rstrip('/') and member.name not in seen
                            and not member.linkname and (member.isdir() or member.isreg())
                            and not member.mode & 0o7022,
                            'unsafe or oversized Go SDK archive member')
                    seen.add(member.name)
                    package.extract(member, path=destination, filter='data')
            root = destination/'go'
            require((root/'VERSION').read_text(encoding='ascii').splitlines()[0] == version and
                    (root/'bin/go').is_file(), 'Go SDK executable or version is missing')
            destination.chmod(0o555)
            return {'version': version, 'architecture': arch, 'archive': 'sha256:' + digest,
                    'files': len(seen), 'expanded_bytes': total}
        except BaseException:
            shutil.rmtree(destination)
            raise


def acquire(destination, arch):
    version, _ = locked_sdk(arch)
    with tempfile.TemporaryDirectory(prefix='podcairn-go-sdk-', dir=destination.parent) as temp:
        archive = Path(temp)/'sdk.tar.gz'
        with archive.open('xb') as out:
            def bounds():
                resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
                resource.setrlimit(resource.RLIMIT_FSIZE, (MAX_ARCHIVE, MAX_ARCHIVE))
            subprocess.run(['/usr/bin/curl', '--disable', '--silent', '--fail', '--location',
                            '--proto', '=https', '--proto-redir', '=https', '--max-redirs', '4',
                            '--connect-timeout', '15', '--max-time', '180', '--max-filesize', str(MAX_ARCHIVE),
                            f'https://go.dev/dl/{version}.linux-{arch}.tar.gz'],
                           env={'PATH': '/usr/bin:/bin', 'LC_ALL': 'C'}, stdin=subprocess.DEVNULL,
                           stdout=out, stderr=subprocess.DEVNULL, check=True, timeout=185, preexec_fn=bounds)
        return stage(archive, destination, arch)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('arch', choices=ARCHES)
    parser.add_argument('destination', type=Path)
    parser.add_argument('--archive', type=Path)
    args = parser.parse_args()
    receipt = stage(args.archive, args.destination, args.arch) if args.archive else acquire(args.destination, args.arch)
    print(json.dumps(receipt, sort_keys=True))


if __name__ == '__main__':
    main()
