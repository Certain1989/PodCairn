#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Provision and prove a disposable Docker build root on a native runner."""
import contextlib
import hashlib
from pathlib import Path
import re
import resource
import secrets
import shutil
import subprocess
import tempfile
import time

MIB = 1024 * 1024
LAYER_LIMIT = 3072 * MIB
FREE_RESERVE = 3072 * MIB
SAMPLE_SECONDS = 5
OUTPUT_LIMIT = 4 * MIB
ROOT_MEMORY = 4096 * MIB
ROOT_LIMITS = {'fsize': 1024 * MIB, 'core': 0, 'nofile': 256}
CAPS = {'CHOWN': 0, 'DAC_OVERRIDE': 1, 'FOWNER': 3, 'FSETID': 4, 'SETGID': 6, 'SETUID': 7}
DIGEST = re.compile(r'sha256:[0-9a-f]{64}\Z')
CONTAINER_ID = re.compile(r'[0-9a-f]{64}\Z')
PACKAGE = re.compile(r'[a-z0-9][a-z0-9+.-]*\Z')
VERSION = re.compile(r'[0-9][0-9A-Za-z.+:~\-]*\Z')
PATH_ENV = 'PATH=/usr/sbin:/usr/bin:/sbin:/bin'
LABEL = 'org.podcairn.workspace'
ROLE = 'vendor-provisioning'
PHASES = ('controls', 'service-policy', 'apt-update', 'apt-install', 'inventory')
INVENTORY = r"""test -z "$(dpkg --print-foreign-architectures)"
printf '%s\n' package-inventory-begin
dpkg-query -W -f='${db:Status-Abbrev}\t${Package}\t${Architecture}\t${Version}\t${source:Package}\t${source:Version}\n'
printf '%s\n' package-inventory-end
"""
PROVISION = r"""set -eu
printf '%s\n' phase:controls
[ "$(id -u):$(id -g)" = 0:0 ]
grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status
grep -Eq '^Seccomp:[[:space:]]+2$' /proc/self/status
grep -Fxq 'docker-default (enforce)' /proc/self/attr/current
grep -Eiq '^CapAmb:[[:space:]]+0+$' /proc/self/status
[ "$(ls -1 /sys/class/net)" = lo ]
[ "$(wc -l < /proc/net/route)" = 1 ]
for socket in /run/docker.sock /run/containerd/containerd.sock; do [ ! -e "$socket" ]; done
[ "$(cat /sys/fs/cgroup/memory.max)" = 4294967296 ]
[ "$(cat /sys/fs/cgroup/memory.swap.max)" = 0 ]
[ "$(cat /sys/fs/cgroup/pids.max)" = 128 ]
[ "$(cat /sys/fs/cgroup/cpu.max)" = '200000 100000' ]
[ "$(ulimit -f)" = 1048576 ]
[ "$(ulimit -c)" = 0 ]
[ "$(ulimit -n)" = 256 ]
awk '$5=="/" && $6 ~ /(^|,)rw(,|$)/ {ok=1} END {exit !ok}' /proc/self/mountinfo
for path in /input/mirror /input/control; do
    awk -v path="$path" '$5==path && $6 ~ /(^|,)ro(,|$)/ {ok=1} END {exit !ok}' /proc/self/mountinfo
    if touch "$path/write-probe" 2>/dev/null; then exit 31; fi
done
export APT_CONFIG=/input/control/apt.conf LC_ALL=C HOME=/root DEBIAN_FRONTEND=noninteractive
printf '%s\n' phase:service-policy
policy=/usr/sbin/policy-rc.d
created=0
if [ -e "$policy" ] || [ -L "$policy" ]; then
    [ -f "$policy" ] && [ ! -L "$policy" ] && [ -x "$policy" ]
    [ "$(stat -c '%u:%g:%h' "$policy")" = 0:0:1 ]
    [ "$(stat -c '%s' "$policy")" -le 4096 ]
    mode="$(stat -c '%a' "$policy")"
    [ "$((0$mode & 0022))" -eq 0 ]
    # The official image uses a shell hook that only refuses service starts.
    # Accept an optional comment header without executing an unknown program.
    awk 'NR==1 {if ($0 != "#!/bin/sh") exit 1; next}
         /^[ \t]*(#.*)?$/ {next}
         /^[ \t]*exit[ \t]+101[ \t]*$/ && !refused {refused=1; next}
         {bad=1; exit} END {exit !(refused && !bad)}' "$policy"
else
    install -o root -g root -m 0555 /input/control/policy-rc.d "$policy"
    created=1
fi
printf '%s\n' phase:apt-update
/usr/bin/apt-get -qq update
printf '%s\n' phase:apt-install
/usr/bin/apt-get -q --no-install-recommends --no-remove -y install "$@"
/usr/bin/apt-get -qq clean
if [ "$created" = 1 ]; then rm -- "$policy"; fi
rm -rf /var/lib/apt/lists/*
printf '%s\n' phase:inventory
"""


def require(ok, message):
    if not ok:
        raise ValueError(message)


def versions(plan):
    result = {}
    for row in plan['packages']:
        name, version = row['name'], row['version']
        require(PACKAGE.fullmatch(name) and VERSION.fullmatch(version) and name not in result,
                'invalid or duplicate signed package identity')
        result[name] = version
    require(0 < len(result) <= 1024, 'invalid signed package count')
    return result


def installer_script():
    mask = sum(1 << bit for bit in CAPS.values())
    cap_checks = ''.join(f"grep -Eiq '^{field}:[[:space:]]+0*{mask:x}$' /proc/self/status\n"
                         for field in ('CapEff', 'CapPrm', 'CapBnd'))
    return PROVISION.replace('export APT_CONFIG=', cap_checks + 'export APT_CONFIG=', 1) + INVENTORY


def readonly_bind(source, target):
    require(source.is_absolute() and not re.search(r'[,\r\n]', str(source)), 'invalid readonly bind path')
    return f'type=bind,src={source},dst={target},readonly,bind-propagation=rprivate,bind-recursive=readonly'


def inspect_config(value, image, mirror, control, command, *, started):
    h, c = value['HostConfig'], value['Config']
    caps = h.get('CapAdd') or []
    require(value['Image'] == image and (not started or value['AppArmorProfile'] == 'docker-default')
            and c['User'] == '0:0' and c['Entrypoint'] == ['/bin/bash'] and c['Cmd'] == command
            and c['WorkingDir'] == '/' and c['Env'] == [PATH_ENV]
            and not any(c.get(k) for k in ('Volumes', 'OnBuild', 'Healthcheck'))
            and h['NetworkMode'] == 'none' and h['IpcMode'] == 'private'
            and h['Privileged'] is False and h['ReadonlyRootfs'] is False
            and h['SecurityOpt'] in (['no-new-privileges'], ['no-new-privileges:true'])
            and h['CapDrop'] == ['ALL'] and len(caps) == len(CAPS)
            and {cap.upper().removeprefix('CAP_') for cap in caps} == set(CAPS)
            and h['PidsLimit'] == 128 and h['Memory'] == h['MemorySwap'] == ROOT_MEMORY
            and h['NanoCpus'] == 2_000_000_000 and h['ShmSize'] == 16 * MIB
            and h['LogConfig']['Type'] == 'none'
            and not any(h.get(k) for k in ('PidMode', 'UTSMode', 'UsernsMode', 'Devices', 'DeviceRequests',
                                            'DeviceCgroupRules', 'PortBindings', 'PublishAllPorts',
                                            'ExtraHosts', 'VolumesFrom', 'Binds', 'Tmpfs', 'StorageOpt')),
            'unexpected configured vendor container controls')
    limits = h['Ulimits']
    require(len(limits) == len(ROOT_LIMITS)
            and {item['Name']: (item['Soft'], item['Hard']) for item in limits}
            == {name: (bound, bound) for name, bound in ROOT_LIMITS.items()},
            'unexpected vendor container ulimits')
    mounts = value['Mounts']
    expected = {(str(mirror), '/input/mirror'), (str(control), '/input/control')}
    require(len(mounts) == len(expected)
            and {(m['Source'], m['Destination']) for m in mounts} == expected
            and all(m['Type'] == 'bind' and m['RW'] is False and m.get('Propagation') == 'rprivate'
                    for m in mounts), 'unexpected vendor container mounts')


def record_sample(stats, layer, devices, *, initial=False, measured=True):
    require(type(layer) is int and layer >= 0 and devices
            and all(type(free) is int and free >= 0 for free in devices.values()),
            'missing provisioning storage telemetry')
    stats['samples'] = stats.get('samples', 0) + 1
    stats['measured_samples'] = stats.get('measured_samples', 0) + (1 if measured else 0)
    stats['peak_layer_bytes'] = max(stats.get('peak_layer_bytes', 0), layer)
    minimum = min(devices.values())
    stats['min_free_bytes'] = min(stats.get('min_free_bytes', minimum), minimum)
    stats['last'] = {'layer_bytes': layer, 'devices_free_bytes': devices, 'measured': measured}
    if initial:
        stats['initial'] = stats['last']
    if layer >= LAYER_LIMIT:
        stats['failure'] = 'layer-threshold'
        raise ValueError('provisioning writable-layer threshold reached')
    if minimum < FREE_RESERVE + (LAYER_LIMIT if initial else 0):
        stats['failure'] = 'device-reserve'
        raise ValueError('provisioning device reserve exhausted')


def monitor(process, sample, timeout):
    deadline = time.monotonic() + timeout
    sample()
    while (remaining := deadline - time.monotonic()) > 0:
        try:
            status = process.wait(timeout=min(remaining, SAMPLE_SECONDS))
        except subprocess.TimeoutExpired:
            sample()
        else:
            sample(terminal=True)
            return status
    raise ValueError('provisioning process deadline exceeded')


def run_monitored(runtime, args, sample, timeout):
    def bounds():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (OUTPUT_LIMIT, OUTPUT_LIMIT))

    with tempfile.TemporaryFile(dir=runtime.work) as log:
        with subprocess.Popen(['/usr/bin/docker', *args], env=runtime.env, stdin=subprocess.DEVNULL,
                              stdout=log, stderr=subprocess.STDOUT, preexec_fn=bounds) as process:
            try:
                status = monitor(process, sample, timeout)
            finally:
                if process.poll() is None:
                    process.kill()
                    process.wait(timeout=5)
        require(log.tell() < OUTPUT_LIMIT, 'provisioning command output exceeded bound')
        log.seek(0)
        return status, log.read()


def storage_devices(runtime, driver):
    root = runtime.docker('info', '--format', '{{.DockerRootDir}}', timeout=8).decode().strip()
    require(root == '/var/lib/docker', 'unexpected managed daemon storage root')
    devices = {'docker': Path(root), 'runner_temp': runtime.work}
    if driver == 'overlayfs':
        devices['containerd'] = Path('/var/lib/containerd')
    return devices


TELEMETRY_MISSES = 3
TERMINAL_ATTEMPTS = 3


def device_free(devices, stats):
    try:
        return {name: shutil.disk_usage(path).free for name, path in devices.items()}
    except OSError:
        stats['failure'] = 'telemetry-unavailable'
        raise ValueError('unavailable provisioning storage telemetry') from None


def sample_storage(runtime, cid, devices, stats, *, initial=False, terminal=False):
    """Record one storage sample.

    Device reserves are measured on every sample, before and after the slow
    writable-layer query. While the process runs, a short run of missed layer
    measurements is tolerated; the initial and terminal samples must measure.
    """
    before = device_free(devices, stats)
    layer = None
    for _ in range(TERMINAL_ATTEMPTS if terminal else 1):
        try:
            # Size accounting can be slow under the containerd image store.
            layer_text = runtime.docker('container', 'inspect', '--size', '--format', '{{.SizeRw}}',
                                        cid, timeout=20).decode().strip()
            require(re.fullmatch(r'[0-9]{1,15}', layer_text), 'missing writable-layer size')
            layer = int(layer_text)
            break
        except (OSError, ValueError, subprocess.SubprocessError):
            stats['telemetry_misses'] = stats.get('telemetry_misses', 0) + 1
    after = device_free(devices, stats)
    free = {name: min(before[name], after[name]) for name in before}
    if layer is None:
        stats['consecutive_misses'] = stats.get('consecutive_misses', 0) + 1
        if initial or terminal or stats['consecutive_misses'] >= TELEMETRY_MISSES:
            stats['failure'] = 'telemetry-unavailable'
            raise ValueError('unavailable provisioning storage telemetry')
        # Enforce the reserve now; the stale layer size is never a final measurement.
        record_sample(stats, stats['last']['layer_bytes'], free, measured=False)
        return
    stats['consecutive_misses'] = 0
    record_sample(stats, layer, free, initial=initial)


def public_failure(output, plan):
    phase = 'start'
    facts = set()
    packages = versions(plan)
    for line in output.decode('ascii', errors='replace').splitlines():
        if line.startswith('phase:') and line[6:] in PHASES:
            phase = line[6:]
        match = re.fullmatch(r'dpkg: error processing package ([a-z0-9][a-z0-9+.-]*)(?::[a-z0-9]+)? '
                             r'\(--(configure|unpack|remove|purge|triggers-only)\):', line)
        if match and match[1] in packages:
            facts.add(f'{match[1]}={packages[match[1]]}:{match[2]}')
        match = re.fullmatch(r' installed ([a-z0-9][a-z0-9+.-]*) package '
                             r'(pre-installation|post-installation|pre-removal|post-removal) script subprocess '
                             r'returned error exit status ([1-9][0-9]{0,2})', line)
        if match and match[1] in packages and int(match[3]) <= 255:
            facts.add(f'{match[1]}={packages[match[1]]}:{match[2]}:exit-{match[3]}')
        if 'Permission denied' in line:
            facts.add('EACCES')
        if 'No space left on device' in line:
            facts.add('ENOSPC')
        if 'Operation not permitted' in line:
            facts.add('EPERM')
        if 'Read-only file system' in line:
            facts.add('EROFS')
    return {'phase': phase, 'facts': sorted(facts)[:16]}


def inventory(output, plan):
    begin, end = b'package-inventory-begin\n', b'package-inventory-end\n'
    require(output.count(begin) == output.count(end) == 1, 'missing or repeated package inventory')
    before, _, remaining = output.partition(begin)
    raw, _, after = remaining.partition(end)
    require(end not in before and not after and len(raw) < MIB, 'invalid package inventory framing')
    rows = []
    for line in raw.decode('utf-8').splitlines():
        fields = line.split('\t')
        require(len(fields) == 6 and fields[0] == 'ii ', 'incomplete installed package configuration')
        rows.append(tuple(fields[1:]))
    expected = {(p['name'], p['architecture'], p['version'], p['source'], p['source_version'])
                for p in plan['packages']}
    require(len(rows) == len(expected) and set(rows) == expected, 'installed packages differ from signed plan')
    return hashlib.sha256(''.join('\t'.join(row) + '\n' for row in sorted(rows)).encode()).hexdigest()


def prepared_identity(value, base, arch, image_id):
    c = value['Config']
    layers = value['RootFS']['Layers']
    original = base['diff_ids']
    require(value['Id'] == image_id and image_id != base['image']
            and value['Architecture'] == arch and value['Os'] == 'linux'
            and layers[:-1] == original and DIGEST.fullmatch(layers[-1]) and layers[-1] not in original
            and c['User'] == '65534:65534' and c['WorkingDir'] == '/' and c['Env'] == [PATH_ENV]
            and c['Entrypoint'] == ['/usr/bin/false'] and c['Cmd'] == ['--']
            and c.get('Labels', {}).get(LABEL) == ROLE
            and not any(c.get(k) for k in ('Volumes', 'OnBuild', 'Healthcheck', 'ExposedPorts'))
            and type(value['Size']) is int and 0 < value['Size'] < LAYER_LIMIT + 512 * MIB,
            'unexpected prepared image identity or configuration')
    return {'image': image_id, 'layer': layers[-1], 'bytes': value['Size']}


@contextlib.contextmanager
def prepare(runtime, arch, base, mirror, plan, spec, suites, work, receipt, *, write_control):
    image = base['image']
    token = secrets.token_hex(12)
    name = 'podcairn-installer-' + token
    tag = 'podcairn-prepared:' + token
    control = work / 'vendor-control'
    sources = []
    for suite, archive in suites.items():
        stamp = spec['imports'][archive]
        require(re.fullmatch(r'\d{8}T\d{6}Z', stamp), 'invalid offline snapshot stamp')
        sources.append(f'deb [arch={arch} signed-by=/input/mirror/archive-keyring.gpg check-valid-until=no] '
                       f'file:/input/mirror/archive/{archive}/{stamp} {suite} main')
    write_control(control, arch, '\n'.join(sources) + '\n', installer_script())
    control.chmod(0o555)
    (control / 'empty').chmod(0o555)
    (control / 'sources.list').chmod(0o444)
    package_args = [name + '=' + version for name, version in sorted(versions(plan).items())]
    command = ['/input/control/installer.sh', *package_args]
    devices = storage_devices(runtime, receipt['runtime_driver'])
    stats = {'budget_bytes': LAYER_LIMIT, 'reserve_bytes': FREE_RESERVE, 'interval_seconds': SAMPLE_SECONDS}
    receipt['storage'] = stats
    receipt['phase'] = 'configure'
    receipt['container_cleanup'] = False
    cid = image_id = None
    try:
        args = ['create', '--name', name, '--label', f'{LABEL}={ROLE}', '--pull', 'never',
                '--platform', 'linux/' + arch, '--network', 'none', '--ipc', 'private',
                '--user', '0:0', '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges',
                '--pids-limit', '128', '--memory', '4g', '--memory-swap', '4g', '--cpus', '2',
                '--log-driver', 'none', '--shm-size', '16m', '--workdir', '/',
                '--env', PATH_ENV, '--entrypoint', '/bin/bash']
        for cap in CAPS:
            args.extend(('--cap-add', cap))
        for key, bound in ROOT_LIMITS.items():
            args.extend(('--ulimit', f'{key}={bound}:{bound}'))
        for path, target in ((mirror, '/input/mirror'), (control, '/input/control')):
            args.extend(('--mount', readonly_bind(path, target)))
        receipt['phase'] = 'create-container'
        cid = runtime.docker(*args, image, *command).decode().strip()
        require(CONTAINER_ID.fullmatch(cid), 'invalid vendor container ID')
        receipt['phase'] = 'inspect-container'
        inspect_config(runtime.inspect('container', cid), image, mirror, control, command, started=False)
        receipt['configured_controls'] = True
        sample_storage(runtime, cid, devices, stats, initial=True)

        def sample(*, terminal=False):
            sample_storage(runtime, cid, devices, stats, terminal=terminal)

        receipt['phase'] = 'vendor-install'
        status, output = run_monitored(runtime, ['start', '--attach', cid], sample, 1200)
        latest = runtime.inspect('container', cid)
        state = latest['State']
        if status != 0 or state['Status'] != 'exited' or state['ExitCode'] != 0 or state['OOMKilled'] or state['Error']:
            receipt['diagnostic'] = public_failure(output, plan)
            require(type(state['ExitCode']) is int and 0 <= state['ExitCode'] <= 255, 'invalid vendor exit status')
            receipt['diagnostic'].update(exit_code=state['ExitCode'], oom=state['OOMKilled'] is True)
            raise ValueError('offline vendor package transaction failed')

        inspect_config(latest, image, mirror, control, command, started=True)
        receipt['effective_controls'] = True
        receipt['inventory_sha256'] = inventory(output, plan)
        receipt['package_count'] = len(package_args)
        require(stats['last']['measured'] and min(stats['last']['devices_free_bytes'].values()) >=
                FREE_RESERVE + stats['last']['layer_bytes'] + 256 * MIB, 'insufficient snapshot headroom')
        receipt['phase'] = 'snapshot'
        status, output = run_monitored(runtime, [
            'commit', '--change', 'USER 65534:65534', '--change', 'WORKDIR /',
            '--change', 'ENTRYPOINT ["/usr/bin/false"]', '--change', 'CMD ["--"]', cid, tag], sample, 180)
        require(status == 0, 'local prepared image snapshot failed')
        image_id = output.decode().strip()
        require(DIGEST.fullmatch(image_id), 'invalid prepared image ID')
        receipt['prepared'] = prepared_identity(runtime.inspect('image', tag), base, arch, image_id)
        receipt['phase'] = 'prepared-root-probe'
        yield image_id
    finally:
        try:
            code, _ = runtime.command(['/usr/bin/docker', 'container', 'inspect', name], check=False)
            if code == 0:
                value = runtime.inspect('container', name)
                require(value['Image'] == image and value['Config']['Labels'][LABEL] == ROLE
                        and (not CONTAINER_ID.fullmatch(cid or '') or value['Id'] == cid),
                        'refuse cleanup of unrelated vendor container')
                runtime.docker('rm', '-f', value['Id'])
            require(not runtime.docker('container', 'ls', '-a', '--filter', 'name=^/'+name+'$',
                                       '--format', '{{.ID}}').strip(), 'vendor container teardown failed')
            receipt['container_cleanup'] = True
        finally:
            code, _ = runtime.command(['/usr/bin/docker', 'image', 'inspect', tag], check=False)
            if code == 0:
                value = runtime.inspect('image', tag)
                require(value['RootFS']['Layers'][:-1] == base['diff_ids'] and
                        (not DIGEST.fullmatch(image_id or '') or value['Id'] == image_id),
                        'refuse cleanup of unrelated prepared image')
                image_id = value['Id']
                runtime.docker('image', 'rm', tag)
            tagged = runtime.docker('image', 'ls', '--filter', 'reference='+tag, '--format', '{{.ID}}').strip()
            images = runtime.docker('image', 'ls', '-a', '--no-trunc', '--format', '{{.ID}}').decode().splitlines()
            require(not tagged and image_id not in images, 'prepared image teardown failed')
            receipt['snapshot_cleanup'] = True
