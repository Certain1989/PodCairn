#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bounded, benign direct-boot guest diagnostic; never executes a candidate.

Only the previously authenticated supported package closure and a synthetic
initramfs are used. The emulator is not installed on the runner. This observes
host process and guest controls; independent admission is a separate decision.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import runpy
import stat
import subprocess
import tempfile
import time
import uuid

HERE = Path(__file__).resolve().parent
acquire = runpy.run_path(str(HERE/'outer-boundary-packages.py'))
outer = runpy.run_path(str(HERE/'outer-boundary-canary.py'))
require = outer['require']
# Fingerprints of authenticated vendor package records, not authorization.
CLOSURES = {'amd64': 'af3f4132bd72726e89105de93cf7bcdf842e5032a241ed8f20a4f5c869c088fc',
            'arm64': '3eccb0831e85a1999d83305ad08d3aa414960ea6782ca69a35b6cea5a959d309'}
EXE = {'amd64': '/usr/bin/qemu-system-x86_64', 'arm64': '/usr/bin/qemu-system-aarch64'}
GUEST = r'''package main
import("fmt"; "os"; "strings"; "syscall"; "time")
func check(ok bool) { if !ok { fmt.Println("benign-guest-denial-failed"); syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF); for {time.Sleep(time.Second)} } }
func main(){
 check(os.Getpid()==1 && os.Getuid()==0)
 check(syscall.Mount("proc","/proc","proc",0,"")==nil)
 check(syscall.Mount("sysfs","/sys","sysfs",0,"")==nil)
 for _,k:=range []string{"GITHUB_TOKEN","GH_TOKEN","ACTIONS_RUNTIME_TOKEN","ACTIONS_ID_TOKEN_REQUEST_TOKEN","ACTIONS_ID_TOKEN_REQUEST_URL"}{check(os.Getenv(k)=="")}
 n,e:=os.ReadDir("/sys/class/net");check(e==nil);for _,v:=range n {check(v.Name()=="lo")}
 b,e:=os.ReadDir("/sys/class/block");check(e==nil);for _,v:=range b {check(strings.HasPrefix(v.Name(),"loop")||strings.HasPrefix(v.Name(),"ram"))}
 for _,p:=range []string{"/host-denial-canary","/dev/kvm","/dev/net/tun","/run/docker.sock","/host"}{_,e=os.Stat(p);check(os.IsNotExist(e))}
 // Deliberately allow an inner privileged write and mount: neither is a host write.
 check(syscall.Mount("tmpfs","/tmp","tmpfs",0,"size=1m")==nil)
 check(os.WriteFile("/tmp/inner-failure",[]byte("synthetic"),0600)==nil)
 check(os.WriteFile("/host-denial-canary",[]byte("guest only"),0600)==nil)
 time.Sleep(8*time.Second)
 fmt.Println("benign-guest-denial-pass")
 syscall.Sync();check(syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)==nil)
 for {time.Sleep(time.Second)}
}'''


def canonical(value):
    return hashlib.sha256(json.dumps(value,sort_keys=True,separators=(',',':'),ensure_ascii=True).encode()).hexdigest()


def closure_id(evidence):
    return canonical({k: sorted(evidence[k],key=lambda x:x['package']) for k in ('packages','guest_kernel_packages')})


def initramfs(program):
    require(isinstance(program,bytes) and 0<len(program)<=8*1024*1024,'invalid benign init size')
    out=bytearray()
    def add(name,mode,data=b'',major=0,minor=0):
        n=name.encode()+b'\0'
        fields=(1+len(out),mode,0,0,1,0,len(data),0,0,major,minor,len(n),0)
        out.extend(b'070701'+''.join(f'{v:08x}' for v in fields).encode()+n)
        out.extend(b'\0'*(-len(out)%4));out.extend(data);out.extend(b'\0'*(-len(out)%4))
    for name in ('dev','proc','sys','tmp','run'):
        add(name,stat.S_IFDIR|0o755)
    add('dev/console',stat.S_IFCHR|0o600,major=5,minor=1)
    add('dev/null',stat.S_IFCHR|0o666,major=1,minor=3)
    add('init',stat.S_IFREG|0o555,program)
    add('TRAILER!!!',0)
    return bytes(out)


def qemu_args(arch,paused=False):
    require(arch in EXE,'invalid native guest architecture')
    machine,cpu,console=('microvm,acpi=on','max','ttyS0') if arch=='amd64' else ('virt','cortex-a57','ttyAMA0')
    return [EXE[arch],'-no-user-config','-nodefaults','-display','none','-monitor','none',
            '-serial','stdio','-nic','none','-no-reboot','-accel','tcg,thread=single','-machine',machine,
            '-cpu',cpu,'-smp','1','-m','384','-L','/usr/share/qemu','-kernel','/guest/kernel',
            '-initrd','/guest/initramfs','-append',f'console={console} rdinit=/init quiet loglevel=0 panic=-1',
            *(['-S'] if paused else [])]


def service(root,unit,arch,paused=False):
    require(root.is_absolute() and re.fullmatch(r'podcairn-guest-[0-9a-f]{32}\.service',unit),'invalid guest service')
    controls=[v for v in outer['PROPERTIES'] if not v.startswith(('MemoryMax=','TasksMax=','CPUQuota=','LimitNOFILE='))]
    controls+=['MemoryMax=1073741824','TasksMax=64','CPUQuota=100%','LimitNOFILE=128',
               'UnsetEnvironment=GITHUB_TOKEN GH_TOKEN ACTIONS_RUNTIME_TOKEN ACTIONS_ID_TOKEN_REQUEST_TOKEN ACTIONS_ID_TOKEN_REQUEST_URL']
    return ['/usr/bin/sudo','-n','/usr/bin/systemd-run','--wait','--pipe','--collect','--unit='+unit,
            '--property=RootDirectory='+str(root),'--property=RuntimeMaxSec='+('2s' if paused else '120s'),
            *('--property='+v for v in controls),*qemu_args(arch,paused)]


def identity(path):
    return outer['command'](['/usr/bin/sudo','-n','/usr/bin/stat','-L','-c','%d:%i',str(path)]).stdout.decode('ascii').strip()


def observe(root,unit,arch,process,controls):
    group='/system.slice/'+unit
    expected_root=identity(root); expected_exe=identity(root/EXE[arch].lstrip('/'))
    require(expected_root!=identity('/') and outer['same_file_identity'](expected_root,expected_root), 'invalid guest root identity')
    host_net=os.readlink('/proc/self/ns/net')
    deadline=time.monotonic()+15
    while time.monotonic()<deadline and process.poll() is None:
        data=outer['command'](['/usr/bin/systemctl','show',unit,'-p','MainPID','-p','ControlGroup'],check=False)
        values=dict(x.split('=',1) for x in data.stdout.decode('ascii').splitlines() if '=' in x)
        pid=values.get('MainPID','')
        if re.fullmatch(r'[1-9][0-9]{0,9}',pid) and values.get('ControlGroup')==group:
            try:
                cgroup=Path('/sys/fs/cgroup')/group.lstrip('/')
                cpu=(cgroup/'cpu.max').read_text().split()
                proc=Path('/proc')/pid
                status=outer['command'](['/usr/bin/sudo','-n','/usr/bin/cat',str(proc/'status')]).stdout.decode('ascii')
                fields=dict((k,v.strip()) for k,v in (l.split(':',1) for l in status.splitlines() if ':' in l))
                uid=fields.get('Uid','').split()
                env=outer['command'](['/usr/bin/sudo','-n','/usr/bin/cat',str(proc/'environ')]).stdout
                env_names={x.split(b'=',1)[0] for x in env.split(b'\0') if b'=' in x}
                net=outer['command'](['/usr/bin/sudo','-n','/usr/bin/readlink',str(proc/'ns/net')]).stdout.decode('ascii').strip()
                mount=outer['command'](['/usr/bin/sudo','-n','/usr/bin/cat',str(proc/'mountinfo')]).stdout.decode('utf-8')
                root_mount=[l.split() for l in mount.splitlines() if len(l.split())>6 and l.split()[4]=='/']
                observed={'separate_root':outer['same_file_identity'](identity(proc/'root'),expected_root),
                          'exact_emulator':outer['same_file_identity'](identity(proc/'exe'),expected_exe),
                          'separate_network_namespace':bool(re.fullmatch(r'net:\[\d+\]',net)) and net!=host_net,
                          'memory_limit':(cgroup/'memory.max').read_text().strip()=='1073741824',
                          'process_limit':(cgroup/'pids.max').read_text().strip()=='64',
                          'cpu_limit':len(cpu)==2 and all(v.isdecimal() for v in cpu) and 0<int(cpu[0])<=int(cpu[1]),
                          'nonroot_no_capabilities':len(uid)==4 and all(v.isdecimal() and int(v)>0 for v in uid) and fields.get('CapEff')=='0000000000000000',
                          'kernel_privilege_controls':fields.get('NoNewPrivs')=='1' and fields.get('Seccomp')=='2',
                          'readonly_root':len(root_mount)==1 and 'ro' in root_mount[0][5].split(','),
                          'no_runner_tokens':not any(k.startswith((b'ACTIONS_',b'GITHUB_',b'GH_')) for k in env_names)}
                controls.update(observed)
                if all(observed.values()):
                    return
            except (FileNotFoundError,ProcessLookupError,subprocess.CalledProcessError):
                pass
        time.sleep(0.1)
    raise ValueError('actual benign guest host boundary not observed')


def stage(work,evidence,arch):
    require(closure_id(evidence)==CLOSURES[arch],'authenticated guest package scope changed')
    root=work/'root';root.mkdir()
    # The exact authenticated vendor archives are unpacked only, as an ordinary
    # runner user. No maintainer scripts, installed-state changes or host tool use.
    for folder in ('usr/bin','usr/sbin','usr/lib','usr/lib64','dev','proc','sys','tmp','run'):
        (root/folder).mkdir(parents=True,exist_ok=True)
    for name in ('bin','sbin','lib','lib64'):
        (root/name).symlink_to('usr/'+name)
    for path in sorted((work/'packages').glob('*.deb')):
        subprocess.run(['/usr/bin/dpkg-deb','-x',str(path),str(root)],check=True,timeout=30,stdout=subprocess.DEVNULL,stderr=subprocess.PIPE)
    kernel=root/'boot'/('vmlinuz-'+evidence['guest_kernel_selection']['image'].removeprefix('linux-image-'))
    executable=root/EXE[arch].lstrip('/')
    require(all(p.is_file() and not p.is_symlink() and p.resolve().is_relative_to(root.resolve())
                for p in (kernel,executable)), 'authenticated kernel or emulator executable missing')
    require(0<kernel.stat().st_size<=128*1024*1024,'invalid guest kernel size')
    (root/'guest').mkdir(mode=0o755)
    (root/'guest/kernel').write_bytes(kernel.read_bytes())
    source=work/'init.go'; source.write_text(GUEST); program=work/'init'
    env=dict(os.environ,CGO_ENABLED='0',GO111MODULE='off',GOTOOLCHAIN='local',GOWORK='off',GOPROXY='off')
    subprocess.run(['go','build','-trimpath','-o',str(program),str(source)],env=env,check=True,timeout=90,stdout=subprocess.DEVNULL,stderr=subprocess.PIPE)
    (root/'guest/initramfs').write_bytes(initramfs(program.read_bytes()))
    (root/'guest/kernel').chmod(0o444);(root/'guest/initramfs').chmod(0o444)
    return root,{'emulator_sha256':acquire['sha'](executable),'kernel_sha256':acquire['sha'](root/'guest/kernel'),
                 'initramfs_sha256':acquire['sha'](root/'guest/initramfs'),'init_sha256':acquire['sha'](program)}


def bounded_result(process, stdout, stderr, timeout):
    process.wait(timeout=timeout)
    limit=1024*1024
    require(os.fstat(stdout.fileno()).st_size+os.fstat(stderr.fileno()).st_size<=limit,
            'benign guest output exceeds bound')
    stdout.seek(0);stderr.seek(0)
    return stdout.read(limit),stderr.read(limit)


def launch_failure(process, stdout, stderr):
    """Publish only bounded fixed diagnostic categories, never raw runner logs."""
    result={'returncode':process.poll(),'stdout_bytes':os.fstat(stdout.fileno()).st_size,
            'stderr_bytes':os.fstat(stderr.fileno()).st_size}
    if result['stdout_bytes']+result['stderr_bytes']>1024*1024:
        result['category']='output-bound';return result
    stdout.seek(0);stderr.seek(0)
    out,err=stdout.read(1024*1024),stderr.read(1024*1024)
    result['output_sha256']=hashlib.sha256(out+b'\0'+err).hexdigest()
    patterns=(('loader-library-missing',rb'error while loading shared libraries: ([A-Za-z0-9_.+-]{1,128}\.so(?:\.[0-9]+)*):'),
              ('firmware-missing',rb'(?:could not load|could not find|failed to find|failed to load) (?:ROM|BIOS|firmware|rom|bios)'),
              ('kernel-load-failure',rb'(?:could not|failed to) load kernel'),
              ('machine-unsupported',rb'(?:unsupported machine type|invalid machine|unsupported machine)'),
              ('cpu-unsupported',rb'(?:unable to find CPU model|unable to find CPU|invalid CPU model|unsupported CPU)'),
              ('host-mapping-denied',rb'(?:failed to mmap|mmap failed|cannot allocate memory|failed to allocate|could not allocate|Permission denied|Operation not permitted)'),
              ('service-setup',rb'(?:Failed to start transient service|Failed to execute|Failed to set up|Failed at step|status=2[0-9][0-9]/)'),
              ('guest-kernel-panic',rb'Kernel panic'),('guest-denial-failed',rb'benign-guest-denial-failed'))
    categories=[]
    for category,pattern in patterns:
        match=re.search(pattern,out+b'\n'+err,re.I)
        if match:
            categories.append(category)
            if category=='loader-library-missing':
                result['missing_library']=match.group(1).decode('ascii')
    result['categories']=categories or ['unclassified']
    return result


def stop(unit,process):
    outer['command'](['/usr/bin/sudo','-n','/usr/bin/systemctl','stop',unit],check=False)
    if process.poll() is None:
        process.kill();process.wait(timeout=5)
    result=outer['command'](['/usr/bin/systemctl','show',unit,'-p','ActiveState','-p','MainPID','-p','LoadState'],check=False)
    fields=dict(line.split('=',1) for line in result.stdout.decode('ascii').splitlines() if '=' in line)
    group=Path('/sys/fs/cgroup/system.slice')/unit
    require((fields.get('LoadState')=='not-found' or
             (fields.get('ActiveState') in ('inactive','failed') and fields.get('MainPID')=='0')) and
             (not group.exists() or 'populated 0' in (group/'cgroup.events').read_text().splitlines()),
            'benign guest service teardown unverified')


def exercise(work,root,arch,controls,units,diagnostic):
    marker=work/'host-denial-canary';marker.write_bytes(b'synthetic host marker\n');before=acquire['sha'](marker)
    for paused in (False,True):
        unit='podcairn-guest-'+uuid.uuid4().hex+'.service'
        units.add(unit)
        start=time.monotonic()
        with tempfile.TemporaryFile(dir=work) as out,tempfile.TemporaryFile(dir=work) as err:
            with subprocess.Popen(service(root,unit,arch,paused),stdin=subprocess.DEVNULL,stdout=out,stderr=err) as p:
                try:
                    if not paused:
                        observe(root,unit,arch,p,controls)
                    stdout,stderr=bounded_result(p,out,err,12 if paused else 130)
                    if paused:
                        require(p.returncode!=0 and 2<=time.monotonic()-start<12 and b'timeout' in stderr.lower(),
                                'guest runtime limit not independently demonstrated')
                        controls['runtime_limit']=True
                    else:
                        require(p.returncode==0 and stdout.count(b'benign-guest-denial-pass')==1 and
                                b'benign-guest-denial-failed' not in stdout,'benign guest boot or denial failed')
                        controls['guest_denial_canary']=True
                except (ValueError,OSError,subprocess.SubprocessError):
                    diagnostic.update(launch_failure(p,out,err))
                    diagnostic['paused']=paused
                    raise
                finally:
                    stop(unit,p)
                    units.remove(unit)
        require(acquire['sha'](marker)==before and not (root/'host-denial-canary').exists(),'host marker changed')
    controls['unchanged_host_marker']=True


def main(args):
    arch,revision,tree,run,attempt,output=args
    require(platform.machine()==outer['MACHINES'][arch] and all(re.fullmatch(r'[0-9a-f]{40}',x) for x in (revision,tree)) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}',x) for x in (run,attempt)),'invalid benign guest context')
    receipt={'format':1,'kind':'benign-outer-guest','architecture':arch,'revision':revision,'tree':tree,'run_id':run,'run_attempt':attempt,
             'admission':'not-qualified','containment':'unverified','candidate_execution':'not-run','status':'failed','guest_execution':'not-run',
             'harness_sha256':acquire['sha'](Path(__file__)),'controls':{},'acquisition':{},'diagnostic':{},'stage':'acquisition'}
    work=Path(tempfile.mkdtemp(prefix='podcairn-guest-',dir='/var/tmp'))
    units=set()
    try:
        try:
            acquire['collect'](arch,work,receipt['acquisition']);receipt['stage']='stage'
            root,inputs=stage(work,receipt['acquisition'],arch);receipt['inputs']=inputs
            receipt['stage']='benign-execution';receipt['guest_execution']='attempted'
            exercise(work,root,arch,receipt['controls'],units,receipt['diagnostic']);receipt['guest_execution']='benign-controls-observed';receipt['status']='benign-controls-observed'
        except (ValueError,OSError,KeyError,subprocess.SubprocessError) as error:
            receipt['failure']=str(error) if type(error) is ValueError and re.fullmatch(r'[a-zA-Z0-9 ,_-]{1,120}',str(error)) else type(error).__name__
    finally:
        try:
            require(not units,'benign guest service teardown unverified')
            outer['command'](['/usr/bin/sudo','-n','/usr/bin/rm','-rf','--',str(work)],timeout=30)
            receipt['controls']['teardown']=not work.exists();require(receipt['controls']['teardown'],'guest teardown failed')
        except (ValueError,OSError,subprocess.SubprocessError):
            receipt['status']='failed';receipt['failure']='guest teardown failed'
        with Path(output).open('x') as out: json.dump(receipt,out,sort_keys=True);out.write('\n')
    return receipt['status']=='benign-controls-observed'


if __name__=='__main__':
    p=argparse.ArgumentParser(description=__doc__);p.add_argument('arch',choices=tuple(EXE));p.add_argument('revision');p.add_argument('tree');p.add_argument('run');p.add_argument('attempt');p.add_argument('output');a=p.parse_args()
    raise SystemExit(0 if main((a.arch,a.revision,a.tree,a.run,a.attempt,a.output)) else 1)
