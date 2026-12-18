#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Exercise the normal, trusted local container workspace (not an experiment).

Only an immutable official Debian base and fixed synthetic inputs are used by
this probe. No candidate executable, maintainer script or host policy change.
The provider/vendor runtime is a trust assumption, not an outer sandbox.
"""
import argparse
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
INPUT = runpy.run_path(str(HERE / 'debian-inputs.py'))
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
    return {'manifest': expected, 'config': config_id, 'diff_ids': diffids, 'expanded_bytes': expanded}


class LocalRuntime:
    def __init__(self, work):
        # Do not forward the Actions environment, Docker contexts, registry
        # credentials, proxy variables, or local configuration into a command.
        self.work = work
        home = work / 'home'; home.mkdir(mode=0o700)
        self.env = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'LC_ALL': 'C', 'HOME': str(home),
                    'DOCKER_CONFIG': str(home), 'DOCKER_HOST': 'unix:///var/run/docker.sock'}
        require(stat.S_ISSOCK(Path('/var/run/docker.sock').stat().st_mode), 'local Docker socket required')

    def command(self, args, *, timeout=30, check=True, limit=META):
        def bounds():
            resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
            resource.setrlimit(resource.RLIMIT_FSIZE, (limit, limit))
        # Never publish raw daemon errors, arbitrary registry responses, or
        # full inspect output (which may contain unrelated host information).
        with tempfile.TemporaryFile(dir=self.work) as out, tempfile.TemporaryFile(dir=self.work) as err:
            result = subprocess.run(args, env=self.env, stdout=out, stderr=err, stdin=subprocess.DEVNULL,
                                    timeout=timeout, preexec_fn=bounds)
            require(out.tell() < limit and err.tell() < limit, 'runtime command output exceeded bound')
            if check:
                require(result.returncode == 0, 'local runtime operation failed: ' + args[0].rsplit('/', 1)[-1] + ' ' + args[1])
            out.seek(0)
            return result.returncode, out.read()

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
        security = info.get('SecurityOptions') or []
        require(any(s.startswith('name=seccomp') for s in security) and
                not any(s.startswith(('name=rootless', 'name=userns')) for s in security), 'unexpected host runtime security configuration')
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
        return {'versions': versions, 'driver': info['Driver'], 'cgroup': '2',
                'local_unix_service': True, 'provider_trusted': True,
                'security_options': sorted(x.split(',')[0] for x in security if x.split(',')[0] in ('name=seccomp', 'name=apparmor', 'name=selinux', 'name=cgroupns'))}

    def acquire(self, arch, tag, observed):
        spec, _, _, _ = INPUT['frozen_context'](HERE / 'debian-inputs.json', arch)
        expected = spec['images'][INPUT['IMAGES'][0]]['platforms'][arch]
        dest = self.work / 'base'; dest.mkdir(mode=0o700)
        _, version = self.command(['/usr/bin/skopeo', '--version'])
        match = re.fullmatch(rb'skopeo version (\d+)\.(\d+)\.(\d+)\n?', version)
        require(match and tuple(map(int, match.groups())) >= (1, 13, 3), 'unsupported image transport')
        # Fixed origin only; transport runs before the workspace and receives
        # no credentials. Require the original manifest and blob identities.
        self.command(['/usr/bin/skopeo', 'copy', '--preserve-digests', '--src-no-creds',
                      '--override-os', 'linux', '--override-arch', arch, 'docker://' + BASE + '@' + expected,
                      'dir:' + str(dest)], timeout=240, limit=LIMIT)
        archive = self.work / 'base.tar'
        # Preserve the immutable public manifest for exact descriptor diagnosis,
        # including a failure before any image is loaded.
        file_identity(dest / 'manifest.json', META, expected)
        observed['pinned_public_manifest'] = decode((dest / 'manifest.json').read_bytes())
        receipt = base_load_archive(dest, expected, arch, tag, archive)
        receipt['transport_version'] = version.decode().strip()
        observed['base'] = receipt  # retain identity before load, including failure
        self.docker('load', '--input', str(archive), timeout=120)
        image = self.inspect('image', tag)
        require(image['Id'] == receipt['config'] and image.get('Os') == 'linux' and image.get('Architecture') == arch and
                image.get('RootFS', {}).get('Layers') == receipt['diff_ids'], 'loaded base differs from verified image')
        return receipt


# Fixed probe: no candidate data or project-provided commands. The input is
# deliberately writable by mode, so denial proves the mounted read-only view.
PROBE = r'''set -eu
[ "$(id -u):$(id -g)" = 65534:65534 ]
grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status
grep -Eq '^Seccomp:[[:space:]]+2$' /proc/self/status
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


def probe_args(image, arch, name, source):
    require(DIGEST.fullmatch(image) and arch in ARCHES and re.fullmatch(r'podcairn-workspace-[0-9a-f]{24}', name) and
            source.is_absolute() and not any(x in str(source) for x in ',\n\r'), 'invalid synthetic workspace inputs')
    return ['create', '--name', name, '--label', 'org.podcairn.workspace=synthetic', '--platform', 'linux/' + arch,
            '--pull', 'never', '--network', 'none', '--ipc', 'private', '--read-only', '--user', '65534:65534',
            '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges', '--pids-limit', '32', '--memory', '256m',
            '--memory-swap', '256m', '--cpus', '1', '--shm-size', '16m', '--ulimit', 'fsize=1048576:1048576',
            '--ulimit', 'core=0:0', '--ulimit', 'nofile=64:64', '--log-driver', 'none', '--no-healthcheck',
            '--stop-timeout', '5', '--workdir', '/work', '--env', 'HOME=/work', '--env', 'LC_ALL=C',
            '--mount', f'type=bind,src={source},dst=/input,readonly',
            *[x for p, flags in TMPFS.items() for x in ('--tmpfs', p + ':' + flags)],
            '--entrypoint', '/bin/bash', image, '-ec', PROBE]


def inspect_probe(value, image, source):
    h, c = value['HostConfig'], value['Config']
    require(value['Image'] == image and c['User'] == '65534:65534' and c['Entrypoint'] == ['/bin/bash'] and
            c['Cmd'] == ['-ec', PROBE] and c['WorkingDir'] == '/work' and
            h['NetworkMode'] == 'none' and h['IpcMode'] == 'private' and h['ReadonlyRootfs'] is True and
            h['Privileged'] is False and h['CapDrop'] == ['ALL'] and not h.get('CapAdd') and
            h['SecurityOpt'] in (['no-new-privileges'], ['no-new-privileges:true']) and
            h['PidsLimit'] == 32 and h['Memory'] == h['MemorySwap'] == 256 * MIB and h['NanoCpus'] == 1000000000 and
            h['ShmSize'] == 16 * MIB and h['LogConfig']['Type'] == 'none' and
            all(not h.get(k) for k in ('PidMode', 'UTSMode', 'UsernsMode', 'Devices', 'DeviceRequests', 'DeviceCgroupRules', 'PortBindings', 'PublishAllPorts', 'ExtraHosts', 'VolumesFrom', 'Binds')) and
            h['Tmpfs'] == TMPFS, 'unexpected actual workspace configuration')
    limits = {x['Name']: (x['Soft'], x['Hard']) for x in h['Ulimits']}
    require(limits == {'fsize': (MIB, MIB), 'core': (0, 0), 'nofile': (64, 64)}, 'unexpected workspace resource limits')
    mounts = value['Mounts']
    # Docker versions differ in whether tmpfs appears in this list. The
    # HostConfig map and actual mounted filesystem are separately checked.
    binds = [x for x in mounts if x['Type'] == 'bind']
    require(len(binds) == 1 and binds[0]['Source'] == str(source) and binds[0]['Destination'] == '/input' and
            binds[0]['RW'] is False and all(x['Type'] == 'bind' or (x['Type'] == 'tmpfs' and x['Destination'] in TMPFS)
                                             for x in mounts), 'unexpected workspace mounts')
    require(all(x.split('=', 1)[0] in ('PATH', 'HOME', 'LC_ALL') for x in c['Env']), 'unexpected workspace environment')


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


def probe(runtime, arch, image, work, receipt, *, plan_inputs=None):
    source = work / 'input'; source.mkdir(mode=0o755)
    marker = source / 'marker'; marker.write_bytes(b'synthetic-input\n'); marker.chmod(0o666)
    name = 'podcairn-workspace-' + secrets.token_hex(12)
    cid = None
    try:
        cid = runtime.docker(*probe_args(image, arch, name, source)).decode().strip()
        require(ID.fullmatch(cid), 'invalid synthetic container ID')
        inspect_probe(runtime.inspect('container', cid), image, source)
        receipt['configured_controls'] = True
        output = runtime.docker('start', '--attach', cid, timeout=30)
        require(output == b'normal-workspace-controls-ok\n', 'synthetic workspace did not pass controls')
        state = runtime.inspect('container', cid)['State']
        require(state['Status'] == 'exited' and state['ExitCode'] == 0 and not state['OOMKilled'] and
                not state.get('Error') and marker.read_bytes() == b'synthetic-input\n' and
                {p.name for p in source.iterdir()} == {'marker'}, 'synthetic control failure')
        receipt['effective_controls'] = True
        if plan_inputs is not None:
            indexes, output, context = plan_inputs
            raw_status=read_base_status(runtime,cid)
            native=runpy.run_path(str(HERE/'normal-native-inputs.py'))
            plan_work=work/'native-plan'; plan_work.mkdir(mode=0o700)
            plan, config, verified, spec=native['prepare'](indexes,raw_status,arch,context,plan_work)
            plan['base']=receipt['base']
            # Acquire only this real transaction, not the previous empty-base
            # diagnostic selection. No package code is executed here.
            _, acquisition=native['acquire_transaction'](plan,config,verified,spec,plan_work)
            plan['acquisition']=acquisition
            data=canonical(plan)+b'\n'
            require(len(data)<=4*MIB,'native input plan exceeds limit')
            with output.open('xb') as f: f.write(data)
            receipt['native_plan_sha256']=digest(data)
    finally:
        # A failed create may have left a container. Resolve only our fresh
        # name and remove it only when its label and image match this probe.
        code, raw = runtime.command(['/usr/bin/docker', 'container', 'inspect', name], check=False)
        if code == 0:
            actual = decode(raw)[0]
            require(actual['Image'] == image and actual['Config']['Labels'].get('org.podcairn.workspace') == 'synthetic' and
                    (cid is None or actual['Id'] == cid), 'refuse cleanup of unrelated container')
            runtime.docker('rm', '-f', actual['Id'])
        code, _ = runtime.command(['/usr/bin/docker', 'container', 'inspect', name], check=False)
        require(code != 0 and not runtime.docker('container', 'ls', '-a', '--filter', 'name=^/'+name+'$', '--format', '{{.ID}}').strip(), 'synthetic workspace teardown failed')
        receipt['teardown'] = True


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch', choices=ARCHES); p.add_argument('revision'); p.add_argument('tree')
    p.add_argument('run_id'); p.add_argument('run_attempt'); p.add_argument('output', type=Path)
    p.add_argument('--indexes', type=Path); p.add_argument('--plan-output', type=Path)
    a = p.parse_args()
    require((a.indexes is None)==(a.plan_output is None), 'incomplete native plan context')
    if a.plan_output is not None: require(not a.plan_output.exists(), 'native plan output already exists')
    require(platform.system() == 'Linux' and platform.machine() == ARCHES[a.arch] and os.geteuid() != 0 and
            os.environ.get('GITHUB_ACTIONS') == 'true' and os.environ.get('RUNNER_ENVIRONMENT') == 'github-hosted' and
            os.environ.get('RUNNER_OS') == 'Linux' and os.environ.get('RUNNER_ARCH') == {'amd64':'X64','arm64':'ARM64'}[a.arch] and
            all(re.fullmatch(r'[0-9a-f]{40}', x) for x in (a.revision, a.tree)) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}', x) for x in (a.run_id, a.run_attempt)), 'invalid normal hosted workspace context')
    require(not a.output.exists(), 'workspace receipt already exists')
    receipt = {'kind': 'normal-trusted-workspace-synthetic-preflight', 'admission': 'not-qualified',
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
            tag = 'podcairn-workspace:' + secrets.token_hex(12)
            code, _ = runtime.command(['/usr/bin/docker', 'image', 'inspect', tag], check=False)
            require(code != 0, 'unexpected preexisting workspace image')
            try:
                runtime.acquire(a.arch, tag, receipt)
                context={k:getattr(a,k) for k in ('revision','tree','run_id','run_attempt')}
                plan_inputs=None if a.indexes is None else (a.indexes,a.plan_output,context)
                probe(runtime, a.arch, receipt['base']['config'], work, receipt, plan_inputs=plan_inputs)
            finally:
                code, raw = runtime.command(['/usr/bin/docker', 'image', 'inspect', tag], check=False)
                if code == 0:
                    require('base' in receipt and decode(raw)[0]['Id'] == receipt['base']['config'], 'refuse cleanup of unrelated image')
                    runtime.docker('image', 'rm', tag)
                require(not runtime.docker('image', 'ls', '--filter', 'reference='+tag, '--format', '{{.ID}}').strip(), 'workspace image tag cleanup failed')
                receipt['image_cleanup'] = True
        receipt['status'] = 'observed'
    except BaseException as e:
        # Keep bounded failure class, not arbitrary paths, command arguments,
        # tokens or daemon output. This remains a refused qualification.
        receipt['status'] = 'failed'; receipt['error_kind'] = type(e).__name__
        raise
    finally:
        with a.output.open('xb') as f:
            f.write(canonical(receipt) + b'\n')


if __name__ == '__main__':
    main()
