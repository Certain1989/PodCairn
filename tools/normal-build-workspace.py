#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Exercise the supported local workspace and exact offline Debian transaction.

Synthetic controls run first. Authenticated vendor packages then execute only
inside a disposable constrained ordinary container. No project candidate or
host policy change is executed. The provider/vendor runtime is a trust
assumption, not an independent outer sandbox.
"""
import argparse
import ast
import base64
import datetime as dt
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import re
import resource
import runpy
import secrets
import stat
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
INPUT = runpy.run_path(str(HERE / 'debian-inputs.py'))
LOADED = runpy.run_path(str(HERE / 'loaded-image.py'))
NATIVE_ROOT = runpy.run_path(str(HERE / 'native-build-root.py'))
require = INPUT['require']
ARCHES = {'amd64': 'x86_64', 'arm64': 'aarch64'}
DIGEST = re.compile(r'sha256:[0-9a-f]{64}\Z')
ID = re.compile(r'[0-9a-f]{64}\Z')
LIMIT = 512 * 1024 * 1024
META = 1024 * 1024
BASE = 'docker.io/library/debian'
MANIFESTS = {'application/vnd.oci.image.manifest.v1+json',
             'application/vnd.docker.distribution.manifest.v2+json'}
CONFIGS = {'application/vnd.oci.image.config.v1+json',
           'application/vnd.docker.container.image.v1+json'}
LAYERS = {'application/vnd.oci.image.layer.v1.tar+gzip',
          'application/vnd.docker.image.rootfs.diff.tar.gzip'}
MIB = 1024 * 1024


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':'), allow_nan=False).encode('ascii')


def decode(raw):
    def unique(pairs):
        value = {}
        for k, v in pairs:
            require(k not in value, 'duplicate JSON field')
            value[k] = v
        return value
    return json.loads(raw, object_pairs_hook=unique,
                      parse_constant=lambda _: require(False, 'invalid JSON constant'))


def digest(raw):
    return 'sha256:' + hashlib.sha256(raw).hexdigest()


def file_identity(path, maximum, expected=None, size=None):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC)
    with os.fdopen(fd, 'rb') as data:
        before = os.fstat(data.fileno())
        require(stat.S_ISREG(before.st_mode) and before.st_nlink == 1 and
                0 < before.st_size <= maximum and (size is None or size == before.st_size),
                'invalid base image file')
        actual = 'sha256:' + hashlib.file_digest(data, 'sha256').hexdigest()
        require(expected is None or actual == expected, 'base image digest mismatch')
        after = os.fstat(data.fileno())
        require((before.st_dev, before.st_ino, before.st_size, before.st_mtime_ns, before.st_ctime_ns) ==
                (after.st_dev, after.st_ino, after.st_size, after.st_mtime_ns, after.st_ctime_ns),
                'base image file changed')
    return actual, before.st_size


def descriptor(value, media, maximum):
    require(type(value) is dict and {'mediaType', 'digest', 'size'} <= set(value) <=
            {'mediaType', 'digest', 'size', 'annotations', 'data', 'platform', 'artifactType', 'urls'} and value['mediaType'] in media and
            type(value['digest']) is str and DIGEST.fullmatch(value['digest']) and
            type(value['size']) is int and 0 < value['size'] <= maximum, 'invalid base descriptor')
    # OCI descriptors can carry optional embedded data and metadata. No
    # alternate URL is used by this verifier, and the local blob is always
    # authenticated against the original pinned descriptor.
    if 'data' in value:
        require(type(value['data']) is str and len(value['data']) <= 2 * maximum, 'invalid embedded descriptor data')
        embedded = base64.b64decode(value['data'], validate=True)
        require(len(embedded) == value['size'] and digest(embedded) == value['digest'], 'embedded descriptor identity mismatch')
    return value['digest'], value['size']


def base_config(raw, arch, layers):
    c = decode(raw)
    require(c.get('os') == 'linux' and c.get('architecture') == arch and
            type(c.get('rootfs')) is dict and c['rootfs'].get('type') == 'layers',
            'incorrect native base architecture')
    diffids = c['rootfs'].get('diff_ids')
    require(type(diffids) is list and len(diffids) == layers and
            all(type(v) is str and DIGEST.fullmatch(v) for v in diffids), 'invalid base rootfs')
    config = c.get('config')
    require(type(config) is dict and not any(config.get(k) for k in ('Volumes', 'OnBuild', 'Healthcheck', 'Entrypoint')) and
            config.get('User', '') in ('', '0', '0:0', 'root'), 'unexpected official base configuration')
    env = config.get('Env', [])
    require(type(env) is list and len(env) <= 8 and all(type(x) is str and x.startswith('PATH=') for x in env),
            'unexpected base environment')
    return diffids


def base_runtime_config(raw):
    """The complete execution config from the verified base config."""
    return dict(decode(raw).get('config') or {})


image_store = LOADED['image_store']


def loaded_base_identity(image, receipt, arch, store):
    """Verify a loaded base by its verified content, whichever store holds it."""
    config = {'os': 'linux', 'architecture': arch, 'rootfs': {'diff_ids': receipt['diff_ids']},
              'config': receipt['runtime_config']}
    try:
        return LOADED['bind'](image, receipt['config'], config, arch, store)
    except ValueError:
        differ = LOADED['config_differences'](image.get('Config') or {}, receipt['runtime_config'])
        if differ:
            raise ValueError('loaded base config differs: ' + ','.join(differ)) from None
        raise ValueError('loaded base differs from verified image') from None


def remove_own_tag(runtime, tag, bound):
    """Remove a random tag this run checked absent before loading.

    Removing an image's last tag removes the image, so delete only when the tag
    still names the verified bound image. Otherwise leave it for the ephemeral
    runner's teardown. Returns whether it was removed, or None if absent.
    """
    code, raw = runtime.command(['/usr/bin/docker', 'image', 'inspect', tag], check=False)
    if code != 0:
        return None
    if bound is None or decode(raw)[0].get('Id') != bound:
        return False
    runtime.docker('image', 'rm', tag)
    return True


def tar_add(tar, name, data):
    header = tarfile.TarInfo(name)
    header.mode = 0o644
    header.size = len(data)
    tar.addfile(header, io.BytesIO(data))


def base_load_archive(directory, expected, arch, tag, output):
    """Verify the actual pinned manifest, config, compressed blobs and diffIDs.

    Never unpack an image into the host. The ordinary local daemon receives a
    bounded load archive whose config and uncompressed layers are exact. This
    avoids its registry client entirely during construction.
    """
    require(arch in ARCHES and DIGEST.fullmatch(expected) and
            re.fullmatch(r'podcairn-workspace:[0-9a-f]{24}', tag), 'invalid base request')
    require(directory.is_dir() and not directory.is_symlink() and not output.exists(), 'invalid base staging')
    manifest_path = directory / 'manifest.json'
    file_identity(manifest_path, META, expected)
    manifest = decode(manifest_path.read_bytes())
    require(type(manifest) is dict and {'schemaVersion', 'mediaType', 'config', 'layers'} <= set(manifest) <=
            {'schemaVersion', 'mediaType', 'config', 'layers', 'annotations'} and
            manifest['schemaVersion'] == 2 and manifest['mediaType'] in MANIFESTS and
            type(manifest['layers']) is list and 0 < len(manifest['layers']) <= 16, 'invalid pinned base manifest')
    config_id, config_size = descriptor(manifest['config'], CONFIGS, META)
    config_path = directory / config_id[7:]
    file_identity(config_path, META, config_id, config_size)
    config = config_path.read_bytes()
    layers = [descriptor(row, LAYERS, LIMIT) for row in manifest['layers']]
    require(len({x[0] for x in layers}) == len(layers) and sum(x[1] for x in layers) <= LIMIT,
            'invalid base layer inventory')
    diffids = base_config(config, arch, len(layers))
    require({p.name for p in directory.iterdir()} == {'manifest.json', 'version', config_id[7:]} | {x[0][7:] for x in layers},
            'unexpected base transport file')
    file_identity(directory / 'version', 128)
    require((directory / 'version').read_bytes() == b'Directory Transport Version: 1.1\n', 'unexpected image transport version')
    expanded = 0
    try:
        with tarfile.open(output, 'x', format=tarfile.USTAR_FORMAT) as tar:
            tar_add(tar, config_id[7:] + '.json', config)
            names = []
            for i, (blob, size) in enumerate(layers):
                path = directory / blob[7:]
                file_identity(path, LIMIT, blob, size)
                name = f'layer-{i}.tar'
                with tempfile.TemporaryFile(dir=output.parent) as data, gzip.open(path, 'rb') as compressed:
                    sha = hashlib.sha256()
                    while block := compressed.read(MIB):
                        expanded += len(block)
                        require(expanded <= LIMIT, 'expanded base exceeds limit')
                        sha.update(block)
                        data.write(block)
                    require('sha256:' + sha.hexdigest() == diffids[i] and data.tell() > 0,
                            'base layer DiffID mismatch')
                    header = tarfile.TarInfo(name); header.mode = 0o644; header.size = data.tell()
                    data.seek(0); tar.addfile(header, data)
                names.append(name)
            tar_add(tar, 'manifest.json', canonical([{'Config': config_id[7:] + '.json', 'RepoTags': [tag], 'Layers': names}]))
    except BaseException:
        output.unlink(missing_ok=True)
        raise
    return {'manifest': expected, 'config': config_id, 'diff_ids': diffids, 'expanded_bytes': expanded,
            'runtime_config': base_runtime_config(config)}


def host_security_options(value):
    require(type(value) is list and all(type(item) is str for item in value),
            'invalid host runtime security options')
    require(any(item.startswith('name=seccomp') for item in value) and
            any(item.startswith('name=apparmor') for item in value) and
            not any(item.startswith(('name=rootless', 'name=userns')) for item in value),
            'unexpected host runtime security configuration')
    return value


def runtime_failure_category(args, stderr):
    # Daemon errors can contain host paths, mount sources, or other private
    # runner details. Match only a few known incompatibility shapes and never
    # return any portion of the daemon message.
    operation = args[1] if len(args) > 1 and args[0].endswith('/docker') else ''
    message = stderr.decode('utf-8', errors='replace').lower()
    if operation == 'exec':
        if 'is not running' in message or 'container is stopped' in message:
            return 'container-not-running'
        if 'no such file or directory' in message or 'executable file not found' in message:
            return 'exec-process-missing'
        if 'permission denied' in message:
            return 'exec-permission-denied'
        if 'operation not permitted' in message:
            return 'exec-operation-not-permitted'
        if any(term in message for term in ('resource temporarily unavailable', 'cannot allocate memory',
                                             'no space left on device')):
            return 'exec-resource-exhausted'
        if 'unable to start container process' in message or 'oci runtime exec failed' in message:
            return 'exec-runtime-start-failed'
    signals = []
    for label, terms in (() if operation != 'create' else (
            ('storage-option', ('storage-opt', 'storageopt')),
            ('quota', ('quota', 'pquota')),
            ('overlay-driver', ('overlay2', 'overlayfs')),
            ('backing-filesystem', ('backing filesystem', 'filesystem')),
            ('resource-limit', ('pids-limit', 'memory-swap', 'cpus', 'ulimit')),
            ('mount', ('mount', 'bind source')),
            ('apparmor', ('apparmor', 'docker-default')),
            ('seccomp', ('seccomp',)),
            ('cgroup', ('cgroup',)),
            ('runtime', ('runc', 'containerd', 'shim')),
            ('permission', ('permission denied', 'operation not permitted')),
            ('unsupported', ('unsupported', 'not supported', 'only supports', 'only supported',
                             'supported only', 'not available', 'does not support')),
            ('invalid', ('invalid argument', 'invalid option')))):
        if any(term in message for term in terms):
            signals.append(label)
    if operation == 'create':
        if ('storage-opt' in message or 'storage option' in message or 'storage size' in message or
                'overlay2' in message or 'overlayfs' in message) and any(word in message for word in
                ('unsupported', 'not supported', 'not available', 'only supports', 'only supported',
                 'supported only', 'does not support')):
            return 'storage-limit-unsupported'
        if ('mount' in message or 'bind source' in message) and any(word in message for word in ('invalid', 'not found', 'permission denied')):
            return 'mount-configuration-rejected'
        if any(word in message for word in ('pids-limit', 'memory-swap', 'cpus', 'ulimit')) and 'unsupported' in message:
            return 'resource-limit-unsupported'
    return 'unclassified' if not signals else 'unclassified; signals=' + ','.join(signals)


SLOT = r'[A-Za-z0-9_]{1,40}'
LIST_SLOT = r'[A-Za-z0-9_]{1,40}(?:,[A-Za-z0-9_]{1,40}){0,15}'


def _refusal_pattern(node):
    """Return a regex for a refusal message expression built in this file."""
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        return re.escape(node.value)
    if isinstance(node, ast.JoinedStr):
        return ''.join(_refusal_pattern(part) if isinstance(part, ast.Constant) else SLOT
                       for part in node.values)
    if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Add):
        return _refusal_pattern(node.left) + _refusal_pattern(node.right)
    if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr == 'join':
        return LIST_SLOT
    return SLOT


def _refusal_patterns(source):
    patterns = set()
    for node in ast.walk(ast.parse(source)):
        if not isinstance(node, ast.Call):
            continue
        name = getattr(node.func, 'id', None) or getattr(node.func, 'attr', None)
        message = (node.args[1] if name == 'require' and len(node.args) > 1 else
                   node.args[0] if name == 'ValueError' and node.args else None)
        # A message must carry written text; a bare computed value is never surfaced.
        if message is not None and any(isinstance(part, ast.Constant) and isinstance(part.value, str)
                                       and part.value.strip() for part in ast.walk(message)):
            patterns.add(_refusal_pattern(message))
    return tuple(re.compile(pattern) for pattern in sorted(patterns))


# Only refusals written in this file are surfaced: the exact literal text, with
# computed parts limited to short identifier-like slots.
REFUSALS = _refusal_patterns(Path(__file__).read_text(encoding='utf-8'))


def refusal_reason(error):
    """Return a checked refusal written in this file, or None for other failures."""
    if type(error) is not ValueError or len(error.args) != 1 or not isinstance(error.args[0], str):
        return None
    message = error.args[0]
    if len(message) > 400 or not any(pattern.fullmatch(message) for pattern in REFUSALS):
        return None
    return message


BUILD_RUNTIME_REVIEW = HERE / 'build-runtime-review.json'


def maintained_runtime(observed, review=None):
    """Whether the observed tools are on the branches the build-only review covers.

    Patch updates within a reviewed branch are accepted; a Docker Engine,
    containerd or runc branch change needs a new role review first.
    """
    branches = (review or decode(BUILD_RUNTIME_REVIEW.read_bytes()))['branches']
    versions = observed['versions']
    wanted = {'client': branches['docker'], 'server': branches['docker'],
              'containerd': branches['containerd'], 'runc': branches['runc']}
    return all(isinstance(versions.get(role), str) and
               re.fullmatch(r'v?' + re.escape(branch) + r'\.[0-9]+(?:\.[0-9]+)?', versions[role]) is not None
               for role, branch in wanted.items())


class LocalRuntime:
    def __init__(self, work):
        # Do not forward the Actions environment, Docker contexts, registry
        # credentials, proxy variables, or local configuration into a command.
        self.work = work
        home = work / 'home'; home.mkdir(mode=0o700)
        self.env = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'LC_ALL': 'C', 'HOME': str(home),
                    'DOCKER_CONFIG': str(home), 'DOCKER_HOST': 'unix:///var/run/docker.sock'}
        require(stat.S_ISSOCK(Path('/var/run/docker.sock').stat().st_mode), 'local Docker socket required')

    def command(self, args, *, timeout=30, check=True, limit=META, combined=False, summarize_error=None):
        def bounds():
            resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
            resource.setrlimit(resource.RLIMIT_FSIZE, (limit, limit))
        # Never publish raw daemon errors, arbitrary registry responses, or
        # full inspect output (which may contain unrelated host information).
        with tempfile.TemporaryFile(dir=self.work) as out, tempfile.TemporaryFile(dir=self.work) as err:
            result = subprocess.run(args, env=self.env, stdout=out, stderr=err, stdin=subprocess.DEVNULL,
                                    timeout=timeout, preexec_fn=bounds)
            require(out.tell() < limit and err.tell() < limit and
                    (not combined or out.tell() + err.tell() < limit), 'runtime command output exceeded bound')
            if summarize_error is not None:
                err.seek(0)
                summarize_error(err)
            if check:
                err.seek(0)
                stderr=err.read()
                out.seek(0)
                stdout=out.read()
                category = runtime_failure_category(args, stdout + stderr)
                if len(args) > 1 and args[1] == 'exec':
                    category += ';phase=' + installer_failure_class(stdout + stderr)
                require(result.returncode == 0, 'local runtime operation failed: ' + args[0].rsplit('/', 1)[-1] + ' ' + args[1] + ' (' + category + ')')
            out.seek(0)
            stdout=out.read()
            if combined:
                err.seek(0)
                stdout+=err.read()
            return result.returncode, stdout

    def docker(self, *args, **kwargs):
        return self.command(['/usr/bin/docker', *args], **kwargs)[1]

    def inspect(self, kind, value):
        rows = decode(self.docker(kind, 'inspect', value))
        require(type(rows) is list and len(rows) == 1, 'ambiguous local runtime object')
        return rows[0]

    def observe(self, arch):
        v = decode(self.docker('version', '--format', '{{json .}}'))
        info = decode(self.docker('info', '--format', '{{json .}}'))
        require(info.get('OSType') == 'linux' and info.get('Architecture') == ARCHES[arch] and
                info.get('DefaultRuntime') == 'runc' and info.get('CgroupVersion') == '2', 'unsupported local runtime')
        security = host_security_options(info.get('SecurityOptions'))
        require(v.get('Server', {}).get('Os') == 'linux' and v['Server'].get('Arch') == arch and
                v.get('Client', {}).get('Arch') == arch, 'unexpected Docker native identity')
        versions = {'client': v['Client']['Version'], 'server': v['Server']['Version']}
        for item in v['Server'].get('Components', []):
            if item.get('Name') in ('containerd', 'runc', 'docker-init'):
                versions[item['Name']] = item['Version']
        require({'client', 'server', 'containerd', 'runc'} <= set(versions) and
                all(type(s) is str and re.fullmatch(r'[A-Za-z0-9.+~_-]{1,128}', s) for s in versions.values()),
                'incomplete runtime version observations')
        # The provider-managed daemon must only expose the normal local Unix
        # service. Check the effective unit and its socket activation config.
        _, daemon = self.command(['/usr/bin/systemctl', 'show', 'docker.service', '-p', 'ExecStart', '--value'])
        _, listener = self.command(['/usr/bin/systemctl', 'show', 'docker.socket', '-p', 'Listen', '--value'])
        daemon = daemon.decode('utf-8'); listener = listener.decode('utf-8').strip()
        require('/usr/bin/dockerd' in daemon and 'tcp://' not in daemon and 'ssh://' not in daemon and
                '--config-file' not in daemon and not any(x not in ('fd://', 'unix:///var/run/docker.sock', 'unix:///run/docker.sock')
                    for x in re.findall(r'(?:-H[ =]|--host[ =])([^ ;}]+)', daemon)) and
                re.fullmatch(r'/(?:var/)?run/docker\.sock \(Stream\)', listener), 'unexpected daemon listener configuration')
        config = Path('/etc/docker/daemon.json')
        if config.exists():
            file_identity(config, META)
            value = decode(config.read_bytes())
            require(not value.get('hosts') and not value.get('userns-remap'), 'unsupported daemon configuration')
        # Inspect actual listeners for the standard Docker TCP endpoints as a
        # complementary check, not a proof of provider host attestation.
        _, listening = self.command(['/usr/bin/ss', '-H', '-ltn'])
        require(not re.search(rb':(?:2375|2376)\s', listening), 'unexpected Docker TCP listener')
        require(info.get('Driver') in ('overlay2', 'overlayfs'), 'unsupported local storage driver')
        require(info.get('Swarm', {}).get('LocalNodeState') == 'inactive', 'managed build runner has active Swarm')
        return {'versions': versions, 'driver': info['Driver'], 'image_store': image_store(info), 'cgroup': '2',
                'local_unix_service': True, 'provider_trusted': True,
                'security_options': sorted(x.split(',')[0] for x in security if x.split(',')[0] in ('name=seccomp', 'name=apparmor', 'name=selinux', 'name=cgroupns'))}

    def acquire(self, arch, tag, observed):
        spec, _, _, _ = INPUT['frozen_context'](HERE / 'debian-inputs.json', arch)
        expected = spec['images'][INPUT['IMAGES'][0]]['platforms'][arch]
        dest = self.work / 'base'; dest.mkdir(mode=0o700)
        _, version = self.command(['/usr/bin/skopeo', '--version'])
        self.command(['/usr/bin/dpkg-query', '-W', 'skopeo'])
        require(not self.command(['/usr/bin/dpkg', '-V', 'skopeo'])[1], 'Ubuntu Skopeo package verification failed')
        # Ubuntu 26.04 packages a vendor-supported 1.21 snapshot which prints
        # the upstream development suffix. The package check above and exact
        # positive descriptor, layer and config readback below are mandatory.
        match = re.fullmatch(rb'skopeo version (\d+)\.(\d+)\.(\d+)(?:-dev)?\n?', version)
        require(match and tuple(map(int, match.groups())) >= (1, 13, 3), 'unsupported image transport')
        # Fixed origin only; transport runs before the workspace and receives
        # no credentials. Require the original manifest and blob identities.
        self.command(['/usr/bin/skopeo', 'copy', '--retry-times', '2', '--preserve-digests', '--src-no-creds',
                      '--override-os', 'linux', '--override-arch', arch, 'docker://' + BASE + '@' + expected,
                      'dir:' + str(dest)], timeout=480, limit=LIMIT)
        archive = self.work / 'base.tar'
        # Preserve the immutable public manifest for exact descriptor diagnosis,
        # including a failure before any image is loaded.
        file_identity(dest / 'manifest.json', META, expected)
        observed['pinned_public_manifest'] = decode((dest / 'manifest.json').read_bytes())
        receipt = base_load_archive(dest, expected, arch, tag, archive)
        receipt['transport_version'] = version.decode().strip()
        observed['base'] = receipt  # retain identity before load, including failure
        self.docker('load', '--input', str(archive), timeout=120)
        receipt['image'] = loaded_base_identity(self.inspect('image', tag), receipt, arch,
                                                observed['runtime']['image_store'])
        return receipt


# Fixed probe: no candidate data or project-provided commands. The input is
# deliberately writable by mode, so denial proves the mounted read-only view.
PROBE = r'''set -eu
[ "$(id -u):$(id -g)" = 65534:65534 ]
grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status
grep -Eq '^Seccomp:[[:space:]]+2$' /proc/self/status
grep -Fxq 'docker-default (enforce)' /proc/self/attr/current
for field in CapEff CapPrm CapBnd CapAmb; do grep -Eq "^$field:[[:space:]]+0+$" /proc/self/status; done
# No nested mapped user namespace is selected by this ordinary route.
[ "$(awk '{print $1 ":" $2 ":" $3}' /proc/self/uid_map)" = 0:0:4294967295 ]
[ "$(cat /input/marker)" = synthetic-input ]
if (printf changed > /input/marker) 2>/dev/null; then exit 31; fi
if (touch /input/extra) 2>/dev/null; then exit 32; fi
if (touch /rootfs-probe) 2>/dev/null; then exit 33; fi
awk '$5=="/" {if ($6 ~ /(^|,)ro(,|$)/) ok=1} END {exit !ok}' /proc/self/mountinfo
awk '$5=="/input" {if ($6 ~ /(^|,)ro(,|$)/) ok=1} END {exit !ok}' /proc/self/mountinfo
for socket in /run/docker.sock /var/run/docker.sock /run/containerd/containerd.sock /var/run/containerd/containerd.sock; do [ ! -e "$socket" ]; done
[ ! -e /host-marker ]
[ "$(ls -1 /sys/class/net)" = lo ]
[ "$(wc -l < /proc/net/route)" -eq 1 ]
if timeout 3 bash -c 'exec 3<>/dev/tcp/192.0.2.1/9' 2>/dev/null; then exit 34; fi
[ "$(cat /sys/fs/cgroup/memory.max)" = 268435456 ]
[ "$(cat /sys/fs/cgroup/memory.swap.max)" = 0 ]
[ "$(cat /sys/fs/cgroup/pids.max)" = 32 ]
[ "$(cat /sys/fs/cgroup/cpu.max)" = '100000 100000' ]
[ "$(stat -f -c %T /work)" = tmpfs ]
read -r block blocks inodes < <(stat -f -c '%S %b %c' /work)
[ "$((block*blocks))" -eq 67108864 ]
[ "$inodes" -eq 4096 ]
[ "$(ulimit -f)" -eq 1024 ]
[ "$(ulimit -c)" -eq 0 ]
[ "$(ulimit -n)" -eq 64 ]
[ "$(cat /proc/1/comm)" = bash ]
if env | grep -Eq '^(GITHUB_|ACTIONS_|GH_|DOCKER_|.*[Tt][Oo][Kk][Ee][Nn]=|.*[Ss][Ee][Cc][Rr][Ee][Tt]=)'; then exit 35; fi
printf 'synthetic-output\n' > /work/output
[ "$(cat /work/output)" = synthetic-output ]
printf 'normal-workspace-controls-ok\n'
'''
TMPFS = {'/work': 'rw,nosuid,nodev,size=64m,nr_inodes=4096,mode=1777',
         '/tmp': 'rw,nosuid,nodev,noexec,size=16m,nr_inodes=1024,mode=1777'}
# Docker defaults tmpfs to noexec. Only the isolated compiler scratch
# needs exec; leave the base controls probe and /tmp non-executable.
COMPILER_TMPFS = {**TMPFS, '/work': 'rw,exec,nosuid,nodev,size=64m,nr_inodes=4096,mode=1777'}
RUNTIME_MOUNTS = {'/etc/hosts', '/etc/hostname', '/etc/resolv.conf'}


INSTALLER_PHASES = frozenset(('workspace-phase-controls', 'workspace-phase-apt-update',
    'workspace-phase-service-policy', 'workspace-phase-apt-install', 'workspace-phase-apt-clean',
    'workspace-phase-inventory'))


def installer_failure_class(output):
    require(type(output) is bytes and len(output) <= 32*MIB, 'invalid installer diagnostic')
    phases = [line for line in output.decode('utf-8',errors='replace').splitlines() if line in INSTALLER_PHASES]
    return phases[-1] if phases else 'unclassified'


def write_installer_control(directory, arch, sources, script):
    require(not directory.exists() and arch in ARCHES and type(sources) is str and
            len(sources) <= 4096 and sources.endswith('\n') and type(script) is str and
            len(script) <= MIB and script.startswith('set -eu\n') and script.endswith('\n'),
            'invalid package installer control')
    directory.mkdir(mode=0o700)
    (directory/'empty').mkdir(mode=0o700)
    config = ('Dir::Etc::parts "/input/control/empty";\n'
              'Dir::Etc::main "/dev/null";\n'
              'Dir::Etc::sourcelist "/input/control/sources.list";\n'
              'Dir::Etc::sourceparts "-";\n'
              'Dir::Etc::preferences "/dev/null";\n'
              'Dir::Etc::preferencesparts "/input/control/empty";\n'
              'Dir::State::lists "/var/lib/apt/lists";\n'
              'Dir::Cache::archives "/var/cache/apt/archives";\n'
              'Dir::Cache::pkgcache "";\nDir::Cache::srcpkgcache "";\n'
              f'APT::Architecture "{arch}";\n'
              'APT::Get::AllowUnauthenticated "false";\n'
              'Acquire::AllowInsecureRepositories "false";\n'
              'Acquire::AllowDowngradeToInsecureRepositories "false";\n'
              'Acquire::Languages "none";\nAcquire::PDiffs "false";\n'
              'APT::Update::Error-Mode "any";\n')
    for name, data in (('apt.conf', config.encode('ascii')), ('sources.list', sources.encode('ascii')),
                       ('installer.sh', script.encode('ascii')),
                       ('policy-rc.d', b'#!/bin/sh\nexit 101\n')):
        path = directory/name
        with path.open('xb') as out:
            out.write(data)
        path.chmod(0o555 if name == 'policy-rc.d' else 0o400)


def probe_args(image, arch, name, source, script=PROBE, *, tmpfs=TMPFS):
    require(DIGEST.fullmatch(image) and arch in ARCHES and re.fullmatch(r'podcairn-workspace-[0-9a-f]{24}', name) and
            source.is_absolute() and not any(x in str(source) for x in ',\n\r'), 'invalid synthetic workspace inputs')
    return ['create', '--name', name, '--label', 'org.podcairn.workspace=synthetic', '--platform', 'linux/' + arch,
            '--pull', 'never', '--network', 'none', '--ipc', 'private', '--read-only', '--user', '65534:65534',
            '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges', '--pids-limit', '32', '--memory', '256m',
            '--memory-swap', '256m', '--cpus', '1', '--shm-size', '16m', '--ulimit', 'fsize=1048576:1048576',
            '--ulimit', 'core=0:0', '--ulimit', 'nofile=64:64', '--log-driver', 'none', '--no-healthcheck',
            '--stop-timeout', '5', '--workdir', '/work', '--env', 'HOME=/work', '--env', 'LC_ALL=C',
            '--mount', f'type=bind,src={source},dst=/input,readonly',
            *[x for p, flags in tmpfs.items() for x in ('--tmpfs', p + ':' + flags)],
            '--entrypoint', '/bin/bash', image, '-ec', script]


def inspect_probe(value, image, source, *, check_apparmor=True, script=PROBE, tmpfs=TMPFS):
    h, c = value.get('HostConfig') or {}, value.get('Config') or {}
    checks = {
        'image': value.get('Image') == image,
        'apparmor': not check_apparmor or value.get('AppArmorProfile') == 'docker-default',
        'user': c.get('User') == '65534:65534',
        'entrypoint': c.get('Entrypoint') == ['/bin/bash'],
        'command': c.get('Cmd') == ['-ec', script],
        'workdir': c.get('WorkingDir') == '/work',
        'network': h.get('NetworkMode') == 'none',
        'ipc': h.get('IpcMode') == 'private',
        'readonly-root': h.get('ReadonlyRootfs') is True,
        'privileged': h.get('Privileged') is False,
        'cap-drop': h.get('CapDrop') == ['ALL'] and not h.get('CapAdd'),
        'no-new-privileges': h.get('SecurityOpt') in (['no-new-privileges'], ['no-new-privileges:true']),
        'pids': h.get('PidsLimit') == 32,
        'memory': h.get('Memory') == h.get('MemorySwap') == 256 * MIB,
        'cpu': h.get('NanoCpus') == 1000000000,
        'shm': h.get('ShmSize') == 16 * MIB,
        'log-driver': (h.get('LogConfig') or {}).get('Type') == 'none',
        'no-host-sharing': all(not h.get(k) for k in (
            'PidMode', 'UTSMode', 'UsernsMode', 'Devices', 'DeviceRequests', 'DeviceCgroupRules',
            'PortBindings', 'PublishAllPorts', 'ExtraHosts', 'VolumesFrom', 'Binds')),
        'tmpfs': h.get('Tmpfs') == tmpfs,
    }
    require(all(checks.values()), 'unexpected actual workspace configuration: ' +
            ','.join(key for key, ok in checks.items() if not ok))
    limits = {x['Name']: (x['Soft'], x['Hard']) for x in h['Ulimits']}
    require(limits == {'fsize': (MIB, MIB), 'core': (0, 0), 'nofile': (64, 64)},
            'unexpected workspace resource limits')
    mounts = value['Mounts']
    # Docker versions differ in whether tmpfs appears in this list. The
    # HostConfig map and actual mounted filesystem are separately checked.
    binds = [x for x in mounts if x['Type'] == 'bind' and x['Destination'] not in RUNTIME_MOUNTS]
    runtime = [x for x in mounts if x['Destination'] in RUNTIME_MOUNTS]
    require(len(binds) == 1 and binds[0]['Source'] == str(source) and binds[0]['Destination'] == '/input' and
            binds[0]['RW'] is False and len(runtime) == len({x['Destination'] for x in runtime}) and
            {x['Destination'] for x in runtime} <= RUNTIME_MOUNTS and
            all(x['Type'] == 'bind' and x['RW'] is False for x in runtime) and
            all((x['Type'] == 'bind' and x['Destination'] in {'/input'} | RUNTIME_MOUNTS) or
                (x['Type'] == 'tmpfs' and x['Destination'] in set(tmpfs) | {'/dev/shm'}) for x in mounts),
            'unexpected workspace mounts: mount-set')
    require(all(x.split('=', 1)[0] in ('PATH', 'HOME', 'LC_ALL') for x in c.get('Env', [])),
            'unexpected workspace environment: variables')


def read_base_status(runtime, cid):
    require(ID.fullmatch(cid), 'invalid base status container')
    raw = runtime.docker('cp', cid+':/var/lib/dpkg/status', '-', limit=10*MIB)
    with tarfile.open(fileobj=io.BytesIO(raw), mode='r:') as tar:
        members=tar.getmembers()
        require(len(members)==1 and members[0].name in ('status','./status') and members[0].isfile() and
                0 < members[0].size <= 8*MIB, 'invalid base status archive')
        data=tar.extractfile(members[0]).read(8*MIB+1)
        require(len(data)==members[0].size, 'incomplete base status archive')
    return data


def probe_prepared(runtime, arch, image, work, plan, installation):
    source = work / 'compiler-probe'
    source.mkdir(mode=0o755)
    marker = source / 'marker'
    marker.write_bytes(b'synthetic-input\n')
    marker.chmod(0o666)
    # The probe source is fixed and its binary stays in bounded container
    # tmpfs. Even a passing probe cannot become a native output artifact.
    program = source / 'probe.c'
    program.write_text('#include <stdio.h>\nint main(void) { return puts("native-c-probe") < 0; }\n',
                       encoding='ascii')
    program.chmod(0o444)
    machine = {'amd64': 62, 'arm64': 183}[arch]
    script = PROBE + NATIVE_ROOT['INVENTORY'] + f"""
printf '%s\\n' compiler-phase:compile
/usr/bin/gcc -O2 -Wall -Wextra -Werror /input/probe.c -o /work/probe
printf '%s\\n' compiler-phase:elf
read -r low high < <(od -An -tu1 -j18 -N2 /work/probe)
[ "$low:$high" = '{machine}:0' ]
printf '%s\\n' compiler-phase:execute
awk '$5=="/work" && $6 !~ /(^|,)noexec(,|$)/ && $6 ~ /(^|,)nosuid(,|$)/ && $6 ~ /(^|,)nodev(,|$)/ {{ok=1}} END {{exit !ok}}' /proc/self/mountinfo
[ "$(/work/probe)" = native-c-probe ]
printf 'native-binary-sha256=%s\\n' "$(sha256sum /work/probe | cut -d' ' -f1)"
"""
    name = 'podcairn-workspace-' + secrets.token_hex(12)
    cid = None
    outcome = {'architecture': arch, 'phase': 'create', 'teardown': False}
    installation['compiler_probe'] = outcome
    try:
        cid = runtime.docker(*probe_args(image, arch, name, source, script, tmpfs=COMPILER_TMPFS)).decode().strip()
        require(ID.fullmatch(cid), 'invalid prepared-root probe ID')
        outcome['phase'] = 'inspect'
        inspect_probe(runtime.inspect('container', cid), image, source, check_apparmor=False, script=script, tmpfs=COMPILER_TMPFS)
        outcome['phase'] = 'start'
        code, output = runtime.command(['/usr/bin/docker', 'start', '--attach', cid],
                                       timeout=60, limit=4*MIB, check=False)
        final = runtime.inspect('container', cid)
        state = final['State']
        require(type(state['ExitCode']) is int and 0 <= state['ExitCode'] <= 255, 'invalid compiler exit status')
        outcome['exit_code'] = state['ExitCode']
        synthetic, start, remainder = output.partition(b'package-inventory-begin\n')
        if synthetic == b'normal-workspace-controls-ok\n':
            outcome['phase'] = 'inventory'
            body, end, steps = remainder.partition(b'package-inventory-end\n')
            if start and end:
                measured = NATIVE_ROOT['inventory'](start + body + end, plan)
                require(measured == installation['inventory_sha256'], 'prepared-root inventory differs')
                outcome['inventory_sha256'] = measured
                for phase in ('compile', 'elf', 'execute'):
                    if (f'compiler-phase:{phase}\n').encode() in steps.splitlines(keepends=True):
                        outcome['phase'] = phase
        require(code == 0 and state['Status'] == 'exited' and outcome['exit_code'] == 0 and not state['OOMKilled']
                and not state.get('Error') and marker.read_bytes() == b'synthetic-input\n' and
                {p.name for p in source.iterdir()} == {'marker', 'probe.c'}, 'prepared-root controls or compiler failed')
        inspect_probe(final, image, source, script=script, tmpfs=COMPILER_TMPFS)
        match = re.fullmatch(rb'compiler-phase:compile\ncompiler-phase:elf\ncompiler-phase:execute\n'
                             rb'native-binary-sha256=([0-9a-f]{64})\n', steps) if 'inventory_sha256' in outcome else None
        require(match, 'invalid native compiler proof output')
        outcome.update(binary_sha256=match[1].decode(), behavior='passed', phase='completed')
        return outcome
    finally:
        remove_probe(runtime, name, cid, image)
        outcome['teardown'] = True


def remove_probe(runtime, name, cid, image):
    # A failed create may have left a container. Verify provenance before
    # deleting it and distinguish a failed lookup from confirmed absence.
    code, raw = runtime.command(['/usr/bin/docker', 'container', 'inspect', name], check=False)
    if code == 0:
        actual = decode(raw)[0]
        require(actual['Image'] == image and actual['Config']['Labels'].get('org.podcairn.workspace') == 'synthetic' and
                (not ID.fullmatch(cid or '') or actual['Id'] == cid), 'refuse cleanup of unrelated container')
        runtime.docker('rm', '-f', actual['Id'])
    require(not runtime.docker('container', 'ls', '-a', '--filter', 'name=^/'+name+'$',
                               '--format', '{{.ID}}').strip(), 'workspace teardown failed')


def probe(runtime, arch, image, work, receipt, *, plan_inputs=None, build=None):
    source = work / 'input'; source.mkdir(mode=0o755)
    marker = source / 'marker'; marker.write_bytes(b'synthetic-input\n'); marker.chmod(0o666)
    name = 'podcairn-workspace-' + secrets.token_hex(12)
    cid = None
    try:
        cid = runtime.docker(*probe_args(image, arch, name, source)).decode().strip()
        require(ID.fullmatch(cid), 'invalid synthetic container ID')
        inspect_probe(runtime.inspect('container', cid), image, source, check_apparmor=False)
        receipt['configured_controls'] = True
        output = runtime.docker('start', '--attach', cid, timeout=30)
        require(output == b'normal-workspace-controls-ok\n', 'synthetic workspace did not pass controls')
        running = runtime.inspect('container', cid)
        inspect_probe(running, image, source, check_apparmor=True)
        state = running['State']
        require(state['Status'] == 'exited' and state['ExitCode'] == 0 and not state['OOMKilled'] and
                not state.get('Error') and marker.read_bytes() == b'synthetic-input\n' and
                {p.name for p in source.iterdir()} == {'marker'}, 'synthetic control failure')
        receipt['effective_controls'] = True
        if plan_inputs is not None:
            indexes, output, context = plan_inputs
            raw_status = read_base_status(runtime, cid)
            native = runpy.run_path(str(HERE/'normal-native-inputs.py'))
            plan_work = work/'native-plan'
            plan_work.mkdir(mode=0o700)
            plan, config, verified, spec = native['prepare'](indexes, raw_status, arch, context, plan_work, 'build')
            plan['base'] = receipt['base']
            mirror, plan['acquisition'] = native['acquire_transaction'](plan, config, verified, spec, plan_work)
            data = canonical(plan) + b'\n'
            require(len(data) <= 4*MIB, 'native input plan exceeds limit')
            with output.open('xb') as f:
                f.write(data)
            receipt['native_plan_sha256'] = digest(data)
            installation = {'status': 'failed', 'runtime_driver': receipt['runtime']['driver'],
                            'snapshot_cleanup': False}
            receipt['installation'] = installation
            if build is not None:
                ffmpeg, native_output = build
                producer = runpy.run_path(str(HERE/'native-producer.py'))
                producer['produce'](runtime, arch, receipt['base'], plan, spec, mirror, indexes, raw_status,
                                    context, ffmpeg, work, native_output, installation,
                                    write_control=write_installer_control)
            else:
                with NATIVE_ROOT['prepare'](runtime, arch, receipt['base'], mirror, plan, spec, INPUT['SUITES'],
                                            work, installation, write_control=write_installer_control) as prepared:
                    installation['compiler_probe'] = probe_prepared(runtime, arch, prepared, work, plan, installation)
                installation['status'] = 'completed'

    finally:
        remove_probe(runtime, name, cid, image)
        receipt['teardown'] = True


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch', choices=ARCHES); p.add_argument('revision'); p.add_argument('tree')
    p.add_argument('run_id'); p.add_argument('run_attempt'); p.add_argument('output', type=Path)
    p.add_argument('--indexes', type=Path); p.add_argument('--plan-output', type=Path)
    p.add_argument('--require-maintained-runtime', action='store_true')
    p.add_argument('--ffmpeg-inputs', type=Path); p.add_argument('--build-output', type=Path)
    a = p.parse_args()
    require((a.indexes is None) == (a.plan_output is None), 'incomplete native plan context')
    if a.plan_output is not None:
        require(not a.plan_output.exists(), 'native plan output already exists')
    require((a.ffmpeg_inputs is None) == (a.build_output is None)
            and (a.build_output is None or a.indexes is not None), 'incomplete native build inputs')
    build = None
    if a.build_output is not None:
        runner_temp = Path(os.environ['RUNNER_TEMP']).resolve()
        target = a.build_output
        require(target.is_absolute() and target.parent.resolve().is_relative_to(runner_temp)
                and not target.exists() and not target.is_symlink(), 'invalid native build output path')
        build = (a.ffmpeg_inputs, target)
    require(platform.system() == 'Linux' and platform.machine() == ARCHES[a.arch] and os.geteuid() != 0 and
            os.environ.get('GITHUB_ACTIONS') == 'true' and os.environ.get('RUNNER_ENVIRONMENT') == 'github-hosted' and
            os.environ.get('RUNNER_OS') == 'Linux' and os.environ.get('RUNNER_ARCH') == {'amd64':'X64','arm64':'ARM64'}[a.arch] and
            all(re.fullmatch(r'[0-9a-f]{40}', x) for x in (a.revision, a.tree)) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}', x) for x in (a.run_id, a.run_attempt)), 'invalid normal hosted workspace context')
    require(not a.output.exists(), 'workspace receipt already exists')
    receipt = {'kind': 'normal-trusted-workspace-package-installation', 'admission': 'not-qualified',
               'experimental_containment': 'not-demonstrated', 'candidate_execution': 'not-run',
               'architecture': a.arch, 'revision': a.revision, 'tree': a.tree, 'run_id': a.run_id, 'run_attempt': a.run_attempt,
               'kernel': platform.release(), 'observed_at': dt.datetime.now(dt.timezone.utc).isoformat(),
               'configured_controls': False, 'effective_controls': False, 'teardown': False, 'image_cleanup': False}
    # Only public versioned runner identity, never runner name, machine ID or environment dump.
    image_version = os.environ.get('ImageVersion', '')
    try:
        require(re.fullmatch(r'\d{8}\.\d+\.\d+', image_version), 'missing hosted image version')
        receipt['image_version'] = image_version
        with tempfile.TemporaryDirectory(prefix='podcairn-normal-workspace-', dir=os.environ['RUNNER_TEMP']) as tmp:
            work = Path(tmp); runtime = LocalRuntime(work)
            receipt['runtime'] = runtime.observe(a.arch)
            if a.require_maintained_runtime:
                receipt['runtime']['maintained_branch'] = maintained_runtime(receipt['runtime'])
                require(receipt['runtime']['maintained_branch'], 'build runtime outside the reviewed tool branches')
            tag = 'podcairn-workspace:' + secrets.token_hex(12)
            code, _ = runtime.command(['/usr/bin/docker', 'image', 'inspect', tag], check=False)
            require(code != 0, 'unexpected preexisting workspace image')
            try:
                runtime.acquire(a.arch, tag, receipt)
                context={k:getattr(a,k) for k in ('revision','tree','run_id','run_attempt')}
                plan_inputs=None if a.indexes is None else (a.indexes, a.plan_output, context)
                probe(runtime, a.arch, receipt['base']['image'], work, receipt, plan_inputs=plan_inputs, build=build)
            finally:
                bound = receipt.get('base', {}).get('image')
                removed = remove_own_tag(runtime, tag, bound)
                # An unverified tag is left for runner teardown; a verified image whose
                # tag now names something else is a refusal in its own right.
                require(removed is not False or bound is None, 'workspace image tag no longer names the verified image')
                if removed is not False:
                    require(not runtime.docker('image', 'ls', '--filter', 'reference='+tag, '--format', '{{.ID}}').strip(), 'workspace image tag cleanup failed')
                    receipt['image_cleanup'] = True
        receipt['status'] = 'observed'
    except BaseException as e:
        # Keep bounded failure class, not arbitrary paths, command arguments,
        # tokens or daemon output. This remains a refused qualification.
        receipt['status'] = 'failed'; receipt['error_kind'] = type(e).__name__
        # Checked refusals carry fixed literal messages and classified values,
        # never paths, arguments or daemon output; surface them for diagnosis.
        reason = refusal_reason(e)
        if reason is not None:
            receipt['refusal'] = reason
        raise SystemExit('Native workspace failed' + (f': {reason}' if reason else '') +
                         '. See the bounded workspace receipt.') from None
    finally:
        with a.output.open('xb') as f:
            f.write(canonical(receipt) + b'\n')


if __name__ == '__main__':
    main()
