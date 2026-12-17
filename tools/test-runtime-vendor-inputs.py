#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic negative controls for vendor acquisition and static staging."""
import datetime as dt
import email.utils
import gzip
import json
import os
import io
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import struct
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import zipfile

R = runpy.run_path(str(Path(__file__).with_name('runtime-vendor-inputs.py')))
G = R['collect'].__globals__
ARCH = 'amd64'
NOW = dt.datetime(2026, 12, 17, tzinfo=dt.timezone.utc)
INDEX = 'stable/binary-amd64/Packages.gz'
RELEASE = ('Origin: Docker\nLabel: Docker CE\nSuite: noble\nDate: Wed, 16 Dec 2026 00:00:00 +0000\n'
           'Architectures: amd64 arm64\nComponents: stable test\nSHA256:\n ' + '1'*64 + ' 64 ' + INDEX + '\n')


def package(name, version):
    return (f'Package: {name}\nVersion: {version}\nArchitecture: amd64\n'
            f'Filename: dists/noble/pool/stable/amd64/{name}_1_amd64.deb\n'
            f'Size: 64\nSHA256: {"2"*64}\nDescription: synthetic\n')


class VendorInputs(unittest.TestCase):
    def test_primary_key_and_signature(self):
        key = R['KEY']
        row = 'fpr:::::::::' + key + ':\n'
        R['key_identity'](('pub::::::::::\n' + row + 'sub::::::::::\n' + row).encode())
        for bad in (row, 'pub::::::::::\n'+row+'pub::::::::::\n'+row, 'pub::::::::::\n'+row.replace(key,'0'*40)):
            with self.assertRaises(ValueError):
                R['key_identity'](bad.encode())
        sig = '[GNUPG:] VALIDSIG ' + ' '.join(['0']*9+[key]) + '\n'
        R['signature_identity'](sig.encode())
        with self.assertRaises(ValueError):
            R['signature_identity']((sig+'[GNUPG:] BADSIG example\n').encode())
        with self.assertRaises(ValueError):
            R['signature_identity'](sig.replace(key,'0'*40).encode())

    def test_signed_index_selection(self):
        result = R['release_index'](RELEASE.encode(), ARCH, NOW)
        self.assertEqual((result['index'], result['bytes'], result['sha256']), (INDEX,64,'1'*64))
        self.assertIsNone(result['codename'])
        self.assertEqual(R['release_index'](RELEASE.replace('Suite: noble','Suite: noble\nCodename: noble').encode(), ARCH, NOW)['codename'], 'noble')
        for invalid in (RELEASE.replace('Origin: Docker','Origin: other'), RELEASE.replace('Suite: noble','Suite: jammy'),
                        RELEASE.replace('Suite: noble','Suite: noble\nCodename: jammy'), RELEASE.replace('Suite: noble\n',''),
                        RELEASE.replace(' 64 ', ' 9999999999 '), RELEASE+RELEASE.split('SHA256:\n')[1],
                        RELEASE.replace('Date:', 'Valid-Until: Tue, 15 Dec 2026 00:00:00 +0000\nDate:')):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                R['release_index'](invalid.encode(), ARCH, NOW)

    def test_exact_package_identities(self):
        raw = '\n'.join(package(name, version) for name,version in R['VERSIONS'].items())
        self.assertEqual(R['packages'](raw.encode(),ARCH).keys(),R['VERSIONS'].keys())
        varied = raw.replace('Description: synthetic', 'Homepage:\nDescription: synthetic\n continuation').replace('Package: ', 'package:\t')
        self.assertEqual(R['packages'](varied.encode(),ARCH),R['packages'](raw.encode(),ARCH))
        for bad in (raw+ '\n'+raw, raw.replace('Architecture: amd64','Architecture: arm64'),
                    raw.replace('Size: 64','Size: 64\nsize: 64'), raw.replace('Size: 64','Size: 64\n continuation'),
                    raw.replace('pool/stable/amd64/','pool/stable/amd64/%2e%2e'),
                    raw.replace('pool/stable/amd64/','pool/stable/amd64/../'),
                    raw.replace('Size: 64','Size: 9999999999'), raw.replace('29.10.2','29.10.1')):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                R['packages'](bad.encode(), ARCH)

    def test_no_archive_path_extraction_or_execution(self):
        header = bytearray(64); header[:6] = b'\x7fELF\x02\x01'; struct.pack_into('<H',header,18,62)
        for mode in ('valid','wrong-arch','duplicate','link','missing'):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp); tarpath = root/'data.tar'
                with tarfile.open(tarpath,'w') as archive:
                    escape = tarfile.TarInfo('../../synthetic'); escape.size=64
                    archive.addfile(escape,io.BytesIO(header))
                    if mode != 'missing':
                        item = tarfile.TarInfo('./usr/bin/runc'); item.size=64
                        data = bytearray(header)
                        if mode == 'wrong-arch': struct.pack_into('<H',data,18,183)
                        if mode == 'link': item.type=tarfile.SYMTYPE; item.linkname='/synthetic'; item.size=0
                        archive.addfile(item,io.BytesIO(data[:item.size]))
                        if mode == 'duplicate': archive.addfile(item,io.BytesIO(data))
                if mode == 'valid':
                    self.assertEqual(R['members'](tarpath,{'runc':'usr/bin/runc'},root,ARCH)['runc']['size'],64)
                    self.assertEqual((root/'runc').stat().st_mode & 0o777,0o400)
                    self.assertEqual(set(p.name for p in root.iterdir()),{'runc','data.tar'})
                else:
                    with self.assertRaises(ValueError): R['members'](tarpath,{'runc':'usr/bin/runc'},root,ARCH)

    def test_bounded_subprocess_capture_and_download_contract(self):
        command = R['command']
        self.assertEqual(command([sys.executable,'-c','print("synthetic")'], 'fixture'), b'synthetic\n')
        with self.assertRaises(ValueError):
            command([sys.executable,'-c','import os; os.write(1,b"x"*65536)'], 'fixture', limit=4096)
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp)/'download'
            def curl(args, stage, **kw):
                self.assertEqual(args[-1], R['ORIGIN'] + 'gpg')
                self.assertIn('--write-out', args)
                self.assertGreater(kw['limit'], 10*2**20)
                target.write_bytes(b'fixture')
                return b'200'
            with patch.dict(G, {'command':curl}):
                R['fetch']('gpg',target,10*2**20)
            with patch.dict(G, {'command':lambda *a,**kw:b'302'}), self.assertRaises(ValueError):
                R['fetch']('gpg',target,10*2**20)
            with patch.dict(G, {'command':lambda *a,**kw: self.fail('unexpected fetch')}):
                for invalid in ('../gpg', 'dists/noble/%2e%2e', 'https://example.invalid/gpg'):
                    with self.assertRaises(ValueError):R['fetch'](invalid,target,1024)

    def test_metadata_failure_preserves_digest_without_qualifying_scope(self):
        import hashlib
        arch = next(a for a, machine in R['R']['ARCHES'].items() if machine == R['platform'].machine())
        name = 'docker-ce-cli'; version = R['VERSIONS'][name]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp); package_root = root/'package'; control = package_root/'DEBIAN'
            control.mkdir(parents=True)
            (control/'control').write_text(f'Package: {name}\nVersion: {version}\nArchitecture: {arch}\nMaintainer: Synthetic <fixture@example.invalid>\nDescription: synthetic\n')
            binary = package_root/'usr/bin/docker'; binary.parent.mkdir(parents=True)
            shutil.copyfile('/usr/bin/true', binary); binary.chmod(0o755)
            archive = root/'fixture.deb'
            subprocess.run(['/usr/bin/dpkg-deb','--build','--root-owner-group','-Zgzip',str(package_root),str(archive)],
                           check=True,stdout=subprocess.DEVNULL,timeout=30)
            row = {'package':name,'version':version,'architecture':arch,'bytes':archive.stat().st_size,'sha256':R['digest'](archive)}
            go = Path('/synthetic/go'); real_command = R['command']
            raw = json.dumps({'GoVersion':'go1.27.5','Main':{},'Settings':[{'Key':'GOARCH','Value':arch},
                              {'Key':'GOOS','Value':'linux'},{'Key':'CGO_CFLAGS','Value':'/private/synthetic'}]}).encode()
            def command(args, stage, **kw):
                if args[0] == str(go):
                    self.assertEqual(args[1:4],['version','-m','-json'])
                    self.assertEqual(Path(args[-1]).stat().st_mode & 0o777,0o400)
                    return raw
                return real_command(args,stage,**kw)
            work = root/'work'; work.mkdir(mode=0o700)
            with patch.dict(G,{'command':command}):
                result = R['inspect_package'](archive,row,work,arch,go)['binaries']['docker']
            self.assertIsNone(result['go'])
            self.assertEqual(result['go_metadata'],{'sha256':hashlib.sha256(raw).hexdigest(),'bytes':len(raw),
                                                   'reason':'missing-main-module'})
            self.assertEqual(result['go_error'],'GoMetadataError')
            self.assertEqual(result['go_source_observations']['valid_module_rows'],0)
            self.assertEqual(result['go_source_observations']['module_rows'],1)
            self.assertNotIn('/private/synthetic',json.dumps(result))

    def test_scanner_stream_controls(self):
        import re
        ident='GO-2000-999999'
        cfg={'config':{}}
        osv={'osv':{'id':ident}}
        finding={'finding':{'osv':ident,'trace':[{'module':'example.invalid/fixture','version':'v1.0.0'}]}}
        encode=lambda values: '\n'.join(json.dumps(x) for x in values).encode()
        report=re.compile(r'ID/GO-\d{4}-\d+\.json\Z')
        self.assertEqual(R['scan_messages'](encode([cfg,osv,finding]),report),([osv['osv']],[finding['finding']]))
        for values in ([],[cfg,cfg],[cfg,finding],[cfg,{'osv':{'id':'../file'}}],[cfg,{'osv':None}],[[],osv]):
            with self.subTest(values=values),self.assertRaises(ValueError):R['scan_messages'](encode(values),report)
        with self.assertRaises(ValueError):R['scan_messages'](b'{"config":{},"config":{}}',report)


class SignedRepositoryReplay(unittest.TestCase):
    """Real GPG/DEB/ELF parsing with synthetic metadata and scanner I/O.

    The transport and scanner output are fixtures. No vendor binary, scriptlet,
    real scanner or synthetic ELF is executed by these tests.
    """
    @classmethod
    def setUpClass(cls):
        cls.tmp=tempfile.TemporaryDirectory(prefix='vendor-replay-test-')
        cls.addClassCleanup(cls.tmp.cleanup)
        cls.root=Path(cls.tmp.name)
        cls.home=cls.root/'signing';cls.home.mkdir(mode=0o700)
        cls.gpg=['/usr/bin/gpg','--no-options','--homedir',str(cls.home),'--batch']
        cls.addClassCleanup(subprocess.run,['/usr/bin/gpgconf','--homedir',str(cls.home),'--kill','gpg-agent'],check=False,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        subprocess.run(cls.gpg+['--pinentry-mode','loopback','--passphrase','','--quick-generate-key',
                                 'Synthetic fixture <fixture@example.invalid>','ed25519','sign','0'],
                       check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=30)
        raw=subprocess.check_output(cls.gpg+['--with-colons','--list-keys'])
        cls.key=next(x.split(':')[9] for x in raw.decode().splitlines() if x.startswith('fpr:'))
        cls.pub=subprocess.check_output(cls.gpg+['--armor','--export',cls.key])
        cls.go=Path(shutil.which('go')).resolve(strict=True)
        cls.scanner=cls.root/'synthetic-scanner';cls.scanner.write_bytes(b'not executable')
        cls.context={'revision':'a'*40,'tree':'b'*40,'run_id':'123','run_attempt':'1'}
        cls.repositories={}
        src=cls.root/'main.go';src.write_text('package main\nfunc main() {}\n')
        for arch in R['R']['ARCHES']:
            elf=cls.root/('fixture-'+arch)
            subprocess.run([str(cls.go),'build','-trimpath','-o',str(elf),str(src)],cwd=cls.root,
                           env=dict(os.environ,GOARCH=arch,GOOS='linux',CGO_ENABLED='0',GO111MODULE='off',
                                    GOTOOLCHAIN='local',GOPROXY='off',GOWORK='off'),check=True,timeout=90)
            repo=cls.root/('repo-'+arch);repo.mkdir();cls.repositories[arch]=repo
            (repo/'gpg').write_bytes(cls.pub)
            paragraphs=[]
            for name,version in sorted(R['VERSIONS'].items()):
                package_root=cls.root/(arch+'-'+name);control=package_root/'DEBIAN';control.mkdir(parents=True)
                (control/'control').write_text(f'Package: {name}\nVersion: {version}\nArchitecture: {arch}\nMaintainer: Synthetic <fixture@example.invalid>\nDepends: libc6 (>= 2.34),\n libseccomp2 (>= 2.5.0)\nDescription: synthetic package\n')
                postinst=control/'postinst';postinst.write_text('#!/bin/sh\nexit 99\n');postinst.chmod(0o755)
                for path in R['BINARIES'][name].values():
                    dest=package_root/path;dest.parent.mkdir(parents=True,exist_ok=True);shutil.copyfile(elf,dest);dest.chmod(0o755)
                relative=f'dists/noble/pool/stable/{arch}/{name}_{version.split(":")[-1]}_{arch}.deb'
                target=repo/relative;target.parent.mkdir(parents=True,exist_ok=True)
                subprocess.run(['/usr/bin/dpkg-deb','--build','--root-owner-group','-Zgzip',str(package_root),str(target)],
                               check=True,stdout=subprocess.DEVNULL,timeout=30)
                paragraphs.append(f'Package: {name}\nVersion: {version}\nArchitecture: {arch}\nFilename: {relative}\nSize: {target.stat().st_size}\nSHA256: {R["digest"](target)}\nDescription: synthetic\n continuation\nHomepage:\n')
            index=f'stable/binary-{arch}/Packages.gz';indexfile=repo/'dists/noble'/index;indexfile.parent.mkdir(parents=True)
            indexfile.write_bytes(gzip.compress('\n'.join(paragraphs).encode(),mtime=0))
            release=(f'Origin: Docker\nLabel: Docker CE\nSuite: noble\nArchitectures: amd64 arm64\nComponents: stable test nightly\nDate: {email.utils.format_datetime(dt.datetime.now(dt.timezone.utc))}\nSHA256:\n {R["digest"](indexfile)} {indexfile.stat().st_size} {index}\n')
            cls.sign(repo,release,'InRelease')
            cls.sign(repo,release.replace('Suite: noble','Suite: jammy'),'wrong-suite')

    @classmethod
    def sign(cls,repo,text,name):
        plain=repo/'release-input';plain.write_text(text)
        subprocess.run(cls.gpg+['--yes','--local-user',cls.key,'--digest-algo','SHA256','--output',str(repo/'dists/noble'/name),'--clearsign',str(plain)],
                       check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=30)
        plain.unlink()

    def replay(self,arch,mode):
        repo=self.repositories[arch];out=self.root/(arch+'-result-'+mode)
        real_command=R['command'];db=runpy.run_path(str(Path(__file__).with_name('go-vulndb.py')))
        module='example.invalid/fixture';ident='GO-2000-999999';old='2020-01-01T00:00:00Z'
        advisory={'id':ident,'modified':old,'affected':[{'package':{'ecosystem':'Go','name':module}}]}
        record={'index/db.json':{'modified':old},'index/vulns.json':[{'id':ident,'modified':old,'aliases':[]}],
                'index/modules.json':[{'path':module,'vulns':[{'id':ident,'modified':old}]}],f'ID/{ident}.json':advisory}
        def fixture_fetch(relative,target,maximum):
            source=repo/relative
            if mode=='wrong-suite' and relative.endswith('/InRelease'):source=source.with_name('wrong-suite')
            data=source.read_bytes()
            if mode=='bad-signature' and relative.endswith('/InRelease'):data=data.replace(b'Suite: noble',b'Suite: jammy')
            if mode=='bad-index' and relative.endswith('Packages.gz'):data=data[:-1]+bytes([data[-1]^1])
            if mode=='bad-package' and '/docker-ce_' in relative:data=data[:-1]+bytes([data[-1]^1])
            self.assertLessEqual(len(data),maximum);target.write_bytes(data)
        def fixture_command(args,stage,**kw):
            if args[0]==str(self.go) and args[1:4]==['version','-m','-json']:
                if args[-1]==str(self.scanner):
                    return json.dumps({'Path':'golang.org/x/vuln/cmd/govulncheck','Main':{'Version':db['SCANNER']}}).encode()
                return json.dumps({'GoVersion':'go1.27.5','Main':{'Path':module,'Version':'v1.0.0'},
                                   'Settings':[{'Key':'GOARCH','Value':arch},{'Key':'GOOS','Value':'linux'},{'Key':'CGO_CFLAGS'}]}).encode()
            if args[0]==str(self.scanner):
                self.assertEqual(Path(args[-1]).stat().st_mode & 0o777,0o400)
                if mode=='bad-scanner' and Path(args[-1]).name=='dockerd':return b'not-json'
                version='v2.0.0' if mode=='bad-finding' and Path(args[-1]).name=='dockerd' else 'v1.0.0'
                return '\n'.join(json.dumps(x) for x in ({'config':{}},{'osv':advisory},{'finding':{'osv':ident,'trace':[{'module':module,'version':version}]}})).encode()
            return real_command(args,stage,**kw)
        real_fetch=db['fetch']
        def fixture_db(root):
            def curl(args,**kw):
                self.assertEqual(args[-1],db['SOURCE'])
                with zipfile.ZipFile(Path(args[args.index('--output')+1]),'w') as archive:
                    for path,value in record.items():archive.writestr(path,json.dumps(value))
                return '200'
            with patch.object(subprocess,'check_output',side_effect=curl):real_fetch(root)
        db['fetch']=fixture_db
        from types import SimpleNamespace
        with patch.dict(G,{'KEY':self.key,'fetch':fixture_fetch,'command':fixture_command,'runpy':SimpleNamespace(run_path=lambda _:db)}), \
                patch.object(R['platform'],'machine',return_value=R['R']['ARCHES'][arch]):
            ok=R['collect'](arch,self.context,out,self.go,None if mode=='missing-scanner' else self.scanner)
        result=json.loads((out/'receipt.json').read_text())
        self.assertEqual({k:result[k] for k in self.context},self.context)
        self.assertEqual((result['admission'],result['installation'],result['execution']),('not-qualified','not-run','not-run'))
        self.assertNotIn(str(self.root),json.dumps(result))
        self.assertTrue(set(p.name for p in out.iterdir()) <= {'receipt.json','vendor-key.asc','InRelease','Packages.gz'})
        return ok,result,out

    def test_complete_replay_both_architectures(self):
        for arch in self.repositories:
            with self.subTest(arch=arch):
                ok,r,out=self.replay(arch,'valid');self.assertTrue(ok,r.get('failure'))
                self.assertEqual((r['status'],r['package_observation']),('observed','complete'))
                self.assertIsNone(r['release']['codename'])
                self.assertEqual(r['packages']['docker-ce']['binaries']['docker-init']['archive_path'],'usr/libexec/docker/docker-init')
                self.assertEqual(sum(len(x['binaries']) for x in r['packages'].values()),8)
                self.assertEqual(len(r['static_dependencies']['programs']),8)
                self.assertEqual(r['static_dependencies']['loader_binding'],'unverified')
                self.assertEqual(r['static_dependencies']['package_authentication'],'unverified')
                for package in r['packages'].values():
                    for name,info in package['binaries'].items():
                        if name != 'docker-init':
                            self.assertEqual(info['go_scan']['module_projection']['scope'],info['go_scan']['complete_module_scope'])
                self.assertEqual(r['packages']['docker-ce']['control']['Depends'],'libc6 (>= 2.34), libseccomp2 (>= 2.5.0)')
                self.assertEqual(set(p.name for p in out.iterdir()),{'receipt.json','vendor-key.asc','InRelease','Packages.gz'})

    def test_failure_evidence_and_independent_package_progress(self):
        for mode,stage in (('bad-signature','release-signature'),('wrong-suite','release-scope'),('bad-index','package-index')):
            with self.subTest(mode=mode):
                ok,r,out=self.replay(ARCH,mode);self.assertFalse(ok);self.assertEqual(r['failure']['stage'],stage)
                self.assertEqual((out/'InRelease').exists(),mode!='bad-signature')
                self.assertFalse((out/'Packages.gz').exists())
        ok,r,_=self.replay(ARCH,'bad-package');self.assertFalse(ok)
        self.assertFalse(r['packages']['docker-ce']['archive_verified'])
        self.assertEqual(r['packages']['docker-ce']['failure']['stage'],'archive')
        self.assertEqual(set(r['packages']['docker-ce-cli']['binaries']),{'docker'})
        self.assertEqual(set(r['packages']['containerd.io']['binaries']),R['BINARIES']['containerd.io'].keys())
        ok,r,_=self.replay(ARCH,'missing-scanner');self.assertFalse(ok)
        self.assertEqual(r['package_observation'],'complete');self.assertEqual(r['go_scan_error'],'scanner-preparation-unavailable')
        ok,r,_=self.replay(ARCH,'bad-scanner');self.assertFalse(ok)
        self.assertEqual(r['package_observation'],'complete')
        self.assertIn('go_scan_error',r['packages']['docker-ce']['binaries']['dockerd'])
        self.assertEqual(r['packages']['docker-ce-cli']['binaries']['docker']['go_scan']['status'],'observed')
        ok,r,_=self.replay(ARCH,'bad-finding');self.assertFalse(ok)
        bad=r['packages']['docker-ce']['binaries']['dockerd']
        self.assertIn('go_scan_error',bad)
        self.assertEqual(bad['go_scan']['complete_module_scope'],'unverified')
        self.assertEqual(bad['go_scan_error']['stage'],'scanner-scope-consistency')
        self.assertIn('module_projection',bad['go_scan'])
        self.assertEqual(len(bad['go_scan']['findings']),1)


if __name__ == '__main__':
    unittest.main(verbosity=2)
