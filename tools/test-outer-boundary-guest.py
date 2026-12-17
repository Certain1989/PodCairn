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

    @staticmethod
    def fixture(path,machine,interp=None):
        head=bytearray(64);head[:6]=b'\x7fELF\x02\x01';struct.pack_into('<H',head,18,machine)
        struct.pack_into('<Q',head,32,64);struct.pack_into('<HH',head,54,56,1)
        ph=bytearray(56);raw=interp.encode()+b'\0' if interp else b''
        if interp:struct.pack_into('<I',ph,0,3);struct.pack_into('<Q',ph,8,120);struct.pack_into('<Q',ph,32,len(raw))
        path.write_bytes(head+ph+raw);path.chmod(0o755)

    def test_root_relative_native_loader(self):
        # The absolute link is resolved within the staged root, never the host.
        with tempfile.TemporaryDirectory() as work:
            root=Path(work)/'root';(root/'usr/lib/aarch64-linux-gnu').mkdir(parents=True);(root/'usr/bin').mkdir()
            (root/'lib').symlink_to('usr/lib'); loader=root/'usr/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1'
            self.fixture(loader,183);alias=root/'usr/lib/ld-linux-aarch64.so.1';alias.symlink_to('/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1')
            exe=root/'usr/bin/qemu-system-aarch64';self.fixture(exe,183,'/lib/ld-linux-aarch64.so.1')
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

    @staticmethod
    def deb(work,name,populate):
        tree=work/name;tree.mkdir();(tree/'DEBIAN').mkdir()
        (tree/'DEBIAN/control').write_text(f'Package: {name}\nVersion: 1\nArchitecture: all\nMaintainer: Fixture <fixture@example.invalid>\nDescription: Synthetic extraction fixture\n')
        populate(tree)
        archive=work/'packages'/(name+'.deb')
        subprocess.run(['/usr/bin/dpkg-deb','--build',str(tree),str(archive)],check=True,
                       stdout=subprocess.DEVNULL,stderr=subprocess.PIPE,timeout=10)
        return {'package':name,'sha256':G['acquire']['sha'](archive),'size':archive.stat().st_size}

    def test_real_deb_merged_usr_loader_staging(self):
        # The old extraction order can replace a pre-created /lib symlink.
        # Both packages are real synthetic DEBs; no native executable runs.
        for legacy_first in (True,False):
            with self.subTest(legacy_first=legacy_first),tempfile.TemporaryDirectory() as temp:
                work=Path(temp);(work/'packages').mkdir();root=work/'root';root.mkdir()
                def modern(tree):
                    base=tree/'usr/lib';(base/'aarch64-linux-gnu').mkdir(parents=True)
                    self.fixture(base/'aarch64-linux-gnu/ld-linux-aarch64.so.1',183)
                    (base/'ld-linux-aarch64.so.1').symlink_to('/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1')
                    (tree/'usr/bin').mkdir();self.fixture(tree/'usr/bin/qemu-system-aarch64',183,'/lib/ld-linux-aarch64.so.1')
                def legacy(tree):
                    (tree/'lib/modules').mkdir(parents=True);(tree/'lib/modules/fixture').write_bytes(b'legacy')
                old=self.deb(work,'a-legacy' if legacy_first else 'z-legacy',legacy)
                new=self.deb(work,'z-modern' if legacy_first else 'a-modern',modern)
                # Independently reproduce the former direct-overlay behaviour.
                former=work/'former';(former/'usr/lib').mkdir(parents=True);(former/'lib').symlink_to('usr/lib')
                for archive in sorted((work/'packages').glob('*.deb')):
                    subprocess.run(['/usr/bin/dpkg-deb','-x',str(archive),str(former)],check=True,timeout=10)
                # Some dpkg versions may retain the alias. The staged result
                # must be correct regardless of that extraction behaviour.
                if not (former/'lib').is_symlink():
                    with self.assertRaisesRegex(ValueError,'missing'):
                        G['launch_preflight'](former,'arm64',{})
                layout={};G['unpack_packages'](work,root,{'packages':[new],'guest_kernel_packages':[old]},'arm64',layout)
                self.assertEqual((root/'lib').readlink(),Path('usr/lib'))
                self.assertEqual((root/'lib/modules/fixture').read_bytes(),b'legacy')
                self.assertTrue(layout['aliases_normalized'])
                self.assertEqual(layout['staged_package_count'],2)
                self.assertNotIn('current_package',layout)
                self.assertEqual(layout['alias_sources']['lib'],[{'package':old['package'],'kind':'directory'}])
                self.assertEqual({v['package'] for v in layout['interpreter_sources']},{new['package']})
                self.assertEqual({v['kind'] for v in layout['interpreter_sources']},{'regular','symlink'})
                result={};G['launch_preflight'](root,'arm64',result)
                self.assertTrue(result['interpreter_searchable'])
                self.assertEqual(result['interpreter_sha256'],G['acquire']['sha'](root/'usr/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1'))

    def test_real_deb_amd64_loader_and_vendor_alias(self):
        with tempfile.TemporaryDirectory() as temp:
            work=Path(temp);(work/'packages').mkdir();root=work/'root';root.mkdir()
            def loader_package(tree):
                base=tree/'usr/lib/x86_64-linux-gnu';base.mkdir(parents=True)
                self.fixture(base/'ld-linux-x86-64.so.2',62)
                (tree/'lib64').mkdir();(tree/'lib64/ld-linux-x86-64.so.2').symlink_to('/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2')
            def emulator_package(tree):
                (tree/'lib').symlink_to('usr/lib')
                (tree/'usr/bin').mkdir(parents=True)
                self.fixture(tree/'usr/bin/qemu-system-x86_64',62,'/lib64/ld-linux-x86-64.so.2')
            a=self.deb(work,'a-loader',loader_package);b=self.deb(work,'b-emulator',emulator_package)
            layout={};G['unpack_packages'](work,root,{'packages':[a,b],'guest_kernel_packages':[]},'amd64',layout)
            self.assertEqual(layout['alias_sources']['lib'],[{'package':'b-emulator','kind':'alias'}])
            self.assertEqual(layout['alias_sources']['lib64'],[{'package':'a-loader','kind':'directory'}])
            result={};G['launch_preflight'](root,'amd64',result)
            self.assertTrue(result['interpreter_searchable'])

    def test_real_deb_staging_rejects_conflicts_and_wrong_identity(self):
        for kind in ('file','symlink','alias','digest','missing'):
            with self.subTest(kind=kind),tempfile.TemporaryDirectory() as temp:
                work=Path(temp);(work/'packages').mkdir();root=work/'root';root.mkdir()
                def first(tree):
                    folder=tree/'usr/lib';folder.mkdir(parents=True)
                    if kind=='symlink': (folder/'fixture').symlink_to('/outside')
                    else: (folder/'fixture').write_bytes(b'first')
                def second(tree):
                    if kind=='alias': (tree/'lib').symlink_to('/outside');return
                    folder=tree/'lib';folder.mkdir()
                    if kind=='symlink':
                        (folder/'fixture').mkdir();(folder/'fixture/child').write_bytes(b'not allowed')
                    else: (folder/'fixture').write_bytes(b'second')
                a=self.deb(work,'a-first',first);b=self.deb(work,'b-second',second)
                if kind=='digest': b['sha256']='0'*64
                if kind=='missing': (work/'packages/b-second.deb').unlink()
                with self.assertRaises(ValueError):
                    G['unpack_packages'](work,root,{'packages':[a,b],'guest_kernel_packages':[]},'arm64',{})
                self.assertFalse((root/'lib').exists())
                if kind!='symlink': self.assertEqual((root/'usr/lib/fixture').read_bytes(),b'first')
                else: self.assertEqual((root/'usr/lib/fixture').readlink(),Path('/outside'))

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
