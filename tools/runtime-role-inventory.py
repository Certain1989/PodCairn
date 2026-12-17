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
import pwd
import resource
import struct
import tempfile
import re
import shutil
import stat
import subprocess

PATH = '/usr/sbin:/usr/bin:/sbin:/bin'
ENV = {'LC_ALL': 'C', 'PATH': PATH, 'GOTOOLCHAIN': 'local', 'GOPROXY': 'off', 'GOWORK': 'off'}
ARCHES = {'amd64': 'x86_64', 'arm64': 'aarch64'}
HOSTED_LABELS = {'amd64': 'ubuntu-24.04', 'arm64': 'ubuntu-24.04-arm'}
HOSTED_ARCHES = {'amd64': 'X64', 'arm64': 'ARM64'}
ROLES = {'bootstrap': ('mmdebstrap', 'debootstrap', 'apt-get', 'apt-cache', 'dpkg', 'dpkg-deb',
                       'dpkg-query', 'gpgv', 'apt-helper', 'newuidmap', 'newgidmap', 'getsubids'),
         'isolation': ('bwrap', 'unshare', 'setpriv', 'systemd-run', 'chroot', 'systemctl', 'systemd', 'sudo'),
         'control': ('bash', 'sh', 'perl', 'curl', 'tar', 'gpg', 'mkdir', 'cp', 'chown', 'chmod', 'rm', 'true', 'ldconfig'),
         'compiler': ('gcc', 'ld', 'make', 'nasm'),
         'support': ('sudo_logsrvd', 'sudo_sendlog', 'sudoers.so', 'dpkg-source'),
         'inspection': ('python3', 'readelf', 'skopeo'),
         'runtime': ('docker', 'dockerd', 'containerd', 'containerd-shim-runc-v2', 'runc',
                     'docker-proxy', 'docker-init', 'ctr', 'iptables', 'ip6tables', 'nft',
                     'pigz', 'xz', 'modprobe', 'mount', 'umount')}
RUNTIME_PACKAGES = ('libseccomp2', 'libc6', 'libcap2', 'libapparmor1', 'uidmap', 'fuse-overlayfs')
GO_RUNTIME = frozenset(('docker', 'dockerd', 'containerd', 'containerd-shim-runc-v2', 'runc', 'docker-proxy', 'ctr', 'skopeo'))
VERSION = re.compile(r'[A-Za-z0-9.+:~_-]{1,128}\Z')
PACKAGE = re.compile(r'[a-z0-9][a-z0-9+.-]{0,127}(?::[a-z0-9-]{1,32})?\Z')
MODULE = re.compile(r'[A-Za-z0-9][A-Za-z0-9._~+/-]{0,255}\Z')
MAX_BINARY = 256 * 1024 * 1024
MAX_LIBRARIES = 128
TRIPLETS = {'amd64': 'x86_64-linux-gnu', 'arm64': 'aarch64-linux-gnu'}
INTERPRETERS = {'amd64': '/lib64/ld-linux-x86-64.so.2',
                'arm64': '/lib/ld-linux-aarch64.so.1'}
LIBRARY = re.compile(r'[A-Za-z0-9_+.-]{1,128}\Z')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def command(args, limit=2 * 1024 * 1024):
    def limits():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (limit, limit))
    with tempfile.TemporaryFile() as stdout, tempfile.TemporaryFile() as stderr:
        p = subprocess.run(args, env=ENV, stdout=stdout, stderr=stderr, timeout=30,
                           check=False, preexec_fn=limits)
        require(max(stdout.tell(), stderr.tell()) < limit, 'oversize role observation')
        stdout.seek(0)
        return stdout.read(limit).decode('utf-8') if p.returncode == 0 else None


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


class GoMetadataError(ValueError):
    """Fixed reason codes only; never include arbitrary build-info strings."""


def metadata_require(ok, reason):
    if not ok:
        raise GoMetadataError(reason)


def module_identity(row):
    metadata_require(type(row) is dict, 'invalid-module-row')
    module, version = row.get('Path'), row.get('Version')
    metadata_require(type(module) is str and MODULE.fullmatch(module) and all(part not in ('', '.', '..') for part in module.split('/')),
                     'invalid-module-path')
    metadata_require(type(version) is str and (VERSION.fullmatch(version) or version == '(devel)'),
                     'invalid-module-version')
    result = {'module': module, 'version': version}
    if row.get('Replace') is not None:
        # Do not emit local replacement paths; their provenance is unresolved.
        try:
            replacement = row['Replace']
            metadata_require(type(replacement) is dict and replacement.get('Version'), 'unversioned-replacement')
            result['replacement'] = module_identity({k: replacement[k] for k in ('Path', 'Version')})
        except (ValueError, KeyError, TypeError, AttributeError):
            result['replacement'] = 'unresolved'
    return result


def go_metadata(text, arch):
    def unique(pairs):
        value = dict(pairs)
        metadata_require(len(value) == len(pairs), 'duplicate-json-key')
        return value
    try:
        info = json.loads(text, object_pairs_hook=unique)
    except GoMetadataError:
        raise
    except (ValueError, RecursionError):
        raise GoMetadataError('invalid-json') from None
    metadata_require(type(info) is dict, 'invalid-json-object')
    rows = info.get('Settings', [])
    metadata_require(type(rows) is list and len(rows) <= 1024, 'invalid-settings-inventory')
    settings = {}
    for row in rows:
        # runtime/debug.BuildSetting uses json omitempty. In particular,
        # an empty CGO flag is encoded without Value by modern Go versions.
        metadata_require(type(row) is dict and set(row) <= {'Key', 'Value'}
                         and type(row.get('Key')) is str and bool(row['Key'])
                         and type(row.get('Value', '')) is str, 'invalid-build-setting')
        metadata_require(row['Key'] not in settings, 'duplicate-build-setting')
        settings[row['Key']] = row.get('Value', '')
    metadata_require(settings.get('GOARCH') == arch and settings.get('GOOS') == 'linux', 'unexpected-target')
    version = info.get('GoVersion')
    metadata_require(type(version) is str and re.fullmatch(r'go[0-9]+\.[0-9]+(?:\.[0-9]+)?(?:rc[0-9]+)?', version),
                     'invalid-toolchain-version')
    main, deps = info.get('Main'), info.get('Deps', [])
    metadata_require(type(main) is dict and bool(main), 'missing-main-module')
    metadata_require(type(deps) is list and len(deps) < 1024, 'invalid-dependency-inventory')
    modules = [module_identity(x) for x in [main, *deps]]
    metadata_require(len({x['module'] for x in modules}) == len(modules), 'duplicate-module-identity')
    return {'go_version': version, 'modules': sorted(modules, key=lambda x: x['module'])}


def observe_go_metadata(raw, arch):
    """Retain exact input identity and bounded reason, not raw build settings."""
    metadata_require(type(raw) is bytes and 0 < len(raw) <= 2 * 1024 * 1024, 'invalid-metadata-size')
    evidence = {'sha256': hashlib.sha256(raw).hexdigest(), 'bytes': len(raw)}
    try:
        return go_metadata(raw, arch), evidence
    except GoMetadataError as exc:
        return None, {**evidence, 'reason': str(exc)}


def go_source_observations(raw):
    """Sanitized source correlation fields, never a proof of source provenance."""
    result = {'status': 'unverified', 'module_rows': 0, 'valid_module_rows': 0}
    try:
        def unique(pairs):
            value = dict(pairs)
            if len(value) != len(pairs):
                raise ValueError('duplicate metadata')
            return value
        info = json.loads(raw, object_pairs_hook=unique)
        require(type(info) is dict, 'invalid metadata object')
        rows = info.get('Settings', [])
        require(type(rows) is list and len(rows) <= 1024, 'invalid settings')
        settings = {}
        for row in rows:
            require(type(row) is dict and type(row.get('Key')) is str and
                    row['Key'] not in settings, 'invalid setting identity')
            settings[row['Key']] = row.get('Value', '')
        for field, regex in (('vcs.revision', r'[0-9a-f]{40}|[0-9a-f]{64}'),
                             ('vcs.modified', r'true|false'), ('CGO_ENABLED', r'0|1'),
                             ('GOOS', r'linux'), ('GOARCH', r'amd64|arm64')):
            value = settings.get(field)
            if type(value) is str and re.fullmatch(regex, value):
                result[field] = value
        path = info.get('Path')
        if type(path) is str and MODULE.fullmatch(path) and '.' in path.split('/')[0] and all(
                part not in ('', '.', '..') for part in path.split('/')):
            result['package_path'] = path
        version = info.get('GoVersion')
        if type(version) is str and re.fullmatch(r'go[0-9]+\.[0-9]+(?:\.[0-9]+)?(?:rc[0-9]+)?', version):
            result['go_version'] = version
        deps = info.get('Deps', [])
        require(type(deps) is list and len(deps) < 1024, 'invalid dependency inventory')
        modules = [info.get('Main'), *deps]
        result['module_rows'] = len(modules)
        # Do not publish unvalidated metadata or any replacement path. Counts
        # distinguish a missing main row from malformed dependency records.
        for i, row in enumerate(modules):
            try:
                ident = module_identity(row)
                require('replacement' not in ident and '.' in ident['module'].split('/')[0], 'unverified module')
                result['valid_module_rows'] += 1
                if i == 0:
                    result['main'] = ident
            except (ValueError, KeyError, TypeError, AttributeError):
                pass
        result['status'] = 'observed'
    except (ValueError, KeyError, TypeError, AttributeError, RecursionError):
        pass
    return result


def elf_metadata(text):
    needed = re.findall(r'\(NEEDED\)\s+Shared library: \[([^\]]+)\]', text)
    require(len(needed) <= 128 and all(re.fullmatch(r'[A-Za-z0-9_+.-]{1,128}', n) for n in needed), 'invalid ELF dependency name')
    return {'needed': sorted(set(needed)), 'has_interpreter': 'Requesting program interpreter:' in text,
            'has_search_path': bool(re.search(r'\((?:RPATH|RUNPATH)\)', text))}


def elf_interpreter(text, arch):
    # Never export arbitrary interpreter strings from an inspected binary.
    values = re.findall(r'Requesting program interpreter: ([^\]\n]+)', text)
    if not values:
        return None
    if values != [INTERPRETERS[arch]]:
        return 'unexpected'
    return values[0]


def search_path(text, arch):
    # No arbitrary build paths in public observations. Exact loader resolution
    # still requires a trusted actual process and its admitted environment.
    values = re.findall(r'\((?:RPATH|RUNPATH)\)\s+Library (?:rpath|runpath): \[([^\]]+)\]', text)
    if not values:
        return 'absent' if not re.search(r'\((?:RPATH|RUNPATH)\)', text) else 'unresolved'
    fixed = {'/usr/lib/systemd', '/usr/lib/'+TRIPLETS[arch]+'/systemd'}
    if len(values)==1 and set(values[0].split(':')) <= fixed:
        return 'systemd-private-directory'
    if values == ['/usr/libexec/sudo']:
        return 'sudo-private-directory'
    return 'unresolved'


def loaded_profile(path=Path('/sys/kernel/security/apparmor/profiles')):
    # Read only the fixed stock profile's state; no arbitrary profile names.
    try:
        with path.open('rb') as raw:
            data=raw.read(1024*1024+1)
        require(len(data)<=1024*1024, 'oversize loaded profile inventory')
        matches=[]
        for line in data.splitlines():
            value=re.fullmatch(rb'(?:mmdebstrap|/usr/bin/mmdebstrap) \((enforce|complain|unconfined|kill|prompt)\)',line)
            if value: matches.append(value[1].decode('ascii'))
        return matches[0] if len(matches)==1 else 'not-listed' if not matches else 'unverified'
    except (OSError,ValueError):
        return 'unverified'


def kernel_notes(path=Path('/sys/kernel/notes')):
    """Observe the running kernel's public build note, not a byte binding."""
    try:
        with path.open('rb') as raw:
            data=raw.read(1024*1024+1)
        require(0<len(data)<=1024*1024,'invalid kernel notes size')
        offset=0; ids=[]
        while offset<len(data):
            require(len(data)-offset>=12,'truncated kernel note')
            namesz,descsz,kind=struct.unpack_from('<III',data,offset); offset+=12
            require(namesz<=4096 and descsz<=65536,'oversize kernel note')
            name=data[offset:offset+namesz]; offset+=(namesz+3)&~3
            desc=data[offset:offset+descsz]; offset+=(descsz+3)&~3
            require(offset<=len(data),'truncated kernel note payload')
            if name==b'GNU\0' and kind==3:
                require(16<=len(desc)<=64,'invalid kernel build ID')
                ids.append(desc.hex())
        require(len(ids)==1,'missing or ambiguous kernel build ID')
        return {'status':'observed','build_id':ids[0],'notes_sha256':hashlib.sha256(data).hexdigest()}
    except (OSError,ValueError,struct.error):
        return {'status':'unverified'}


def mapped_path_allowed(path, arch):
    dirs={*library_directories(arch),Path('/usr/lib/systemd'),
          Path('/usr/lib')/TRIPLETS[arch]/'systemd',Path('/usr/libexec/sudo'),
          Path('/usr/lib/apt'),Path('/usr/bin'),Path('/usr/sbin'),Path('/bin'),Path('/sbin')}
    python_module=re.fullmatch(r'/usr/lib/python3\.[0-9]{1,2}/lib-dynload',str(path.parent))
    return bool((path.parent in dirs or python_module) and LIBRARY.fullmatch(path.name))


def mapped_file_records(data, arch):
    """Parse only fixed system-file mappings; never export arbitrary paths."""
    require(type(data) is bytes and 0<len(data)<=2*1024*1024,'invalid process maps size')
    identities={}; unknown=0
    for line in data.splitlines():
        parts=line.split(maxsplit=5)
        require(len(parts)>=5 and re.fullmatch(rb'[0-9a-f]+:[0-9a-f]+',parts[3]) and
                re.fullmatch(rb'[0-9]+',parts[4]),'invalid process map row')
        inode=int(parts[4]);
        if not inode:
            continue
        if len(parts)!=6:
            unknown+=1;continue
        try:
            path=Path(parts[5].decode('utf-8',errors='strict'))
            if not mapped_path_allowed(path,arch):
                unknown+=1;continue
            device=tuple(int(x,16) for x in parts[3].split(b':'))
            value=(device,inode)
            require(path not in identities or identities[path]==value,'competing process map identities')
            identities[path]=value
        except UnicodeError:
            unknown+=1
    require(len(identities)<=128,'oversize fixed mapped file inventory')
    return identities,unknown


def process_maps(arch, process):
    # Only the actual inspection process and PID 1; never attempt privilege
    # escalation or read arbitrary process state on a permission denial.
    require(process in ('self','1'),'unexpected process observation')
    target=Path('/proc')/process/'maps'
    try:
        with target.open('rb') as raw:
            data=raw.read(2*1024*1024+1)
        identities,unknown=mapped_file_records(data,arch)
        files=[]; unresolved=0
        for path,(device,inode) in sorted(identities.items()):
            try:
                resolved=path.resolve(strict=True)
                require(mapped_path_allowed(resolved,arch),'unexpected mapped file location')
                def check():
                    st=resolved.stat()
                    require(((os.major(st.st_dev),os.minor(st.st_dev)),st.st_ino)==(device,inode),
                            'mapped inode differs')
                check();identity=hash_regular(resolved);check()
                files.append({'path':str(resolved),**identity,'package':system_package(resolved)})
            except (OSError,ValueError,subprocess.SubprocessError):
                unresolved+=1
        return {'status':'observed-not-admitted','files':files,'unrecognized_rows':unknown,
                'unresolved_files':unresolved,'binding':'observed-file-inodes-not-closure'}
    except (OSError,ValueError,UnicodeError):
        return {'status':'unavailable','binding':'unverified'}


def kernel_observation():
    version=platform.release()
    result={'status':'unverified','running_image_binding':'unverified','packages':{}}
    if not re.fullmatch(r'[0-9][A-Za-z0-9.+~_-]{0,100}',version):
        return result
    result['release']=version
    for prefix in ('linux-image-', 'linux-image-unsigned-', 'linux-modules-','linux-modules-extra-'):
        package=prefix+version
        if not PACKAGE.fullmatch(package):
            continue
        try:
            row=package_record(package)
            if row is not None: result['packages'][package]=row
        except (ValueError,OSError,subprocess.SubprocessError):
            continue
    path=Path('/boot')/('vmlinuz-'+version)
    try:
        result['image']={'status':'observed','path':str(path),**hash_regular(path),'package':system_package(path)}
    except (ValueError,OSError,subprocess.SubprocessError):
        result['image']={'status':'unavailable'}
    result['status']='observed-not-bound'
    result['running_notes']=kernel_notes()
    return result


def parent_identity(programs):
    result={'systemd_pid1':'unverified'}
    row=programs.get('isolation/systemd',{})
    if row.get('status')=='observed':
        try:
            a,b=os.stat('/proc/1/exe'),os.stat(row['path'])
            result['systemd_pid1']='matches-installed' if (a.st_dev,a.st_ino)==(b.st_dev,b.st_ino) else 'different'
        except OSError:
            pass
    return result


def system_package(path):
    result = owner(path)
    if result is None and path.parts[:2] == ('/', 'usr'):
        result = owner(Path('/').joinpath(*path.parts[2:]))
    return result


def library_directories(arch):
    triplet = TRIPLETS[arch]
    return tuple(Path(p) for p in (f'/usr/lib/{triplet}', f'/lib/{triplet}',
                                   '/usr/lib64', '/lib64', '/usr/lib', '/lib'))


def library_candidates(name, arch):
    """Observe fixed directory candidates, never run the loader.

    This is not a loader resolution algorithm: cache, hwcaps, environment,
    dlopen, alternate roots and actual service configuration require separate
    evidence. Preserve missing or competing candidates rather than guessing.
    """
    require(LIBRARY.fullmatch(name) and name not in ('.', '..'), 'invalid library name')
    dirs = library_directories(arch)
    # systemd's private shared library is not a default loader-directory
    # candidate. Include only its explicitly named vendor location as an
    # observation; callers still must resolve RUNPATH and loader binding.
    if re.fullmatch(r'libsystemd-(?:shared|core)-[0-9]{2,4}\.so', name):
        dirs = (*dirs, Path('/usr/lib/systemd'), Path('/usr/lib') / TRIPLETS[arch] / 'systemd')
    if name == 'libsudo_util.so.0':
        dirs = (*dirs, Path('/usr/libexec/sudo'))
    allowed = set(dirs)
    for directory in dirs:
        if directory.is_dir():
            require(directory.resolve(strict=True) in allowed, 'unexpected system library directory')
    found = {}
    for directory in dirs:
        candidate = directory / name
        try:
            target = candidate.resolve(strict=True)
        except FileNotFoundError:
            continue
        require(target.parent in allowed and LIBRARY.fullmatch(target.name), 'unexpected library location')
        if target in found:
            continue
        identity = hash_regular(target)
        fd = os.open(target, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC)
        with os.fdopen(fd, 'rb') as stream:
            header = stream.read(64)
        require(len(header) == 64 and header[:6] == b'\x7fELF\x02\x01' and
                struct.unpack_from('<H', header, 18)[0] == {'amd64': 62, 'arm64': 183}[arch],
                'unexpected library architecture')
        text = command(['/usr/bin/readelf', '-W', '-l', '-d', str(target)])
        require(text is not None, 'library ELF inspection failed')
        found[target] = {**identity, 'path': str(target), 'package': system_package(target),
                         'elf': elf_metadata(text), 'interpreter': elf_interpreter(text, arch)}
        require(hash_regular(target) == identity and candidate.resolve(strict=True) == target,
                'library changed during inspection')
    return [found[p] for p in sorted(found)]


def static_dependencies(programs, arch):
    """Bounded transitive DT_NEEDED observations, without executing candidates."""
    result = {'status': 'incomplete', 'loader_binding': 'unverified',
              'package_authentication': 'unverified', 'programs': {}, 'libraries': {}}
    pending = set()
    incomplete = not programs

    def references(row):
        nonlocal incomplete
        elf, interpreter = row.get('elf'), row.get('interpreter')
        if type(elf) is not dict:
            incomplete = True
            return []
        needed = set(elf['needed'])
        if elf['has_search_path'] or (elf['has_interpreter'] and interpreter != INTERPRETERS[arch]):
            incomplete = True
        if interpreter == INTERPRETERS[arch]:
            needed.add(Path(interpreter).name)
        return sorted(needed)

    for name, row in sorted(programs.items()):
        refs = references(row)
        result['programs'][name] = {'needed': refs, 'sha256': row.get('sha256'),
                                    'elf_observed': type(row.get('elf')) is dict}
        pending.update(refs)
    libraries = result['libraries']
    while pending:
        if len(libraries) >= MAX_LIBRARIES:
            result['limit_reached'] = True
            incomplete = True
            break
        name = min(pending)
        pending.remove(name)
        if name in libraries:
            continue
        try:
            candidates = library_candidates(name, arch)
            libraries[name] = {'candidates': candidates}
            if (len(candidates) != 1 or any(c['package'] is None for c in candidates)
                    or re.fullmatch(r'libsystemd-(?:shared|core)-[0-9]{2,4}\.so', name)
                    or name == 'libsudo_util.so.0'):
                incomplete = True
            for row in candidates:
                pending.update(set(references(row)) - libraries.keys())
        except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
            libraries[name] = {'error': type(exc).__name__}
            incomplete = True
    if not incomplete:
        result['status'] = 'default-directory-observations-complete'
    return result


def subordinate_ranges(path, account, uid):
    # Never retain host account names or numeric subordinate-ID offsets.
    try:
        with path.open('rb') as stream:
            raw = stream.read(1024 * 1024 + 1)
    except OSError:
        return {'status': 'unavailable'}
    try:
        require(len(raw) <= 1024 * 1024, 'oversize subordinate ID file')
        ranges = []
        for line in raw.decode('utf-8').splitlines():
            if not line or line.startswith('#'):
                continue
            fields = line.split(':')
            require(len(fields) == 3, 'invalid subordinate ID record')
            if fields[0] != str(uid) and (not account or fields[0] != account):
                continue
            require(all(re.fullmatch(r'[0-9]{1,10}', field) for field in fields[1:]), 'invalid subordinate ID range')
            start, count = map(int, fields[1:])
            require(start > 0 and count > 0 and start + count <= 2**32-1, 'invalid subordinate ID extent')
            ranges.append((start, start + count))
        ranges.sort()
        require(all(a[1] <= b[0] for a, b in zip(ranges, ranges[1:])), 'overlapping subordinate ID ranges')
        return {'status': 'observed', 'ranges': len(ranges), 'ids': sum(b-a for a,b in ranges),
                'largest_range': max((b-a for a,b in ranges), default=0)}
    except (ValueError, UnicodeError):
        return {'status': 'unresolved'}


def subordinate_collisions(path, database, account, uid):
    """Check local file ranges and numeric IDs without retaining any offsets.

    This cannot establish NSS, remote filesystems, or actual mapped resources.
    """
    try:
        def read(p):
            with p.open('rb') as raw:
                data=raw.read(1024*1024+1)
            require(len(data)<=1024*1024,'oversize local identity file')
            return data.decode('utf-8',errors='strict').splitlines()
        selected=[];others=[]
        for line in read(path):
            if not line or line.startswith('#'):
                continue
            fields=line.split(':')
            require(len(fields)==3 and all(re.fullmatch(r'[0-9]{1,10}',x) for x in fields[1:]),
                    'invalid subordinate allocation')
            start,count=map(int,fields[1:]);end=start+count
            require(0<start<end<=2**32-1,'invalid subordinate range')
            (selected if fields[0] in (account,str(uid)) else others).append((start,end))
        require(0<len(selected)<=128 and len(others)<=4096,'invalid allocation count')
        local_ids=[]
        for line in read(database):
            if not line or line.startswith('#'):
                continue
            fields=line.split(':')
            require(len(fields)>=4 and re.fullmatch(r'[0-9]{1,10}',fields[2]),'invalid local identity')
            local_ids.append(int(fields[2]))
        require(len(local_ids)<=65536,'oversize local identity inventory')
        return {'status':'observed-local-files-only',
                'overlaps_other_allocations':any(a<d and c<b for a,b in selected for c,d in others),
                'overlaps_local_ids':any(a<=value<b for a,b in selected for value in local_ids)}
    except (ValueError,OSError,UnicodeError):
        return {'status':'unverified'}


def provisioning_observations():
    uid = os.geteuid()
    result = {'nonroot': uid != 0, 'admission': 'not-qualified', 'multi_id_mapping': 'not-run',
              'single_id_namespace': 'not-run', 'namespace_limits': {}, 'subordinate_ids': {}}
    try:
        account = pwd.getpwuid(uid).pw_name
    except KeyError:
        account = ''
    for name in ('subuid', 'subgid'):
        result['subordinate_ids'][name] = subordinate_ranges(Path('/etc') / name, account, uid)
        result['subordinate_ids'][name]['local_collision_check']=subordinate_collisions(
            Path('/etc')/name,Path('/etc')/('passwd' if name=='subuid' else 'group'),account,uid)
    for name in ('user/max_user_namespaces', 'kernel/unprivileged_userns_clone',
                 'kernel/apparmor_restrict_unprivileged_userns'):
        try:
            with (Path('/proc/sys') / name).open('rb') as stream:
                value = stream.read(64).strip()
            result['namespace_limits'][name] = int(value) if re.fullmatch(rb'[0-9]{1,10}', value) else None
        except OSError:
            result['namespace_limits'][name] = None
    try:
        with Path('/proc/self/status').open('rb') as stream:
            raw = stream.read(65536)
        for field in ('NoNewPrivs', 'Seccomp'):
            match = re.search(rb'^' + field.encode() + rb':\s*([012])$', raw, re.MULTILINE)
            result[field] = int(match[1]) if match else None
    except OSError:
        result.update(NoNewPrivs=None, Seccomp=None)
    # A benign, single-ID self mapping canary using the installed host tool;
    # no helper privilege, actual compiler root, scriptlet or candidate runs.
    # Never try a privileged fallback on denial. This does not establish a
    # multi-ID namespace, containment or mmdebstrap compatibility.
    if uid != 0:
        try:
            value = command(['/usr/bin/unshare', '--user', '--map-root-user', '--', '/usr/bin/true'])
            result['single_id_namespace'] = 'observed' if value == '' else 'unavailable'
        except (ValueError, OSError, subprocess.SubprocessError):
            result['single_id_namespace'] = 'unavailable'
    return result


def observe(name, arch, go):
    path = shutil.which(name, path=PATH)
    if path is None and name == 'systemd' and Path('/usr/lib/systemd/systemd').is_file():
        path = '/usr/lib/systemd/systemd'
    if path is None and name == 'apt-helper' and Path('/usr/lib/apt/apt-helper').is_file():
        path = '/usr/lib/apt/apt-helper'
    if path is None and name == 'sudoers.so' and Path('/usr/libexec/sudo/sudoers.so').is_file():
        path = '/usr/libexec/sudo/sudoers.so'
    if path is None and name == 'docker-init' and Path('/usr/libexec/docker/docker-init').is_file():
        path = '/usr/libexec/docker/docker-init'
    if path is None:
        return {'status': 'absent'}
    target = Path(path).resolve(strict=True)
    allowed = (Path('/usr/bin'), Path('/usr/sbin'), Path('/bin'), Path('/sbin'))
    if name == 'docker-init':
        allowed += (Path('/usr/libexec/docker'),)
    if name == 'systemd':
        allowed += (Path('/usr/lib/systemd'),)
    if name == 'apt-helper':
        allowed += (Path('/usr/lib/apt'),)
    if name == 'sudoers.so':
        allowed += (Path('/usr/libexec/sudo'),)
    require(target.parent in allowed,
            'unexpected role executable location')
    info = target.stat()
    result = {'status': 'observed', **hash_regular(target), 'path': str(target), 'package': system_package(target),
              'root_owned': info.st_uid == 0, 'setuid': bool(info.st_mode & stat.S_ISUID),
              'setgid': bool(info.st_mode & stat.S_ISGID)}
    result['elf'] = None
    try:
        headers = command(['/usr/bin/readelf', '-W', '-l', '-d', str(target)])
        if headers is not None:
            result['elf'] = elf_metadata(headers)
            result['interpreter'] = elf_interpreter(headers, arch)
            result['search_path'] = search_path(headers, arch)
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        result['elf_error'] = type(exc).__name__
    if name in GO_RUNTIME:
        result['go'] = None
        if go is not None:
            try:
                text = command([str(go), 'version', '-m', '-json', str(target)])
                if text is not None:
                    result['go'], result['go_metadata'] = observe_go_metadata(text.encode('utf-8'), arch)
                    result['go_source_observations'] = go_source_observations(text.encode('utf-8'))
                    if result['go'] is None:
                        result['go_error'] = 'GoMetadataError'
            except (ValueError, TypeError, KeyError, AttributeError, OSError, subprocess.SubprocessError) as exc:
                result['go_error'] = type(exc).__name__
    require(hash_regular(target) == {k: result[k] for k in ('sha256', 'size')} and
            target.stat().st_mode == info.st_mode and target.stat().st_uid == info.st_uid,
            'role bytes or permissions changed during inspection')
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


def hosted_platform(arch, env, os_release):
    """Fixed provider observations, not authentication or support clearance.

    The controller must corroborate these with the actual job origin and
    current support/security assessment. Do not copy arbitrary environment
    or operating-system text into a public diagnostic.
    """
    image = env.get('ImageVersion', '')
    result = {'status': 'unverified', 'runner_label': HOSTED_LABELS[arch],
              'provider_identity': 'unverified', 'support': 'unreviewed',
              'security': 'unreviewed'}
    if (env.get('RUNNER_ENVIRONMENT') == 'github-hosted' and
            env.get('GITHUB_ACTIONS') == 'true' and env.get('RUNNER_OS') == 'Linux' and
            env.get('RUNNER_ARCH') == HOSTED_ARCHES[arch] and
            os_release.get('ID') == 'ubuntu' and os_release.get('VERSION_ID') == '24.04' and
            os_release.get('VERSION_CODENAME') == 'noble' and
            re.fullmatch(r'20[0-9]{6}\.[0-9]{1,6}\.[0-9]{1,6}', image)):
        result.update(status='observed-not-reviewed', provider='github-actions',
                      environment='github-hosted', operating_system='ubuntu-24.04',
                      architecture=arch, image=image)
    return result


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
    programs = {role + '/' + name: row for role, rows in result['roles'].items()
                for name, row in rows.items() if row['status'] == 'observed'}
    result['static_dependencies'] = static_dependencies(programs, arch)
    result['provisioning_observations'] = provisioning_observations()
    result['host_kernel'] = kernel_observation()
    result['parent_observations'] = parent_identity(programs)
    result['parent_observations']['inspection_process']=process_maps(arch,'self')
    result['parent_observations']['pid1_process']=process_maps(arch,'1')
    image = os.environ.get('ImageVersion','')
    result['runner_image'] = image if re.fullmatch(r'20[0-9]{6}\.[0-9]{1,6}\.[0-9]{1,6}', image) else None
    try:
        os_release = platform.freedesktop_os_release()
    except (OSError, ValueError):
        os_release = {}
    result['hosted_platform'] = hosted_platform(arch, os.environ, os_release)
    result['go_tool'] = {'status':'unavailable'}
    if go is not None:
        try:
            actual = go.resolve(strict=True)
            result['go_tool'] = {'status':'observed', **hash_regular(actual)}
        except (ValueError,OSError):
            pass
    profile = Path('/etc/apparmor.d/mmdebstrap')
    try:
        result['provisioning_observations']['vendor_profile'] = {
            'status': 'observed', 'path': str(profile), **hash_regular(profile),
            'package': system_package(profile), 'loaded': loaded_profile()}
    except (ValueError, OSError):
        result['provisioning_observations']['vendor_profile'] = {'status': 'unavailable'}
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
