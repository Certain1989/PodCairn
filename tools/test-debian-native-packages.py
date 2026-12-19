#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Controls for download-only archive acquisition and exact-byte receipts."""
import hashlib
import io
import json
from pathlib import Path
import runpy
import subprocess
import tempfile
import tarfile
import unittest
from unittest.mock import patch

A = runpy.run_path(str(Path(__file__).with_name('debian-native-packages.py')))


def row(name,arch,data):
    return {'name':name,'architecture':arch,'version':'1.0-1','source':name,'source_version':'1.0-1',
            'bytes':len(data),'sha256':hashlib.sha256(data).hexdigest(),'archive_path':'synthetic'}


class Acquisition(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(); self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        common = row('common','all',b'common')
        amd = row('compiler','amd64',b'amd64'); arm = row('compiler','arm64',b'arm64')
        extra = row('recipient','all',b'recipient')
        self.bytes = {p['sha256']:data for p,data in ((common,b'common'),(amd,b'amd64'),(arm,b'arm64'),(extra,b'recipient'))}
        self.plan = {'revision':'1'*40,'tree':'2'*40,'run_id':'3','run_attempt':'1','architectures':{
            'amd64':{'build':{'packages':[common,amd]},'recipient':{'packages':[common,amd,extra]}},
            'arm64':{'build':{'packages':[common,arm]},'recipient':{'packages':[common,arm,extra]}}}}
        self.expected = self.root/'plan.json'; self.raw = json.dumps(self.plan,sort_keys=True).encode()
        self.expected.write_bytes(self.raw)
        self.output = self.root/'output'; self.configs = {'amd64':self.root/'amd64.conf','arm64':self.root/'arm64.conf'}
        self.calls = []

    def fetch(self,config,directory,rows):
        self.calls.append((config,[r['sha256'] for r in rows]))
        for r in rows:
            (directory/(r['name']+'.deb')).write_bytes(self.bytes[r['sha256']])

    def acquire(self,fetch=None):
        return A['acquire'](self.plan,self.raw,self.configs,self.expected,self.output,fetch=fetch or self.fetch)

    def test_complete_deduplicated_inventory(self):
        r = self.acquire()
        self.assertEqual(len(r['packages']),4); self.assertEqual(len(self.calls),2)
        self.assertEqual([len(x[1]) for x in self.calls],[3,1])
        self.assertEqual(r['plan_sha256'],hashlib.sha256(self.raw).hexdigest())
        self.assertEqual(r['admission'],'not-qualified'); self.assertEqual(r['execution'],'not-run')
        self.assertEqual(r,json.loads((self.output/'receipt.json').read_text()))
        self.assertEqual({p.name for p in self.output.iterdir()}, {'receipt.json'})

    def test_changed_plan_precedes_download(self):
        self.expected.write_bytes(b'changed')
        with self.assertRaises(ValueError): self.acquire()
        self.assertEqual(self.calls,[]); self.assertFalse(self.output.exists())

    def test_existing_output_preserved(self):
        self.output.mkdir(); marker = self.output/'keep'; marker.write_bytes(b'keep')
        with self.assertRaises(FileExistsError): self.acquire()
        self.assertEqual(marker.read_bytes(),b'keep'); self.assertEqual(self.calls,[])

    def test_missing_and_corrupt_download_refused(self):
        for missing in (True,False):
            def bad(config,directory,rows):
                self.fetch(config,directory,rows)
                p = next(directory.iterdir())
                if missing: p.unlink()
                else: p.write_bytes(b'wrong')
            with self.subTest(missing=missing),self.assertRaises(ValueError): self.acquire(bad)
            self.assertFalse(self.output.exists())

    def test_extra_and_linked_download_refused(self):
        for linked in (True,False):
            def bad(config,directory,rows):
                self.fetch(config,directory,rows)
                p = next(directory.iterdir()); extra = directory/'extra.deb'
                if linked: extra.symlink_to(p)
                else: extra.write_bytes(b'foreign')
            with self.subTest(linked=linked),self.assertRaises(ValueError): self.acquire(bad)
            self.assertFalse(self.output.exists())

    def test_conflicting_profile_or_digest(self):
        for field,value in (('version','2.0-1'),('architecture','all'),('bytes',2)):
            p = json.loads(self.raw)
            p['architectures']['amd64']['recipient']['packages'][1][field] = value
            with self.subTest(field=field),self.assertRaises(ValueError): A['selected'](p)

    def test_invalid_arch_and_combined_bound(self):
        p = json.loads(self.raw); p['architectures']['amd64']['build']['packages'][1]['architecture']='arm64'
        with self.assertRaises(ValueError): A['selected'](p)
        p = json.loads(self.raw)
        for profiles in p['architectures'].values():
            for profile in profiles.values():
                for r in profile['packages']: r['bytes']=A['MAX_BYTES']
        with self.assertRaises(ValueError): A['selected'](p)

    def test_uapi_inventory_without_extraction(self):
        archive = self.root/'headers.tar'
        with tarfile.open(archive,'w') as t:
            header = tarfile.TarInfo('./usr/include/fixture.h')
            header.mode=0o644; header.size=4
            t.addfile(header,io.BytesIO(b'test'))
            link = tarfile.TarInfo('./usr/include/alias.h'); link.type=tarfile.SYMTYPE; link.linkname='fixture.h'
            t.addfile(link)
        rows = A['uapi_members'](archive)
        self.assertEqual(len(rows),2)
        self.assertEqual(rows[1]['sha256'],hashlib.sha256(b'test').hexdigest())
        self.assertEqual(rows[0]['target'],'fixture.h')
        self.assertFalse((self.root/'usr').exists())

    def test_real_deb_metadata_and_data_inventory(self):
        root=self.root/'fixture'; (root/'DEBIAN').mkdir(parents=True)
        (root/'DEBIAN/control').write_text('Package: linux-libc-dev\nVersion: 1.0-1\nArchitecture: all\nMaintainer: Synthetic <fixture@example.invalid>\nDescription: Synthetic header fixture\n')
        header=root/'usr/include/fixture.h'; header.parent.mkdir(parents=True); header.write_bytes(b'header')
        archive=self.root/'fixture.deb'
        subprocess.run(['/usr/bin/dpkg-deb','--build','--root-owner-group',str(root),str(archive)],
                       check=True,stdout=subprocess.DEVNULL,timeout=10)
        identity=row('linux-libc-dev','all',archive.read_bytes()); identity['source']='linux'
        result=A['inspect_uapi'](archive,identity,self.root)
        self.assertEqual(result['installation'],'not-run')
        self.assertEqual(next(x for x in result['entries'] if x['path']=='/usr/include/fixture.h')['sha256'],
                         hashlib.sha256(b'header').hexdigest())

    def test_uapi_rejects_traversal_duplicates_and_special_files(self):
        for names,kind in ((['../escape'],tarfile.REGTYPE),(['fixture','fixture'],tarfile.REGTYPE),(['fifo'],tarfile.FIFOTYPE)):
            archive=self.root/'invalid.tar'
            with tarfile.open(archive,'w') as t:
                for name in names:
                    member=tarfile.TarInfo(name); member.type=kind; t.addfile(member)
            with self.subTest(names=names),self.assertRaises(ValueError): A['uapi_members'](archive)

    def test_sparse_mirror_uses_original_signed_paths(self):
        data=b'archive'; metadata=b'signed metadata'; index=b'index'
        signed=self.root/'verified/trixie/InRelease'; signed.parent.mkdir(parents=True);signed.write_bytes(metadata)
        idx=signed.parent/'main/binary-amd64/Packages.xz';idx.parent.mkdir(parents=True);idx.write_bytes(index)
        keyring=self.root/'verified/keyring.gpg';keyring.write_bytes(b'keyring')
        receipt=self.root/'verified/receipt.json';receipt.write_bytes(b'{"kind":"synthetic"}\n')
        identity=lambda b:{'bytes':len(b),'sha256':hashlib.sha256(b).hexdigest()}
        spec={'imports':{'debian':'20261215T204305Z'},'releases':{'trixie':{**identity(metadata),
              'indexes':{'main/binary-amd64/Packages.xz':identity(index)}}},
              'keyring':{'sha256':hashlib.sha256(b'keyring').hexdigest()}}
        archive=self.root/'archive.deb';archive.write_bytes(data)
        r=row('compiler','amd64',data);filename='pool/main/c/compiler/compiler_1.0-1_amd64.deb'
        r.update(archive_path='/archive/debian/20261215T204305Z/'+filename,filenames=[filename])
        actual={r['sha256']:archive}; groups={'amd64':{'compiler':r}}
        mirror=self.root/'mirror';files=A['local_mirror'](spec,self.root/'verified',groups,actual,mirror)
        self.assertEqual(len(files),5)
        self.assertEqual((mirror/r['archive_path'].lstrip('/')).read_bytes(),data)
        self.assertEqual((mirror/'archive/debian/20261215T204305Z/dists/trixie/InRelease').read_bytes(),metadata)
        self.assertEqual((mirror/'archive-keyring.gpg').read_bytes(),b'keyring')
        self.assertEqual((mirror/'receipt.json').read_bytes(),b'{"kind":"synthetic"}\n')
        self.assertEqual(mirror.stat().st_mode & 0o777,0o555)
        self.assertEqual((mirror/'archive/debian/20261215T204305Z/dists/trixie').stat().st_mode & 0o777,0o555)
        self.assertEqual((mirror/'archive-keyring.gpg').stat().st_mode & 0o777,0o444)
        self.assertEqual((mirror/'archive/debian/20261215T204305Z/pool/main/c/compiler/compiler_1.0-1_amd64.deb').stat().st_mode & 0o777,0o444)
        with self.assertRaises(FileExistsError):A['local_mirror'](spec,self.root/'verified',groups,actual,mirror)
        for path in ('/archive/debian/other/'+filename,'/archive/debian/20261215T204305Z/../escape.deb'):
            bad={**r,'archive_path':path}
            with self.assertRaises(ValueError):A['local_mirror'](spec,self.root/'verified',{'amd64':{'compiler':bad}},actual,self.root/('bad-'+str(len(path))))
        archive.write_bytes(b'changed')
        with self.assertRaises(ValueError):A['local_mirror'](spec,self.root/'verified',groups,actual,self.root/'corrupt')

    def test_download_command_never_installs(self):
        rows = self.plan['architectures']['amd64']['build']['packages']
        with patch.object(A['os'],'geteuid',return_value=65534),patch.object(A['subprocess'],'run',return_value=subprocess.CompletedProcess([],0,b'',b'')) as call:
            A['download'](self.configs['amd64'],self.root,rows)
            args = call.call_args.args[0]
            self.assertEqual(args[2],'download'); self.assertNotIn('install',args)
            self.assertIn('compiler=1.0-1',args); self.assertIn('common=1.0-1',args)
            self.assertEqual(call.call_args.kwargs['env']['APT_CONFIG'],str(self.configs['amd64']))
        with patch.object(A['os'],'geteuid',return_value=0):
            with self.assertRaises(ValueError): A['download'](self.configs['amd64'],self.root,rows)


if __name__ == '__main__':
    unittest.main()
