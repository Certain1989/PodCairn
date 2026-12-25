#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Compile under a verified prepared root and collect fixed native outputs."""
import io
from pathlib import Path
import re
import runpy
import secrets

HERE = Path(__file__).resolve().parent
OUTPUT = runpy.run_path(str(HERE/'native-build-output.py'))
ROOT = runpy.run_path(str(HERE/'native-build-root.py'))
require = OUTPUT['require']
MIB = 1024 * 1024
MEMORY = 10 * 1024 * MIB
# glibc's recursive iconvdata makefiles exhaust a limit of 256 descriptors.
OPEN_FILES = {'build': 256, 'relink': 512}
SCRATCH = {'/work': 'rw,exec,nosuid,nodev,size=4096m,nr_inodes=131072,mode=0700,uid=65534,gid=65534',
           '/tmp': 'rw,noexec,nosuid,nodev,size=64m,nr_inodes=4096,mode=1777'}
PROFILES = {'build': {'/repository', '/ffmpeg', '/modules', '/sdk'},
            'relink': {'/repository', '/material', '/debian-sources'}}
BUILD_FILES = {
    'podcairn': (0o555, 48*MIB), 'podcairn-ffmpeg': (0o555, 32*MIB),
    'sandbox-test': (0o555, 4*MIB), 'descriptor-test': (0o555, 4*MIB),
    'linked-inputs.tsv': (0o444, MIB), 'ca-certificates.crt': (0o444, MIB),
    'material/ffmpeg-link.map': (0o444, 16*MIB),
}
BUILD_FILES.update({'material/' + name: (0o444, MIB) for name in (
    'binary-sha256', 'compiler-version', 'config.h', 'config_components.h', 'config.mak',
    'configure-arguments', 'configure-summary', 'elf-inventory', 'linker-version')})
BUILD_FILES.update({'notices/' + name: (0o444, MIB) for name in (
    'COPYING.LGPLv2.1', 'COPYING.LGPLv3', 'LICENSE.md', 'CREDITS', 'PodCairn-MIT',
    'debian-libc6-dev.copyright', 'debian-libgcc-14-dev.copyright',
    'debian-GPL-2', 'debian-GPL-3', 'debian-LGPL-2.1', 'debian-LGPL-3')})
RELINK_FILES = {'podcairn-ffmpeg': (0o555, 32*MIB), 'libc.a': (0o444, 64*MIB),
                'ffmpeg-link.map': (0o444, 16*MIB)}
RELINK_FILES.update({name: (0o444, MIB) for name in ('libc-path', 'libc-sha256', 'libc-start.c', 'glibc-version')})
OUTPUTS = {'build': BUILD_FILES, 'relink': RELINK_FILES}
PHASES = {b'native-stage:' + name.encode(): name for name in (
    'go-module-verify', 'go-build', 'ffmpeg-build', 'linked-inventory',
    'native-tests', 'recipient-relink', 'recipient-source-extract', 'recipient-libc-configure',
    'recipient-libc-build', 'recipient-decoder-build', 'recipient-link-check', 'fixed-output')}
FAILURES = {b'Permission denied': 'EACCES', b'No space left on device': 'ENOSPC',
            b'Operation not permitted': 'EPERM', b'Read-only file system': 'EROFS',
            b'Too many open files': 'EMFILE', b'File size limit exceeded': 'EFBIG', b'cannot find -l': 'missing-link-library',
            b'No rule to make target': 'missing-make-target', b'undefined reference': 'undefined-link-symbol',
            b'configure: error:': 'configure-error', b'dpkg-source: error:': 'source-extraction-error'}

CONTROLS = r"""set -euo pipefail
[ "$(id -u):$(id -g)" = 65534:65534 ]
grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status
grep -Eq '^Seccomp:[[:space:]]+2$' /proc/self/status
grep -Fxq 'docker-default (enforce)' /proc/self/attr/current
for field in CapEff CapPrm CapBnd CapAmb; do grep -Eq "^$field:[[:space:]]+0+$" /proc/self/status; done
[ "$(ls -1 /sys/class/net)" = lo ]
[ "$(wc -l < /proc/net/route)" = 1 ]
[ "$(cat /sys/fs/cgroup/memory.max)" = 10737418240 ]
[ "$(cat /sys/fs/cgroup/memory.swap.max)" = 0 ]
[ "$(cat /sys/fs/cgroup/pids.max)" = 256 ]
[ "$(cat /sys/fs/cgroup/cpu.max)" = '400000 100000' ]
[ "$(cat /proc/1/comm)" = bash ]
[ "$(stat -f -c %T /work)" = tmpfs ]
read -r block blocks inodes < <(stat -f -c '%S %b %c' /work)
[ "$((block*blocks))" -eq 4294967296 ]
[ "$inodes" -eq 131072 ]
awk '$5=="/tmp" && $6 ~ /(^|,)noexec(,|$)/ && $6 ~ /(^|,)nosuid(,|$)/ && $6 ~ /(^|,)nodev(,|$)/ {ok=1} END {exit !ok}' /proc/self/mountinfo
[ "$(ulimit -c)" = 0 ]
[ "$1" = 256 ] || [ "$1" = 512 ]
[ "$(ulimit -n)" = "$1" ]
[ "$(ulimit -Hn)" = "$1" ]
shift
[ "$(ulimit -f)" = 262144 ]
for socket in /run/docker.sock /run/containerd/containerd.sock; do [ ! -e "$socket" ]; done
for mount do
    [ "$mount" = -- ] && break
    awk -v path="$mount" '$5==path && $6 ~ /(^|,)ro(,|$)/ {ok=1} END {exit !ok}' /proc/self/mountinfo
    if touch "${mount%/}/.write-probe" 2>/dev/null; then exit 31; fi
    shift
done
shift
exec /bin/bash /repository/tools/native-compile.sh "$@"
"""


def check(value, image, inputs, command, open_files, *, started):
    h, c = value['HostConfig'], value['Config']
    require(value['Image'] == image and (not started or value['AppArmorProfile'] == 'docker-default')
            and c['User'] == '65534:65534' and c['WorkingDir'] == '/work'
            and c['Entrypoint'] == ['/bin/bash'] and c['Cmd'] == command
            and c['Env'] == [ROOT['PATH_ENV']] and not c.get('Volumes')
            and h['NetworkMode'] == 'none' and h['IpcMode'] == 'private'
            and h['Privileged'] is False and h['ReadonlyRootfs'] is True
            and h['CapDrop'] == ['ALL'] and not h.get('CapAdd')
            and h['SecurityOpt'] in (['no-new-privileges'], ['no-new-privileges:true'])
            and h['Memory'] == h['MemorySwap'] == MEMORY and h['NanoCpus'] == 4_000_000_000
            and h['ShmSize'] == 16*MIB and h['PidsLimit'] == 256 and h['Tmpfs'] == SCRATCH
            and h['LogConfig']['Type'] == 'none'
            and not any(h.get(k) for k in ('PidMode', 'UTSMode', 'UsernsMode', 'Devices', 'DeviceRequests',
                                            'DeviceCgroupRules', 'PortBindings', 'PublishAllPorts',
                                            'ExtraHosts', 'VolumesFrom', 'Binds', 'StorageOpt')),
            'unexpected native compiler container controls')
    limits = h['Ulimits']
    require(len(limits) == 3 and {row['Name']: (row['Soft'], row['Hard']) for row in limits}
            == {'core': (0, 0), 'fsize': (256*MIB, 256*MIB), 'nofile': (open_files, open_files)},
            'unexpected native compiler ulimits')
    mounts = value['Mounts']
    binds = [mount for mount in mounts if mount['Type'] == 'bind']
    require(len(binds) == len(inputs) and {(item['Destination'], item['Source']) for item in binds}
            == {(key, str(path)) for key, path in inputs.items()}
            and all(item['RW'] is False and item.get('Propagation') == 'rprivate' for item in binds)
            and all(item['Type'] == 'bind' or (item['Type'] == 'tmpfs' and item['Destination'] in SCRATCH)
                    for item in mounts), 'unexpected native compiler mounts')


def compile_outputs(runtime, arch, image, stage, inputs, destination, evidence):
    require(stage in OUTPUTS and inputs.keys() == PROFILES[stage]
            and ROOT['DIGEST'].fullmatch(image) and arch in ('amd64', 'arm64'), 'invalid native compiler inputs')
    outputs = OUTPUTS[stage]
    open_files = OPEN_FILES[stage]
    name = 'podcairn-compiler-' + secrets.token_hex(12)
    args = ['create', '--name', name, '--label', 'org.podcairn.workspace=native-compiler',
            '--platform', 'linux/'+arch, '--pull', 'never', '--network', 'none', '--ipc', 'private',
            '--read-only', '--user', '65534:65534', '--cap-drop', 'ALL',
            '--security-opt', 'no-new-privileges', '--pids-limit', '256', '--memory', '10g',
            '--memory-swap', '10g', '--cpus', '4', '--shm-size', '16m', '--log-driver', 'none',
            '--ulimit', 'fsize=268435456:268435456', '--ulimit', 'core=0:0', '--ulimit', f'nofile={open_files}:{open_files}',
            '--workdir', '/work', '--env', ROOT['PATH_ENV'], '--entrypoint', '/bin/bash']
    for path, options in SCRATCH.items():
        args.extend(('--tmpfs', path+':'+options))
    for target, path in sorted(inputs.items()):
        require(path.is_absolute() and path.is_dir() and not path.is_symlink() and
                not re.search(r'[,\r\n]', str(path)), 'invalid compiler bind path')
        args.extend(('--mount', ROOT['readonly_bind'](path, target)))
    command = ['-ec', CONTROLS, 'native-compiler', str(open_files), '/', *sorted(inputs), '--', stage, *sorted(outputs)]
    cid = None
    evidence.update(phase='create', teardown=False, open_files_limit=open_files)

    def summarize_error(log):
        findings = set()
        while line := log.readline(8192):
            phase = PHASES.get(line.rstrip(b'\n'))
            if phase:
                evidence['phase'] = phase
                findings.clear()
            findings.update(value for marker, value in FAILURES.items() if marker in line)
        if findings:
            evidence['diagnostics'] = sorted(findings)

    try:
        cid = runtime.docker(*args, image, *command).decode().strip()
        require(ROOT['CONTAINER_ID'].fullmatch(cid), 'invalid native compiler container ID')
        evidence['phase'] = 'inspect'
        check(runtime.inspect('container', cid), image, inputs, command, open_files, started=False)
        evidence['phase'] = 'start'
        status, data = runtime.command(['/usr/bin/docker', 'start', '--attach', cid], check=False,
                                       timeout=3000 if stage == 'relink' else 1500, limit=OUTPUT['MAX_SIZE'],
                                       summarize_error=summarize_error)
        final = runtime.inspect('container', cid)
        check(final, image, inputs, command, open_files, started=True)
        state = final['State']
        evidence['exit_code'] = state['ExitCode']
        evidence['oom'] = state.get('OOMKilled') is True
        require(status == 0 and state['Status'] == 'exited' and state['ExitCode'] == 0
                and not state['OOMKilled'] and not state['Error'], 'native compiler process failed')
        actual = OUTPUT['extract'](io.BytesIO(data), destination, outputs)
        evidence['phase'] = 'completed'
        return actual
    finally:
        code, _ = runtime.command(['/usr/bin/docker', 'container', 'inspect', name], check=False)
        if code == 0:
            actual = runtime.inspect('container', name)
            require(actual['Image'] == image and actual['Config']['Labels'][ROOT['LABEL']] == 'native-compiler'
                    and (not ROOT['CONTAINER_ID'].fullmatch(cid or '') or actual['Id'] == cid),
                    'refuse cleanup of unrelated compiler container')
            runtime.docker('rm', '-f', actual['Id'])
        require(not runtime.docker('container', 'ls', '-a', '--filter', 'name=^/'+name+'$',
                                   '--format', '{{.ID}}').strip(), 'native compiler teardown failed')
        evidence['teardown'] = True
