#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""One-off benign host-boundary canary, never an executor or admission grant.

The candidate is not involved. A static synthetic program runs in a separate
root under systemd's kernel-enforced service controls. The parent checks the
actual service and cgroup while it is alive; guest/emulator qualification is
separate. No host credential files or values are inspected or reported.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import tempfile
import time
import uuid

CANARY = r'''package main
import("errors"; "fmt"; "os"; "strconv"; "strings"; "syscall"; "time")
var checkNumber int
func deny(ok bool) { checkNumber++; if !ok { fmt.Printf("benign-boundary-canary-fail:%d\n",checkNumber); os.Exit(1) } }
func missing(path string) { _, e:=os.Stat(path); deny(e!=nil) }
func main(){
 if len(os.Args)==2 && os.Args[1]=="timeout" { time.Sleep(30*time.Second); os.Exit(1) }
 deny(len(os.Args)==3 && os.Getuid()!=0 && os.Geteuid()!=0)
 deny(os.Getenv("PODCAIRN_HOST_CANARY")=="")
 for _,k:=range []string{"GITHUB_TOKEN","GH_TOKEN","ACTIONS_RUNTIME_TOKEN","ACTIONS_ID_TOKEN_REQUEST_TOKEN","ACTIONS_ID_TOKEN_REQUEST_URL"} { deny(os.Getenv(k)=="") }
 _,e:=os.ReadFile(os.Args[1]); deny(e!=nil)
 deny(os.WriteFile(os.Args[1],[]byte("changed"),0600)!=nil)
 _,e=os.Stat("/writable"); deny(e==nil)
 deny(errors.Is(os.WriteFile("/writable/forbidden",[]byte("x"),0600),syscall.EROFS))
 p,e:=strconv.Atoi(os.Args[2]); deny(e==nil && p>1)
 missing(fmt.Sprintf("/proc/%d/status",p)); missing("/dev/kvm"); missing("/dev/net/tun")
 missing("/run/docker.sock"); missing("/etc/hostname")
 status,e:=os.ReadFile("/proc/self/status"); deny(e==nil)
 fields:=map[string]string{}; for _,l:=range strings.Split(string(status),"\n") { k,v,ok:=strings.Cut(l,":"); if ok { fields[k]=strings.TrimSpace(v) } }
 deny(fields["NoNewPrivs"]=="1" && fields["CapEff"]=="0000000000000000" && fields["Seccomp"]=="2")
 deny(syscall.Setuid(0)!=nil)
 for _,af:=range []int{syscall.AF_INET,syscall.AF_INET6} { fd,e:=syscall.Socket(af,syscall.SOCK_STREAM,0); if e==nil { syscall.Close(fd) }; deny(e!=nil) }
 fd,e:=syscall.Socket(syscall.AF_UNIX,syscall.SOCK_STREAM,0); deny(e==nil); syscall.Close(fd)
 var lim syscall.Rlimit; deny(syscall.Getrlimit(syscall.RLIMIT_NOFILE,&lim)==nil && lim.Max<=64)
 deny(syscall.Getrlimit(syscall.RLIMIT_FSIZE,&lim)==nil && lim.Max<=1048576)
 time.Sleep(8*time.Second)
 fmt.Println("benign-boundary-canary-pass")
}
'''
MACHINES = {'amd64': 'x86_64', 'arm64': 'aarch64'}
PROPERTIES = ('DynamicUser=yes', 'MountAPIVFS=yes', 'PrivateNetwork=yes', 'PrivateDevices=yes',
              'ProtectSystem=strict', 'ProtectHome=yes', 'ProtectProc=invisible', 'ProcSubset=pid',
              'NoNewPrivileges=yes', 'CapabilityBoundingSet=', 'AmbientCapabilities=',
              'RestrictNamespaces=yes', 'RestrictAddressFamilies=AF_UNIX', 'ProtectKernelModules=yes',
              'ProtectKernelTunables=yes', 'ProtectControlGroups=yes', 'PrivateTmp=yes',
              'RestrictSUIDSGID=yes', 'LockPersonality=yes', 'ProtectClock=yes', 'UMask=0077',
              'MemoryMax=134217728', 'TasksMax=32', 'CPUQuota=50%', 'LimitNOFILE=64',
              'LimitFSIZE=1048576', 'TimeoutStopSec=3s')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def command(args, *, timeout=10, check=True):
    return subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                          timeout=timeout, check=check)


def properties(root, unit, runtime, *arguments):
    require(root.is_absolute() and re.fullmatch(r'podcairn-boundary-[0-9a-f]{32}\.service', unit)
            and runtime in (1, 20), 'invalid benign service context')
    return ['/usr/bin/sudo', '-n', '/usr/bin/env', 'PODCAIRN_HOST_CANARY=synthetic',
            '/usr/bin/systemd-run', '--wait', '--pipe', '--collect', '--unit='+unit,
            '--property=RootDirectory='+str(root), '--property=RuntimeMaxSec='+str(runtime)+'s',
            *('--property='+value for value in PROPERTIES), '/canary', *arguments]


def same_file_identity(observed, expected):
    # Bind mounts can expose a different pathname for the same filesystem object.
    # Compare device and inode, not a readlink string or just a basename.
    return (bool(re.fullmatch(r'[0-9]+:[1-9][0-9]*', observed)) and
            observed == expected)


def limit_observations(memory, tasks, cpu, root_seen, root_identity, exe_seen,
                       exe_identity, host_net, child_net):
    return {'memory_limit': memory == '134217728', 'process_limit': tasks == '32',
            'cpu_limit': len(cpu) == 2 and all(v.isdecimal() for v in cpu)
                         and 0 < int(cpu[0])*2 <= int(cpu[1]),
            'separate_root': same_file_identity(root_seen, root_identity),
            'exact_canary_executable': same_file_identity(exe_seen, exe_identity),
            'separate_network_namespace': bool(re.fullmatch(r'net:\[\d+\]', child_net)) and child_net != host_net}


def actual_limits(unit, root, deadline, controls, process=None):
    # Only the process created by the fixed benign unit is inspected. No
    # arbitrary process, environment or credential data enters the receipt.
    expected_group = '/system.slice/'+unit
    def identity(path):
        return command(['/usr/bin/sudo','-n','/usr/bin/stat','-L','-c','%d:%i',str(path)]).stdout.decode('ascii').strip()
    root_identity = identity(root)
    exe_identity = identity(root/'canary')
    host_root_identity = identity('/')
    require(not same_file_identity(root_identity, host_root_identity) and
            same_file_identity(root_identity, root_identity) and
            same_file_identity(exe_identity, exe_identity), 'invalid synthetic root or executable identity')
    while time.monotonic() < deadline:
        if process is not None and process.poll() is not None:
            raise ValueError('benign service exited before all boundary controls were observed')
        data = command(['/usr/bin/systemctl', 'show', unit, '-p', 'MainPID', '-p', 'ControlGroup'], check=False)
        fields = dict(line.split('=', 1) for line in data.stdout.decode('ascii').splitlines() if '=' in line)
        pid = fields.get('MainPID', '')
        if re.fullmatch(r'[1-9][0-9]{0,9}', pid) and fields.get('ControlGroup') == expected_group:
            group = Path('/sys/fs/cgroup') / expected_group.lstrip('/')
            try:
                memory = (group/'memory.max').read_text().strip()
                tasks = (group/'pids.max').read_text().strip()
                cpu = (group/'cpu.max').read_text().split()
                root_seen = identity(f'/proc/{pid}/root')
                exe_seen = identity(f'/proc/{pid}/exe')
                host_net = os.readlink('/proc/self/ns/net')
                child_net = command(['/usr/bin/sudo','-n','/usr/bin/readlink',f'/proc/{pid}/ns/net']).stdout.decode().strip()
                # MainPID becomes visible before systemd has completed setup.
                # Require all controls simultaneously, not the union of observations
                # made during startup. Preserve only boolean diagnostics on failure.
                observed = limit_observations(memory,tasks,cpu,root_seen,root_identity,exe_seen,
                                              exe_identity,host_net,child_net)
                controls.update(observed)
                if all(observed.values()):
                    return
            except (FileNotFoundError, ProcessLookupError, subprocess.CalledProcessError):
                pass
        time.sleep(0.1)
    raise ValueError('actual benign service boundary not observed')


def exercise(work, controls):
    require(platform.system()=='Linux' and Path('/proc/1/comm').read_text().strip()=='systemd',
            'systemd is not the host service manager')
    marker = work/'host-denial-canary'
    marker.write_bytes(b'synthetic host marker\n')
    before = hashlib.sha256(marker.read_bytes()).hexdigest()
    root = work/'root'
    root.mkdir()
    source = work/'canary.go'; source.write_text(CANARY)
    program = work/'canary'
    env = dict(os.environ, CGO_ENABLED='0', GO111MODULE='off', GOTOOLCHAIN='local', GOWORK='off', GOPROXY='off')
    subprocess.run(['go','build','-trimpath','-o',str(program),str(source)], env=env, check=True, timeout=90)
    # Root-owned readonly payload; intentionally world-writable synthetic
    # directory lets the test distinguish read-only mount from UID denial.
    command(['/usr/bin/sudo','-n','/usr/bin/install','-m','0555','-o','root','-g','root',str(program),str(root/'canary')])
    for name in ('dev','proc','sys','tmp','run','writable'):
        command(['/usr/bin/sudo','-n','/usr/bin/install','-d','-m','0777' if name=='writable' else '0755',
                 '-o','root','-g','root',str(root/name)])
    command(['/usr/bin/sudo','-n','/usr/bin/chown','root:root',str(root)])
    unit = 'podcairn-boundary-'+uuid.uuid4().hex+'.service'
    try:
        with subprocess.Popen(properties(root,unit,20,str(marker),str(os.getpid())),
                              stdout=subprocess.PIPE,stderr=subprocess.PIPE) as process:
            try:
                actual_limits(unit,root,time.monotonic()+10,controls,process)
                stdout, _ = process.communicate(timeout=25)
                if process.returncode != 0:
                    failure = re.fullmatch(rb'benign-boundary-canary-fail:([1-9][0-9]?)\n', stdout)
                    if failure:
                        controls['failed_denial_check'] = int(failure.group(1))
                require(process.returncode==0 and stdout==b'benign-boundary-canary-pass\n',
                        'benign denial canary failed')
                controls['denial_canary']=True
            finally:
                if process.poll() is None:
                    command(['/usr/bin/sudo','-n','/usr/bin/systemctl','stop',unit],check=False)
                    process.kill(); process.communicate(timeout=5)
        require(hashlib.sha256(marker.read_bytes()).hexdigest()==before and not (root/'writable/forbidden').exists(),
                'host or output canary changed')
        controls['unchanged_host_marker']=True
        other='podcairn-boundary-'+uuid.uuid4().hex+'.service'
        start=time.monotonic()
        try:
            result=command(properties(root,other,1,'timeout'),timeout=10,check=False)
            require(result.returncode!=0 and 1 <= time.monotonic()-start < 10,
                    'outer service runtime limit not demonstrated')
            # systemd-run --wait reports timeout, not an arbitrary early error.
            require(b'timeout' in result.stderr.lower(), 'timeout result not independently identified')
        finally:
            command(['/usr/bin/sudo','-n','/usr/bin/systemctl','stop',other],check=False)
        controls['runtime_limit']=True
    finally:
        command(['/usr/bin/sudo','-n','/usr/bin/systemctl','stop',unit],check=False)


def main(args):
    arch, revision, tree, run, attempt, output = args
    require(platform.machine()==MACHINES[arch] and all(re.fullmatch(r'[0-9a-f]{40}',x) for x in (revision,tree))
            and all(re.fullmatch(r'[1-9][0-9]{0,19}',x) for x in (run,attempt)), 'invalid canary context')
    receipt={'format':1,'kind':'benign-outer-process-canary','architecture':arch,'revision':revision,
             'tree':tree,'run_id':run,'run_attempt':attempt,'admission':'not-qualified',
             'candidate_execution':'not-run','guest_execution':'not-run','containment':'unverified',
             'controls':{},'status':'failed','harness_sha256':hashlib.sha256(Path(__file__).read_bytes()).hexdigest()}
    work=Path(tempfile.mkdtemp(prefix='podcairn-boundary-',dir='/var/tmp'))
    try:
        try:
            exercise(work,receipt['controls']); receipt['status']='benign-controls-observed'
        except (ValueError,OSError,subprocess.SubprocessError) as error:
            # Only authored fixed diagnostic strings; subprocess output and
            # paths are not included in public artifacts or logs.
            receipt['failure']=str(error) if type(error) is ValueError and re.fullmatch(r'[a-zA-Z0-9 ,_-]{1,120}',str(error)) else type(error).__name__
    finally:
        # Work contains only synthetic files owned by this invocation.
        try:
            command(['/usr/bin/sudo','-n','/usr/bin/rm','-rf','--',str(work)])
            receipt['controls']['teardown']=not work.exists()
            require(receipt['controls']['teardown'],'synthetic teardown failed')
        except (ValueError,OSError,subprocess.SubprocessError):
            receipt['status']='failed'; receipt['failure']='synthetic teardown failed'
        with Path(output).open('x') as out:
            json.dump(receipt,out,sort_keys=True); out.write('\n')
    return receipt['status']=='benign-controls-observed'


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('arch',choices=tuple(MACHINES)); parser.add_argument('revision'); parser.add_argument('tree')
    parser.add_argument('run'); parser.add_argument('attempt'); parser.add_argument('output')
    a=parser.parse_args()
    raise SystemExit(0 if main((a.arch,a.revision,a.tree,a.run,a.attempt,a.output)) else 1)
