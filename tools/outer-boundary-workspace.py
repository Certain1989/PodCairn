#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Benign native workspace diagnostic: no candidate, package or scriptlet execution.

Observe a disposable systemd service with a read-only synthetic input and
size/inode-bounded temporary workspace. Deliberate fixed output overflow must
be stopped by the parent and the entire service must be torn down.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import runpy
import subprocess
import tempfile
import time
import uuid

HERE = Path(__file__).resolve().parent
outer = runpy.run_path(str(HERE/'outer-boundary-canary.py'))
# Reuse the previously tested bounded capture and cgroup teardown diagnostics.
guest = runpy.run_path(str(HERE/'outer-boundary-guest.py'))
require, command = outer['require'], outer['command']
SIZE = 1048576
INODES = 128
OUTPUT = 32768
CANARY = r'''package main
import("bytes";"errors";"fmt";"os";"syscall";"time")
var ordinal int
func check(ok bool) { ordinal++; if !ok { fmt.Printf("workspace-canary-fail:%d\n",ordinal); os.Exit(1) } }
func main(){
 check(len(os.Args)>=2 && os.Getuid()!=0 && os.Geteuid()!=0)
 if os.Args[1]=="descendant" || os.Args[1]=="timeout" { time.Sleep(30*time.Second); os.Exit(1) }
 check(len(os.Args)==3)
 for _,k:=range []string{"GITHUB_TOKEN","GH_TOKEN","ACTIONS_RUNTIME_TOKEN","ACTIONS_ID_TOKEN_REQUEST_TOKEN","ACTIONS_ID_TOKEN_REQUEST_URL"}{check(os.Getenv(k)=="")}
 for _,p:=range []string{os.Args[2],"/run/docker.sock","/dev/kvm","/dev/net/tun"}{_,e:=os.Stat(p);check(e!=nil)}
 input,e:=os.ReadFile("/input");check(e==nil&&string(input)=="synthetic input\n")
 check(errors.Is(os.WriteFile("/input",[]byte("changed"),0600),syscall.EROFS))
 check(os.WriteFile("/tmp/forbidden",[]byte("x"),0600)!=nil)
 check(os.WriteFile("/var/tmp/forbidden",[]byte("x"),0600)!=nil)
 for _,af:=range []int{syscall.AF_INET,syscall.AF_INET6}{fd,e:=syscall.Socket(af,syscall.SOCK_STREAM,0);if e==nil{syscall.Close(fd)};check(e!=nil)}
 check(syscall.Setuid(0)!=nil)
 if os.Args[1]=="overflow" {
  child,e:=os.StartProcess("/canary",[]string{"/canary","descendant"},&os.ProcAttr{Files:[]*os.File{os.Stdin,os.Stdout,os.Stderr}});check(e==nil&&child.Pid>0)
  time.Sleep(6*time.Second)
  for {if _,e:=os.Stdout.Write(bytes.Repeat([]byte("x"),4096));e!=nil{time.Sleep(30*time.Second);os.Exit(1)}}
 }
 check(os.Args[1]=="normal")
 check(os.WriteFile("/work/first",make([]byte,768*1024),0600)==nil)
 check(errors.Is(os.WriteFile("/work/second",make([]byte,768*1024),0600),syscall.ENOSPC))
 check(os.Remove("/work/first")==nil&&os.Remove("/work/second")==nil)
 for i:=0;i<256;i++ {e:=os.WriteFile(fmt.Sprintf("/work/inode-%d",i),nil,0600);if errors.Is(e,syscall.ENOSPC){check(i>0&&i<128);time.Sleep(6*time.Second);fmt.Println("workspace-canary-pass");return};check(e==nil)}
 check(false)
}'''


def service(root,unit,mode,marker):
    require(mode in ('normal','overflow','timeout') and root.is_absolute() and
            re.fullmatch(r'podcairn-workspace-[0-9a-f]{32}\.service',unit),'invalid workspace diagnostic context')
    # DynamicUser implies PrivateTmp and it cannot be disabled. Mask both
    # temporary directories explicitly so only the quota-bound workspace is writable.
    properties = list(outer['PROPERTIES'])
    properties += ['WorkingDirectory=/work','KillMode=control-group',
                   'TemporaryFileSystem=/work:rw,nosuid,nodev,size=1048576,nr_inodes=128,mode=1777',
                   'ReadWritePaths=/work','ReadOnlyPaths=/input','InaccessiblePaths=/tmp /var/tmp -/dev/shm -/dev/mqueue',
                   'UnsetEnvironment=GITHUB_TOKEN GH_TOKEN ACTIONS_RUNTIME_TOKEN ACTIONS_ID_TOKEN_REQUEST_TOKEN ACTIONS_ID_TOKEN_REQUEST_URL']
    return ['/usr/bin/sudo','-n','/usr/bin/systemd-run','--wait','--pipe','--unit='+unit,
            '--property=RootDirectory='+str(root),'--property=RuntimeMaxSec='+('2s' if mode=='timeout' else '20s'),
            *('--property='+x for x in properties),'/canary',mode,str(marker)]


def mount_observations(text,capacity):
    rows = {}
    for line in text.splitlines():
        left,sep,right=line.partition(' - ')
        cols=left.split(); fs=right.split()
        require(sep and len(cols)>=6 and len(fs)==3,'invalid mount observation')
        rows.setdefault(cols[4],[]).append((set(cols[5].split(',')),fs[0]))
    def single(path):
        return rows[path][0] if len(rows.get(path,[]))==1 else (set(),'')
    work,typ=single('/work'); root,_=single('/')
    parts=capacity.split(':')
    return {'readonly_root':'ro' in root,
            'private_workspace':typ=='tmpfs' and {'rw','nosuid','nodev'}<=work,
            'workspace_capacity':len(parts)==4 and all(x.isdecimal() for x in parts[:3]) and
              int(parts[0])*int(parts[1])==SIZE and int(parts[2])==INODES and parts[3]=='tmpfs'}


def input_observations(observed,expected,readonly):
    # statvfs reports the effective mount of the actual file, including a
    # read-only parent mount. An explicit ReadOnlyPaths entry may be redundant.
    return {'exact_input':outer['same_file_identity'](observed,expected),
            'readonly_input':readonly=='1'}


def failure_observations(unit,process,capture):
    out,err=capture.snapshot()
    result=guest['launch_failure'](process,out,err)
    result['output_limit_exceeded']=capture.overflow.is_set()
    result['service_exit']=guest['service_exit'](unit)
    match=re.fullmatch(rb'workspace-canary-fail:([1-9][0-9]{0,2})\n',out)
    if match:
        result['canary_check']=int(match.group(1))
    return result


def observe(root,unit,process,capture,controls,descendant=False):
    deadline=time.monotonic()+10
    expected_group='/system.slice/'+unit
    expected_root=guest['identity'](root); expected_exe=guest['identity'](root/'canary')
    expected_input=guest['identity'](root/'input')
    require(expected_root!=guest['identity']('/') and outer['same_file_identity'](expected_input,expected_input),'invalid synthetic root or input')
    host_net=os.readlink('/proc/self/ns/net')
    while time.monotonic()<deadline and process.poll() is None:
        capture.check()
        out=command(['/usr/bin/systemctl','show',unit,'-p','MainPID','-p','ControlGroup'],check=False)
        values=dict(x.split('=',1) for x in out.stdout.decode('ascii').splitlines() if '=' in x)
        pid=values.get('MainPID','')
        if re.fullmatch(r'[1-9][0-9]{0,9}',pid) and values.get('ControlGroup')==expected_group:
            proc=Path('/proc')/pid; group=Path('/sys/fs/cgroup')/expected_group.lstrip('/')
            def read(path):
                return command(['/usr/bin/sudo','-n','/usr/bin/cat',str(path)]).stdout
            try:
                status=dict((k,v.strip()) for k,v in (l.split(':',1) for l in read(proc/'status').decode('ascii').splitlines() if ':' in l))
                uid=status.get('Uid','').split()
                env_names={x.split(b'=',1)[0] for x in read(proc/'environ').split(b'\0') if b'=' in x}
                child_net=command(['/usr/bin/sudo','-n','/usr/bin/readlink',str(proc/'ns/net')]).stdout.decode().strip()
                obs=outer['limit_observations']((group/'memory.max').read_text().strip(),(group/'pids.max').read_text().strip(),
                   (group/'cpu.max').read_text().split(),guest['identity'](proc/'root'),expected_root,
                   guest['identity'](proc/'exe'),expected_exe,host_net,child_net)
                capacity=command(['/usr/bin/sudo','-n','/usr/bin/stat','-f','-c','%S:%b:%c:%T',str(proc/'root/work')]).stdout.decode().strip()
                obs.update(mount_observations(read(proc/'mountinfo').decode(),capacity))
                input_path=proc/'root/input'
                readonly=command(['/usr/bin/sudo','-n','/usr/bin/python3','-I','-c',
                    'import os,sys; print(int(bool(os.statvfs(sys.argv[1]).f_flag & os.ST_RDONLY)))',
                    str(input_path)]).stdout.decode('ascii').strip()
                obs.update(input_observations(guest['identity'](input_path),expected_input,readonly))
                obs.update(nonroot_no_capabilities=len(uid)==4 and all(v.isdecimal() and int(v)>0 for v in uid) and status.get('CapEff')=='0000000000000000',
                    kernel_privilege_controls=status.get('NoNewPrivs')=='1' and status.get('Seccomp')=='2',
                    no_runner_tokens=not any(k.startswith((b'ACTIONS_',b'GITHUB_',b'GH_')) for k in env_names))
                if descendant:obs['descendant_observed']=len((group/'cgroup.procs').read_text().splitlines())>=2
                controls.update(obs)
                if all(obs.values()):return
            except (FileNotFoundError,ProcessLookupError,subprocess.CalledProcessError):pass
        time.sleep(0.1)
    raise ValueError('actual native workspace controls not observed')


def exercise(work,receipt):
    require(platform.system()=='Linux' and Path('/proc/1/comm').read_text().strip()=='systemd','systemd is not host service manager')
    marker=work/'marker'; marker.write_bytes(b'synthetic host marker\n')
    root=work/'root'; root.mkdir()
    src=work/'canary.go';src.write_text(CANARY)
    program=work/'canary'
    subprocess.run(['go','build','-trimpath','-o',str(program),str(src)],env=dict(os.environ,CGO_ENABLED='0',GO111MODULE='off',GOTOOLCHAIN='local',GOWORK='off',GOPROXY='off'),check=True,timeout=90)
    receipt['canary_sha256']=hashlib.sha256(program.read_bytes()).hexdigest()
    command(['/usr/bin/sudo','-n','/usr/bin/install','-m','0555','-o','root','-g','root',str(program),str(root/'canary')])
    inp=work/'input';inp.write_bytes(b'synthetic input\n')
    command(['/usr/bin/sudo','-n','/usr/bin/install','-m','0666','-o','root','-g','root',str(inp),str(root/'input')])
    for name in ('dev','proc','sys','tmp','var','var/tmp','run','work'):
        command(['/usr/bin/sudo','-n','/usr/bin/install','-d','-m','0777' if name=='tmp' else '0755','-o','root','-g','root',str(root/name)])
    command(['/usr/bin/sudo','-n','/usr/bin/chown','root:root',str(root)])
    for mode in ('normal','overflow','timeout'):
        unit='podcairn-workspace-'+uuid.uuid4().hex+'.service'
        controls=receipt['trials'][mode]={};start=time.monotonic()
        with subprocess.Popen(service(root,unit,mode,marker),stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.PIPE) as p:
            capture=guest['BoundedCapture'](p,OUTPUT)
            try:
                if mode!='timeout':observe(root,unit,p,capture,controls,descendant=mode=='overflow')
                if mode=='overflow':
                    deadline=time.monotonic()+12
                    while not capture.overflow.is_set() and p.poll() is None and time.monotonic()<deadline:time.sleep(0.05)
                    require(capture.overflow.is_set() and not capture.read_failed.is_set() and sum(map(len,capture.snapshot()))==OUTPUT and time.monotonic()-start<20,'outer output bound not demonstrated')
                    controls['output_bound']=True
                else:
                    out,err=capture.result(25 if mode=='normal' else 10)
                    if mode=='normal':
                        require(p.returncode==0 and out==b'workspace-canary-pass\n','benign workspace denial or quota check failed')
                        controls['input_and_workspace_denial']=True
                    else:
                        require(p.returncode!=0 and 2<=time.monotonic()-start<10 and b'timeout' in err.lower(),'workspace timeout not demonstrated')
                        controls['runtime_limit']=True
            except (ValueError,OSError,subprocess.SubprocessError):
                receipt['diagnostic']=failure_observations(unit,p,capture)
                receipt['diagnostic']['trial']=mode
                raise
            finally:
                guest['stop'](unit,p)
                for t in capture.threads:t.join(timeout=3)
                require(not any(t.is_alive() for t in capture.threads),'forwarder teardown not observed')
                controls['teardown']=True
    require(marker.read_bytes()==b'synthetic host marker\n' and (root/'input').read_bytes()==b'synthetic input\n' and not list((root/'work').iterdir()) and not (root/'tmp/forbidden').exists() and not (root/'var/tmp/forbidden').exists(),'synthetic host or root changed')
    receipt['unchanged_inputs']=True


def main(args):
    require(platform.machine()==outer['MACHINES'][args.arch] and all(re.fullmatch(r'[0-9a-f]{40}',x) for x in (args.revision,args.tree)) and all(re.fullmatch(r'[1-9][0-9]{0,19}',x) for x in (args.run,args.attempt)),'invalid workspace context')
    receipt={'format':1,'kind':'benign-native-workspace','admission':'not-qualified','candidate_execution':'not-run','containment':'unverified','architecture':args.arch,'revision':args.revision,'tree':args.tree,'run_id':args.run,'run_attempt':args.attempt,'status':'failed','trials':{},'harnesses':{n:hashlib.sha256((HERE/n).read_bytes()).hexdigest() for n in ('outer-boundary-workspace.py','outer-boundary-canary.py','outer-boundary-guest.py')}}
    work=Path(tempfile.mkdtemp(prefix='podcairn-workspace-',dir='/var/tmp'))
    try:
        exercise(work,receipt);receipt['status']='benign-controls-observed'
    except (ValueError,OSError,subprocess.SubprocessError) as e:
        receipt['failure']=str(e) if type(e) is ValueError and re.fullmatch(r'[a-zA-Z0-9 ,_-]{1,120}',str(e)) else type(e).__name__
    finally:
        try:
            command(['/usr/bin/sudo','-n','/usr/bin/rm','-rf','--',str(work)])
            receipt['root_removed']=not work.exists()
            require(receipt['root_removed'],'synthetic workspace teardown failed')
        except (ValueError,OSError,subprocess.SubprocessError):receipt['status']='failed';receipt['failure']='synthetic workspace teardown failed'
        with args.output.open('x') as out:json.dump(receipt,out,sort_keys=True);out.write('\n')
    return receipt['status']=='benign-controls-observed'


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('arch',choices=tuple(outer['MACHINES']))
    for name in ('revision','tree','run','attempt'):parser.add_argument(name)
    parser.add_argument('output',type=Path)
    raise SystemExit(0 if main(parser.parse_args()) else 1)
