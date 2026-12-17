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
from pathlib import Path, PurePosixPath
import platform
import re
import runpy
import stat
import struct
import threading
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
    return ['/usr/bin/sudo','-n','/usr/bin/systemd-run','--wait','--pipe','--unit='+unit,
            '--property=RootDirectory='+str(root),'--property=RuntimeMaxSec='+('2s' if paused else '120s'),
            *('--property='+v for v in controls),*qemu_args(arch,paused)]


def identity(path):
    return outer['command'](['/usr/bin/sudo','-n','/usr/bin/stat','-L','-c','%d:%i',str(path)]).stdout.decode('ascii').strip()


def observe(root,unit,arch,process,controls,capture):
    group='/system.slice/'+unit
    expected_root=identity(root); expected_exe=identity(root/EXE[arch].lstrip('/'))
    require(expected_root!=identity('/') and outer['same_file_identity'](expected_root,expected_root), 'invalid guest root identity')
    host_net=os.readlink('/proc/self/ns/net')
    deadline=time.monotonic()+15
    while time.monotonic()<deadline and process.poll() is None:
        capture.check()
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


def root_executable(root, path):
    """Resolve symlinks as the staged root would, never against the host root."""
    require(path.startswith('/') and len(path) <= 256, 'invalid staged executable path')
    todo=list(PurePosixPath(path).parts[1:]); resolved=[]; links=0
    require(root.is_dir() and not root.is_symlink() and root.stat().st_mode & 0o001,
            'staged root not searchable')
    while todo:
        part=todo.pop(0)
        if part=='..':
            require(bool(resolved), 'staged executable link escapes root'); resolved.pop(); continue
        candidate=root.joinpath(*resolved,part)
        mode=candidate.lstat().st_mode
        if stat.S_ISLNK(mode):
            links+=1;require(links<=40,'staged executable symlink loop')
            target=PurePosixPath(os.readlink(candidate))
            if target.is_absolute():
                resolved=[];todo=list(target.parts[1:])+todo
            else:
                todo=list(target.parts)+todo
            continue
        resolved.append(part)
        if todo:
            require(stat.S_ISDIR(mode) and mode & 0o001,'staged executable path not searchable')
        else:
            require(stat.S_ISREG(mode) and mode & 0o005 == 0o005,'staged executable not readable executable')
            return candidate
    raise ValueError('invalid staged executable path')


def elf_interp(path, arch):
    """Inspect ELF64 little-endian headers; never load the executable."""
    with path.open('rb') as f:
        h=f.read(64)
        require(len(h)==64 and h[:6]==b'\x7fELF\x02\x01' and
                struct.unpack_from('<H',h,18)[0]=={'amd64':62,'arm64':183}[arch],
                'wrong staged ELF architecture')
        phoff=struct.unpack_from('<Q',h,32)[0]; entsize,count=struct.unpack_from('<HH',h,54)
        require(entsize==56 and 0<count<=256 and phoff+entsize*count<=path.stat().st_size,
                'invalid staged ELF program headers')
        f.seek(phoff); headers=f.read(entsize*count); interpreters=[]
        for offset in range(0,len(headers),entsize):
            if struct.unpack_from('<I',headers,offset)[0]!=3: continue
            start=struct.unpack_from('<Q',headers,offset+8)[0]; size=struct.unpack_from('<Q',headers,offset+32)[0]
            require(2<=size<=256 and start+size<=path.stat().st_size,'invalid staged ELF interpreter')
            f.seek(start); raw=f.read(size)
            require(raw.endswith(b'\0') and re.fullmatch(rb'/[A-Za-z0-9_./+-]+',raw[:-1]),'invalid staged ELF interpreter')
            interpreters.append(raw[:-1].decode('ascii'))
    require(len(interpreters)<=1,'multiple staged ELF interpreters')
    return interpreters[0] if interpreters else None


def launch_preflight(root, arch, result):
    try:
        executable=root_executable(root,EXE[arch]); result['executable_searchable']=True
        interpreter=elf_interp(executable,arch);result['elf_machine_verified']=True
        expected={'amd64':'/lib64/ld-linux-x86-64.so.2','arm64':'/lib/ld-linux-aarch64.so.1'}[arch]
        require(interpreter==expected,'unexpected staged emulator interpreter')
        result['interpreter']=interpreter
        loader=root_executable(root,interpreter);result['interpreter_searchable']=True
        require(elf_interp(loader,arch) is None,'unexpected nested ELF interpreter')
        result['interpreter_sha256']=acquire['sha'](loader)
    except FileNotFoundError:
        raise ValueError('staged emulator executable or interpreter missing') from None
    except PermissionError:
        raise ValueError('staged emulator executable or interpreter access denied') from None


# dpkg-deb extraction may replace an existing directory symlink when a
# package uses the legacy layout. Assemble the two layouts before installing
# the merged-/usr aliases; do not let an archive traverse another one's links.
USR_ALIASES=('bin','sbin','lib','lib64')


def merge_package_path(source,destination):
    mode=source.lstat().st_mode
    try: current=destination.lstat().st_mode
    except FileNotFoundError: current=None
    if stat.S_ISDIR(mode):
        require(current is None or stat.S_ISDIR(current),'conflicting staged package directory')
        if current is None: destination.mkdir(mode=0o700)
        for entry in sorted(source.iterdir()):
            merge_package_path(entry,destination/entry.name)
        if current is None: destination.chmod(stat.S_IMODE(mode))
        return
    require(stat.S_ISREG(mode) or stat.S_ISLNK(mode),'unexpected staged package entry type')
    require(current is None,'conflicting staged package entry')
    source.rename(destination)


def fixed_loader_members(package,arch):
    # Inspect only the expected interpreter and loader locations, without
    # traversing package symlinks or reporting arbitrary archive paths.
    alias,loader={'amd64':('lib64/ld-linux-x86-64.so.2','lib/x86_64-linux-gnu/ld-linux-x86-64.so.2'),
                  'arm64':('lib/ld-linux-aarch64.so.1','lib/aarch64-linux-gnu/ld-linux-aarch64.so.1')}[arch]
    result=[]
    for relative in (alias,'usr/'+alias,loader,'usr/'+loader):
        parts=PurePosixPath(relative).parts
        parent=package
        try:
            for part in parts[:-1]:
                parent=parent/part
                if not stat.S_ISDIR(parent.lstat().st_mode): break
            else:
                item=parent/parts[-1]; mode=item.lstat().st_mode
                if stat.S_ISLNK(mode):
                    target=os.readlink(item)
                    allowed={loader,'/'+loader,'/usr/'+loader,loader.split('/',1)[1]}
                    result.append({'path':relative,'kind':'symlink','target':target if target in allowed else 'other'})
                else:
                    result.append({'path':relative,'kind':'regular' if stat.S_ISREG(mode) else 'other'})
        except FileNotFoundError:
            pass
    return result


def unpack_packages(work,root,evidence,arch,layout):
    rows=evidence['packages']+evidence['guest_kernel_packages']
    by_hash={row['sha256']:row for row in rows}
    require(len(by_hash)==len(rows),'duplicate authenticated package identity')
    seen=set()
    layout['alias_sources']={name:[] for name in USR_ALIASES}
    layout['interpreter_sources']=[]
    layout['staged_package_count']=0
    for folder in ('usr/bin','usr/sbin','usr/lib','usr/lib64','dev','proc','sys','tmp','run'):
        (root/folder).mkdir(parents=True,exist_ok=True)
    for path in sorted((work/'packages').glob('*.deb')):
        require(stat.S_ISREG(path.lstat().st_mode),'unexpected staged package archive')
        digest=acquire['sha'](path); row=by_hash.get(digest)
        require(row is not None and digest not in seen and path.stat().st_size==row['size'],
                'staged package differs from authenticated identity')
        seen.add(digest)
        layout['current_package']=row['package']
        with tempfile.TemporaryDirectory(prefix='package-',dir=work) as directory:
            package=Path(directory)
            subprocess.run(['/usr/bin/dpkg-deb','-x',str(path),str(package)],check=True,timeout=30,
                           stdout=subprocess.DEVNULL,stderr=subprocess.PIPE)
            # Report only fixed paths and authenticated package names.
            for member in fixed_loader_members(package,arch):
                layout['interpreter_sources'].append({'package':row['package'],**member})
            for entry in sorted(package.iterdir()):
                name=entry.name; mode=entry.lstat().st_mode
                if name in USR_ALIASES:
                    if stat.S_ISLNK(mode):
                        require(os.readlink(entry) in ('usr/'+name,'/usr/'+name),'unexpected package usr alias')
                        layout['alias_sources'][name].append({'package':row['package'],'kind':'alias'})
                        continue
                    require(stat.S_ISDIR(mode),'invalid package usr alias directory')
                    layout['alias_sources'][name].append({'package':row['package'],'kind':'directory'})
                    destination=root/'usr'/name
                else:
                    destination=root/name
                merge_package_path(entry,destination)
        layout['staged_package_count']+=1
        del layout['current_package']
    require(seen==set(by_hash),'missing authenticated staged package')
    for name in USR_ALIASES:
        require((root/'usr'/name).is_dir() and not (root/'usr'/name).is_symlink(),
                'invalid canonical usr directory')
        (root/name).symlink_to('usr/'+name)
    layout['aliases_normalized']=True


def stage(work,evidence,arch,layout):
    require(closure_id(evidence)==CLOSURES[arch],'authenticated guest package scope changed')
    root=work/'root';root.mkdir()
    # Authenticated vendor archives are unpacked only as an ordinary runner
    # user, with no maintainer scripts or host package installation.
    unpack_packages(work,root,evidence,arch,layout)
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


class BoundedCapture:
    """Bound forwarding-process output in the controller, not in the guest."""
    LIMIT=1024*1024
    def __init__(self, process, limit=LIMIT):
        self.process=process; self.limit=limit;self.buffers=[bytearray(),bytearray()]
        self.lock=threading.Lock();self.overflow=threading.Event();self.read_failed=threading.Event()
        self.threads=[threading.Thread(target=self.drain,args=(pipe,i),daemon=True)
                      for i,pipe in enumerate((process.stdout,process.stderr))]
        for thread in self.threads: thread.start()

    def drain(self, pipe, index):
        try:
            with pipe:
                while True:
                    data=os.read(pipe.fileno(),min(65536,self.limit+1))
                    if not data:return
                    with self.lock:
                        remaining=self.limit-sum(map(len,self.buffers))
                        self.buffers[index].extend(data[:remaining])
                        if len(data)>remaining:
                            self.overflow.set();return
        except OSError:
            self.read_failed.set()

    def check(self):
        require(not self.overflow.is_set(),'benign guest output exceeds bound')
        require(not self.read_failed.is_set(),'benign guest output read failed')

    def result(self,timeout):
        deadline=time.monotonic()+timeout
        while self.process.poll() is None:
            self.check();require(time.monotonic()<deadline,'benign guest result timed out')
            time.sleep(0.05)
        for thread in self.threads:thread.join(timeout=max(0,deadline-time.monotonic()))
        require(not any(t.is_alive() for t in self.threads),'benign guest output did not close')
        self.check();return self.snapshot()

    def snapshot(self):
        with self.lock:return tuple(bytes(x) for x in self.buffers)


# A failed transient unit remains loaded until its sanitized exit status is
# observed. Do not retain raw journal lines, host paths or environment values.
def service_exit(unit):
    result=outer['command'](['/usr/bin/systemctl','show',unit,'-p','ExecMainCode','-p','ExecMainStatus','-p','Result'],check=False)
    rows=dict(line.split('=',1) for line in result.stdout.decode('ascii',errors='replace').splitlines() if '=' in line)
    out={}
    for key in ('ExecMainCode','ExecMainStatus'):
        if re.fullmatch(r'[0-9]{1,3}',rows.get(key,'')):out[key]=int(rows[key])
    if rows.get('Result') in {'success','exit-code','signal','core-dump','timeout','resources','protocol','start-limit-hit','oom-kill'}:
        out['Result']=rows['Result']
    if out.get('ExecMainStatus')==203:
        journal=outer['command'](['/usr/bin/sudo','-n','/usr/bin/journalctl','--unit='+unit,'--lines=16','--output=cat','--no-pager'],check=False)
        out['exec_errno']='unclassified'
        for pattern,category in ((rb'No such file or directory','ENOENT'),(rb'Permission denied','EACCES'),
                                 (rb'Exec format error','ENOEXEC'),(rb'Too many levels of symbolic links','ELOOP'),
                                 (rb'Not a directory','ENOTDIR'),(rb'Operation not permitted','EPERM')):
            if pattern in journal.stdout and len(journal.stdout)<=65536:
                out['exec_errno']=category;break
    return out


def launch_failure(process, out, err):
    """Publish only bounded fixed diagnostic categories, never raw runner logs."""
    result={'returncode':process.poll(),'stdout_bytes':len(out),'stderr_bytes':len(err)}
    if len(out)+len(err)>BoundedCapture.LIMIT:
        result['category']='output-bound';return result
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
    try:
        outer['command'](['/usr/bin/sudo','-n','/usr/bin/systemctl','stop',unit],check=False)
    finally:
        if process.poll() is None:
            process.kill();process.wait(timeout=5)
    result=outer['command'](['/usr/bin/systemctl','show',unit,'-p','ActiveState','-p','MainPID','-p','LoadState'],check=False)
    fields=dict(line.split('=',1) for line in result.stdout.decode('ascii').splitlines() if '=' in line)
    group=Path('/sys/fs/cgroup/system.slice')/unit
    require((fields.get('LoadState')=='not-found' or
             (fields.get('ActiveState') in ('inactive','failed') and fields.get('MainPID')=='0')) and
             (not group.exists() or 'populated 0' in (group/'cgroup.events').read_text().splitlines()),
            'benign guest service teardown unverified')
    if fields.get('ActiveState')=='failed':
        outer['command'](['/usr/bin/sudo','-n','/usr/bin/systemctl','reset-failed',unit],check=False)


def exercise(work,root,arch,controls,units,diagnostic):
    marker=work/'host-denial-canary';marker.write_bytes(b'synthetic host marker\n');before=acquire['sha'](marker)
    for paused in (False,True):
        unit='podcairn-guest-'+uuid.uuid4().hex+'.service'
        units.add(unit)
        start=time.monotonic()
        with subprocess.Popen(service(root,unit,arch,paused),stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.PIPE) as p:
            capture=BoundedCapture(p)
            try:
                if not paused:
                    observe(root,unit,arch,p,controls,capture)
                stdout,stderr=capture.result(12 if paused else 130)
                if paused:
                    require(p.returncode!=0 and 2<=time.monotonic()-start<12 and b'timeout' in stderr.lower(),
                            'guest runtime limit not independently demonstrated')
                    controls['runtime_limit']=True
                else:
                    require(p.returncode==0 and stdout.count(b'benign-guest-denial-pass')==1 and
                            b'benign-guest-denial-failed' not in stdout,'benign guest boot or denial failed')
                    controls['guest_denial_canary']=True
            except (ValueError,OSError,subprocess.SubprocessError):
                diagnostic.update(launch_failure(p,*capture.snapshot()))
                diagnostic['output_limit_exceeded']=capture.overflow.is_set()
                diagnostic['service_exit']=service_exit(unit)
                diagnostic['paused']=paused
                raise
            finally:
                stop(unit,p)
                units.remove(unit)
                for thread in capture.threads:thread.join(timeout=2)
                require(not any(t.is_alive() for t in capture.threads),'benign capture teardown unverified')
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
            receipt['package_layout']={}
            root,inputs=stage(work,receipt['acquisition'],arch,receipt['package_layout']);receipt['inputs']=inputs
            receipt['stage']='launch-preflight';receipt['launch_preflight']={}
            launch_preflight(root,arch,receipt['launch_preflight'])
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
