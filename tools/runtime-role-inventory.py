#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Read-only inventory of fixed native provisioning and runtime test roles.

Observed installed identities are not authenticated package closure or security
admission. Do not start a service, contact its socket, execute any listed
binary, read arbitrary process data, or infer protection from availability.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import stat
import subprocess

PATH = '/usr/sbin:/usr/bin:/sbin:/bin'
ENV = {'LC_ALL': 'C', 'PATH': PATH, 'GOTOOLCHAIN': 'local', 'GOPROXY': 'off', 'GOWORK': 'off'}
ARCHES = {'amd64': 'x86_64', 'arm64': 'aarch64'}
ROLES = {'bootstrap': ('mmdebstrap', 'debootstrap', 'apt-get', 'dpkg', 'dpkg-deb', 'gpgv'),
         'isolation': ('bwrap', 'unshare', 'setpriv', 'systemd-run', 'chroot'),
         'compiler': ('gcc', 'ld', 'make', 'nasm'),
         'inspection': ('python3', 'readelf', 'skopeo'),
         'runtime': ('docker', 'dockerd', 'containerd', 'containerd-shim-runc-v2', 'runc',
                     'docker-proxy', 'docker-init', 'iptables', 'ip6tables', 'nft')}
RUNTIME_PACKAGES = ('libseccomp2', 'libc6', 'libcap2', 'libapparmor1', 'uidmap', 'fuse-overlayfs')
GO_RUNTIME = frozenset(('docker', 'dockerd', 'containerd', 'containerd-shim-runc-v2', 'runc', 'docker-proxy'))
VERSION = re.compile(r'[A-Za-z0-9.+:~_-]{1,128}\Z')
PACKAGE = re.compile(r'[a-z0-9][a-z0-9+.-]{0,127}(?::[a-z0-9-]{1,32})?\Z')
MODULE = re.compile(r'[A-Za-z0-9][A-Za-z0-9._~+/-]{0,255}\Z')
MAX_BINARY = 256 * 1024 * 1024


def require(ok, message):
    if not ok:
        raise ValueError(message)


def command(args, limit=2 * 1024 * 1024):
    p = subprocess.run(args, env=ENV, capture_output=True, timeout=30, check=False)
    require(len(p.stdout) <= limit and len(p.stderr) <= limit, 'oversize role observation')
    return p.stdout.decode('utf-8') if p.returncode == 0 else None


def hash_regular(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC)
    with os.fdopen(fd, 'rb') as stream:
        before = os.fstat(stream.fileno())
        require(stat.S_ISREG(before.st_mode) and 0 < before.st_size <= MAX_BINARY, 'invalid role file')
        digest = hashlib.sha256()
        remaining = before.st_size
        while remaining:
            block = stream.read(min(1024 * 1024, remaining))
            require(block, 'truncated role file')
            digest.update(block)
            remaining -= len(block)
        require(not stream.read(1), 'role file grew')
        after = os.fstat(stream.fileno())
        require((before.st_dev, before.st_ino, before.st_size, before.st_mtime_ns, before.st_ctime_ns) ==
                (after.st_dev, after.st_ino, after.st_size, after.st_mtime_ns, after.st_ctime_ns), 'role file changed')
    return {'sha256': digest.hexdigest(), 'size': before.st_size}


def owner(path):
    text = command(['/usr/bin/dpkg-query', '-S', str(path)])
    if text is None:
        return None
    # Do not silently select one package if the actual owning path is ambiguous.
    lines = text.splitlines()
    if len(lines) != 1 or not lines[0].endswith(': ' + str(path)):
        return None
    package = lines[0].removesuffix(': ' + str(path))
    if not PACKAGE.fullmatch(package):
        return None
    return package_record(package)


def package_record(package):
    require(PACKAGE.fullmatch(package), 'unexpected package name')
    text = command(['/usr/bin/dpkg-query', '-W', '-f=${db:Status-Abbrev}\t${binary:Package}\t${Version}\t${Architecture}\t${source:Package}\t${source:Version}', package])
    if text is None:
        return None
    fields = text.split('\t')
    if (len(fields) != 6 or fields[0] != 'ii ' or not PACKAGE.fullmatch(fields[1]) or
            not PACKAGE.fullmatch(fields[4]) or not all(VERSION.fullmatch(x) for x in (fields[2], fields[3], fields[5]))):
        return None
    return dict(zip(('package', 'version', 'architecture', 'source', 'source_version'), fields[1:], strict=True))


def module_identity(row):
    module, version = row.get('Path'), row.get('Version')
    require(type(module) is str and MODULE.fullmatch(module) and all(part not in ('', '.', '..') for part in module.split('/'))
            and type(version) is str and (VERSION.fullmatch(version) or version == '(devel)'), 'unexpected Go module identity')
    result = {'module': module, 'version': version}
    if row.get('Replace') is not None:
        # Do not emit local replacement paths; their provenance is unresolved.
        try:
            replacement = row['Replace']
            require(replacement.get('Version'), 'unversioned replacement')
            result['replacement'] = module_identity({k: replacement[k] for k in ('Path', 'Version')})
        except (ValueError, KeyError, TypeError, AttributeError):
            result['replacement'] = 'unresolved'
    return result


def go_metadata(text, arch):
    def unique(pairs):
        value = dict(pairs)
        require(len(value) == len(pairs), 'duplicate Go metadata key')
        return value
    info = json.loads(text, object_pairs_hook=unique)
    rows = info.get('Settings', [])
    require(type(rows) is list and len(rows) <= 1024, 'invalid Go build settings')
    settings = {}
    for row in rows:
        # runtime/debug.BuildSetting uses json omitempty. In particular,
        # an empty CGO flag is encoded without Value by modern Go versions.
        require(type(row) is dict and set(row) <= {'Key', 'Value'}
                and type(row.get('Key')) is str and bool(row['Key'])
                and type(row.get('Value', '')) is str, 'invalid Go build setting')
        require(row['Key'] not in settings, 'duplicate Go build setting')
        settings[row['Key']] = row.get('Value', '')
    require(settings.get('GOARCH') == arch and settings.get('GOOS') == 'linux', 'unexpected Go target')
    version = info['GoVersion']
    require(type(version) is str and re.fullmatch(r'go[0-9]+\.[0-9]+(?:\.[0-9]+)?(?:rc[0-9]+)?', version), 'unexpected Go toolchain')
    modules = [module_identity(x) for x in [info['Main'], *info.get('Deps', [])]]
    require(0 < len(modules) <= 1024 and len({x['module'] for x in modules}) == len(modules), 'invalid Go module inventory')
    return {'go_version': version, 'modules': sorted(modules, key=lambda x: x['module'])}


def elf_metadata(text):
    needed = re.findall(r'\(NEEDED\)\s+Shared library: \[([^\]]+)\]', text)
    require(len(needed) <= 128 and all(re.fullmatch(r'[A-Za-z0-9_+.-]{1,128}', n) for n in needed), 'invalid ELF dependency name')
    return {'needed': sorted(set(needed)), 'has_interpreter': 'Requesting program interpreter:' in text,
            'has_search_path': bool(re.search(r'\((?:RPATH|RUNPATH)\)', text))}


def observe(name, arch, go):
    path = shutil.which(name, path=PATH)
    if path is None:
        return {'status': 'absent'}
    target = Path(path).resolve(strict=True)
    require(target.parent in (Path('/usr/bin'), Path('/usr/sbin'), Path('/bin'), Path('/sbin')),
            'unexpected role executable location')
    result = {'status': 'observed', **hash_regular(target), 'package': owner(target)}
    # The package database may record an alias in a merged-/usr system.
    if result['package'] is None and target.parts[:2] == ('/', 'usr'):
        result['package'] = owner(Path('/').joinpath(*target.parts[2:]))
    result['elf'] = None
    try:
        headers = command(['/usr/bin/readelf', '-W', '-l', '-d', str(target)])
        if headers is not None:
            result['elf'] = elf_metadata(headers)
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        result['elf_error'] = type(exc).__name__
    if name in GO_RUNTIME:
        result['go'] = None
        if go is not None:
            try:
                text = command([str(go), 'version', '-m', '-json', str(target)])
                if text is not None:
                    result['go'] = go_metadata(text, arch)
            except (ValueError, TypeError, KeyError, AttributeError, OSError, subprocess.SubprocessError) as exc:
                result['go_error'] = type(exc).__name__
    require(hash_regular(target) == {k: result[k] for k in ('sha256', 'size')}, 'role bytes changed during inspection')
    return result


def seccomp_library(arch):
    # This is the distribution's fixed multiarch library candidate, not a
    # claim that an actual process resolved or loaded it. No ldd or runtime
    # execution: the linker's search environment and ABI remain unverified.
    triplet = {'amd64': 'x86_64-linux-gnu', 'arm64': 'aarch64-linux-gnu'}[arch]
    directory = Path('/usr/lib') / triplet
    candidate = directory / 'libseccomp.so.2'
    try:
        target = candidate.resolve(strict=True)
    except FileNotFoundError:
        return {'status': 'absent'}
    require(target.parent == directory and re.fullmatch(r'libseccomp\.so\.2(?:\.[0-9]+){0,3}', target.name),
            'unexpected seccomp library location')
    identity = hash_regular(target)
    package = owner(target)
    if package is None:
        package = owner(Path('/lib') / triplet / target.name)
    require(hash_regular(target) == identity and candidate.resolve(strict=True) == target,
            'seccomp library changed during inspection')
    return {'status': 'observed', **identity, 'package': package, 'loader_binding': 'unverified'}


def service_identity(service, binary):
    # Observe only the fixed service's executable identity. Never emit PID,
    # command line, environment, paths, or contact the runtime socket.
    try:
        pid = command(['/usr/bin/systemctl', 'show', '-p', 'MainPID', '--value', service])
        if pid is None or not re.fullmatch(r'[0-9]{1,10}\n?', pid):
            return 'unverified'
        if int(pid) == 0:
            return 'not-running'
        path = shutil.which(binary, path=PATH)
        if path is None:
            return 'unverified'
        active, installed = os.stat('/proc/' + pid.strip() + '/exe'), os.stat(path)
        return 'matches-installed' if (active.st_dev, active.st_ino) == (installed.st_dev, installed.st_ino) else 'different'
    except (OSError, ValueError, subprocess.SubprocessError):
        return 'unverified'


def collect(arch, revision, tree, run, attempt, go):
    require(platform.machine() == ARCHES[arch] and all(re.fullmatch(r'[a-f0-9]{40}', x) for x in (revision, tree))
            and all(re.fullmatch(r'[1-9][0-9]{0,19}', x) for x in (run, attempt)), 'invalid role inventory context')
    result = {'format': 1, 'kind': 'installed-role-observations', 'architecture': arch,
              'revision': revision, 'tree': tree, 'run_id': run, 'run_attempt': attempt,
              'admission': 'not-qualified', 'candidate_execution': 'not-run', 'closure': 'unverified', 'roles': {},
              'runtime_package_observations': {}, 'runtime_library_observations': {},
              'runtime_service_observations': {}}
    for role, names in ROLES.items():
        result['roles'][role] = {}
        for name in names:
            try:
                result['roles'][role][name] = observe(name, arch, go)
            except (ValueError, TypeError, KeyError, AttributeError, OSError, subprocess.SubprocessError) as exc:
                result['roles'][role][name] = {'status': 'unresolved', 'error': type(exc).__name__}
    for package in RUNTIME_PACKAGES:
        try:
            result['runtime_package_observations'][package] = package_record(package)
        except (ValueError, OSError, subprocess.SubprocessError):
            result['runtime_package_observations'][package] = None
    try:
        result['runtime_library_observations']['libseccomp.so.2'] = seccomp_library(arch)
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        result['runtime_library_observations']['libseccomp.so.2'] = {'status': 'unresolved', 'error': type(exc).__name__}
    for service, binary in (('docker.service', 'dockerd'), ('containerd.service', 'containerd')):
        result['runtime_service_observations'][service] = service_identity(service, binary)
    return result


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch', choices=ARCHES); p.add_argument('revision'); p.add_argument('tree')
    p.add_argument('run'); p.add_argument('attempt'); p.add_argument('output', type=Path)
    p.add_argument('--go', type=Path)
    a = p.parse_args()
    result = collect(a.arch, a.revision, a.tree, a.run, a.attempt, a.go)
    with a.output.open('x') as out:
        json.dump(result, out, sort_keys=True, indent=2)
        out.write('\n')
