#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import runpy
import stat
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
        with tempfile.TemporaryFile() as out,tempfile.TemporaryFile() as err:
            out.write(b'private fixture do not disclose')
            err.write(b'error while loading shared libraries: libfixture.so.2: cannot open shared object file')
            result=G['launch_failure'](Finished(),out,err)
            self.assertEqual(result['categories'],['loader-library-missing'])
            self.assertEqual(result['missing_library'],'libfixture.so.2')
            self.assertNotIn('private fixture',str(result))
        with tempfile.TemporaryFile() as out,tempfile.TemporaryFile() as err:
            err.write(b'unknown error: private fixture')
            result=G['launch_failure'](Finished(),out,err)
            self.assertEqual(result['categories'],['unclassified'])
            self.assertNotIn('private fixture',str(result))

    def test_scope_identity(self):
        e={'packages':[{'package':'a','sha256':'a'*64},{'package':'b','sha256':'b'*64}],
           'guest_kernel_packages':[{'package':'k','sha256':'c'*64}]}
        prior=G['closure_id'](e);e['packages'].reverse();self.assertEqual(G['closure_id'](e),prior)
        e['packages'][0]['sha256']='d'*64;self.assertNotEqual(G['closure_id'](e),prior)

if __name__=='__main__': unittest.main()
