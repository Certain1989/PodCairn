#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Inventory ordinary guest capability; never execute a candidate or grant admission.

This only establishes availability, not protection. No VM is created, no host
permissions changed, no network/credential values collected. A separately
reviewed actual containment experiment is required even if every capability
is available.
"""
import argparse
import fcntl
import json
import os
from pathlib import Path
import platform
import re
import shutil
import stat
import subprocess

MACHINES = {'amd64': 'x86_64', 'arm64': 'aarch64'}
PACKAGES = {'amd64': ('qemu-system-x86', 'qemu-system-common', 'qemu-utils'),
            'arm64': ('qemu-system-arm', 'qemu-system-common', 'qemu-utils')}


def kvm_status(path=Path('/dev/kvm')):
    try:
        info = path.lstat()
    except FileNotFoundError:
        return 'absent'
    if not stat.S_ISCHR(info.st_mode):
        return 'unexpected-device'
    try:
        fd = os.open(path, os.O_RDWR | os.O_CLOEXEC | os.O_NOFOLLOW)
        try:
            # Linux KVM_GET_API_VERSION: does not create a VM.
            return 'api-12' if fcntl.ioctl(fd, 0xAE00, 0) == 12 else 'unexpected-api'
        finally:
            os.close(fd)
    except OSError:
        return 'unavailable'


def installed(package):
    p = subprocess.run(['/usr/bin/dpkg-query', '-W', '-f=${db:Status-Abbrev}\t${Version}', package],
                       env={'LC_ALL': 'C', 'PATH': '/usr/bin:/bin'}, capture_output=True,
                       text=True, timeout=10, check=False)
    match = re.fullmatch(r'ii \t([A-Za-z0-9.+:~\-]{1,128})', p.stdout)
    return match[1] if p.returncode == 0 and match else None


def collect(arch, revision, tree, run, attempt):
    if (platform.machine() != MACHINES[arch] or not re.fullmatch(r'[0-9a-f]{40}', revision) or
            not re.fullmatch(r'[0-9a-f]{40}', tree) or
            not all(re.fullmatch(r'[1-9][0-9]{0,19}', v) for v in (run, attempt))):
        raise ValueError('invalid native preflight context')
    # Only boolean availability, never untrusted path/env or arbitrary command
    # output. Package metadata is bounded to known names and version syntax.
    emulator = 'qemu-system-' + MACHINES[arch]
    tools = {name: shutil.which(name, path='/usr/sbin:/usr/bin:/sbin:/bin') is not None
             for name in (emulator, 'systemd-run', 'unshare', 'setpriv', 'cpio', 'gzip')}
    return {'format': 1, 'kind': 'outer-boundary-availability', 'admission': 'not-qualified',
            'candidate_execution': 'not-run', 'containment': 'unverified', 'architecture': arch,
            'revision': revision, 'tree': tree, 'run_id': run, 'run_attempt': attempt,
            'kvm': kvm_status(), 'tools': tools,
            'installed_packages': {name: installed(name) for name in PACKAGES[arch]}}


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch', choices=tuple(MACHINES))
    p.add_argument('revision'); p.add_argument('tree'); p.add_argument('run'); p.add_argument('attempt')
    p.add_argument('output', type=Path)
    a = p.parse_args()
    with a.output.open('x') as out:
        json.dump(collect(a.arch, a.revision, a.tree, a.run, a.attempt), out, sort_keys=True)
        out.write('\n')
