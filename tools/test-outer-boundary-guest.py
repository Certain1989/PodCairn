#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import runpy
import stat
import subprocess
import sys
import struct
import tempfile
import unittest
from pathlib import Path

G=runpy.run_path(str(Path(__file__).resolve().with_name('outer-boundary-guest.py')))

class Guest(unittest.TestCase):
    def test_exact_guest_command(self):
        for arch in ('amd64','arm64'):
            args=G['qemu_args'](arch)
            self.assertEqual(args[0],G['EXE'][arch])
            for option,value in (('-accel','tcg,thread=single'),('-nic','none'),('-monitor','none'),('-kernel','/guest/kernel'),('-initrd','/guest/initramfs')):
                self.assertEqual(args[args.index(option)+1],value)
            for forbidden in ('-drive','-blockdev','-device','-fsdev','-virtfs','-netdev','-qmp','-enable-kvm'):
                self.assertNotIn(forbidden,args)
            self.assertEqual(G['qemu_args'](arch,True),args+['-S'])
        with self.assertRaises(ValueError): G['qemu_args']('x86')

    def test_host_properties(self):
        unit='podcairn-guest-'+'a'*32+'.service'
        args=G['service'](Path('/var/tmp/fixture/root'),unit,'amd64')
        for v in ('DynamicUser=yes','PrivateNetwork=yes','PrivateDevices=yes','NoNewPrivileges=yes','RestrictAddressFamilies=AF_UNIX',
                  'ProtectSystem=strict','MemoryMax=1073741824','TasksMax=64','CPUQuota=100%','RuntimeMaxSec=120s','LimitFSIZE=1048576'):
            self.assertIn('--property='+v,args)
        self.assertIn('--property=RuntimeMaxSec=2s',G['service'](Path('/var/tmp/root'),unit,'arm64',True))
        with self.assertRaises(ValueError): G['service'](Path('relative'),unit,'amd64')
        with self.assertRaises(ValueError): G['service'](Path('/root'),'bad.service','amd64')

    def test_exact_initramfs(self):
        raw=G['initramfs'](b'fixture'); rows={};pos=0
        while pos<len(raw):
            self.assertEqual(raw[pos:pos+6],b'070701');f=[int(raw[pos+6+8*i:pos+14+8*i],16) for i in range(13)]
            pos+=110;name=raw[pos:pos+f[11]-1].decode();pos+=f[11];pos=(pos+3)//4*4
            data=raw[pos:pos+f[6]];pos+=f[6];pos=(pos+3)//4*4;rows[name]=(f,data)
        self.assertEqual(set(rows),{'dev','proc','sys','tmp','run','dev/console','dev/null','init','TRAILER!!!'})
        self.assertEqual(rows['init'][1],b'fixture'); self.assertEqual(rows['init'][0][1],stat.S_IFREG|0o555)
        self.assertEqual(rows['dev/console'][0][9:11],[5,1]);self.assertEqual(rows['dev/null'][0][9:11],[1,3])
        with self.assertRaises(ValueError): G['initramfs'](b'')

    def test_launch_failure_sanitizes_runner_output(self):
        class Finished:
            def poll(self): return 127
        result=G['launch_failure'](Finished(),b'private fixture do not disclose',
            b'error while loading shared libraries: libfixture.so.2: cannot open shared object file')
        self.assertEqual(result['categories'],['loader-library-missing'])
        self.assertEqual(result['missing_library'],'libfixture.so.2')
        self.assertNotIn('private fixture',str(result))
        result=G['launch_failure'](Finished(),b'',b'unknown error: private fixture')
        self.assertEqual(result['categories'],['unclassified'])
        self.assertNotIn('private fixture',str(result))

    def test_root_relative_native_loader(self):
        # The absolute link is resolved within the staged root, never the host.
        def fixture(path,machine,interp=None):
            head=bytearray(64);head[:6]=b'\x7fELF\x02\x01';struct.pack_into('<H',head,18,machine)
            struct.pack_into('<Q',head,32,64);struct.pack_into('<HH',head,54,56,1)
            ph=bytearray(56);raw=interp.encode()+b'\0' if interp else b''
            if interp:struct.pack_into('<I',ph,0,3);struct.pack_into('<Q',ph,8,120);struct.pack_into('<Q',ph,32,len(raw))
            path.write_bytes(head+ph+raw);path.chmod(0o755)
        with tempfile.TemporaryDirectory() as work:
            root=Path(work)/'root';(root/'usr/lib/aarch64-linux-gnu').mkdir(parents=True);(root/'usr/bin').mkdir()
            (root/'lib').symlink_to('usr/lib'); loader=root/'usr/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1'
            fixture(loader,183);alias=root/'usr/lib/ld-linux-aarch64.so.1';alias.symlink_to('/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1')
            exe=root/'usr/bin/qemu-system-aarch64';fixture(exe,183,'/lib/ld-linux-aarch64.so.1')
            result={};G['launch_preflight'](root,'arm64',result);self.assertTrue(result['interpreter_searchable']);self.assertTrue(result['elf_machine_verified'])
            self.assertEqual(G['root_executable'](root,'/lib/ld-linux-aarch64.so.1'),loader)
            loader.chmod(0o644)
            with self.assertRaisesRegex(ValueError,'not readable executable'):G['launch_preflight'](root,'arm64',{})
            loader.chmod(0o755);alias.unlink()
            with self.assertRaisesRegex(ValueError,'missing'):G['launch_preflight'](root,'arm64',{})
            alias.symlink_to('../../../../etc/passwd')
            with self.assertRaises(ValueError):G['launch_preflight'](root,'arm64',{})
            alias.unlink();alias.symlink_to('ld-linux-aarch64.so.1')
            with self.assertRaisesRegex(ValueError,'loop'):G['launch_preflight'](root,'arm64',{})
            with self.assertRaisesRegex(ValueError,'architecture'):G['elf_interp'](exe,'amd64')

    def test_live_output_limit(self):
        # Actual pipe producers: a small two-stream result and a flooding
        # forwarder. The controller never spools a temporary output file.
        for code,limit,overflow in (("import os;os.write(1,b'a');os.write(2,b'b')",16,False),
              ("import os;os.write(1,b'x'*8192)",128,True),
              ("import os;os.write(2,b'x'*8192)",128,True)):
            with subprocess.Popen([sys.executable,'-c',code],stdout=subprocess.PIPE,stderr=subprocess.PIPE) as p:
                capture=G['BoundedCapture'](p,limit)
                if overflow:
                    with self.assertRaisesRegex(ValueError,'output exceeds bound'):capture.result(5)
                    if p.poll() is None:p.kill();p.wait(timeout=5)
                    for thread in capture.threads:thread.join(timeout=2)
                    self.assertLessEqual(sum(map(len,capture.snapshot())),limit)
                else:self.assertEqual(capture.result(5),(b'a',b'b'))

    def test_scope_identity(self):
        e={'packages':[{'package':'a','sha256':'a'*64},{'package':'b','sha256':'b'*64}],
           'guest_kernel_packages':[{'package':'k','sha256':'c'*64}]}
        prior=G['closure_id'](e);e['packages'].reverse();self.assertEqual(G['closure_id'](e),prior)
        e['packages'][0]['sha256']='d'*64;self.assertNotEqual(G['closure_id'](e),prior)

if __name__=='__main__': unittest.main()
