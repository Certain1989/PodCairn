#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic signed file-only APT replay and retention refusal controls."""
import datetime as dt
import email.utils
import gzip
import hashlib
import io
import json
from pathlib import Path
import runpy
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

HERE=Path(__file__).parent
U=runpy.run_path(str(HERE/'ubuntu-role-evidence.py'))
P=runpy.run_path(str(HERE/'outer-boundary-packages.py'))
G=P['prepare_archive'].__globals__


def identity(data):
    return {'sha256':hashlib.sha256(data).hexdigest(),'bytes':len(data)}


class Evidence(unittest.TestCase):
    def test_signed_index_and_partial_controls(self):
        data=b'Package: synthetic\nVersion: 1.0\n'
        key='main/binary-amd64/Packages'
        clear=(f'Origin: Ubuntu\nSuite: noble\nCodename: noble\nSHA256:\n {identity(data)["sha256"]} {len(data)} {key}\n').encode()
        self.assertEqual(U['signed_indexes'](clear,'noble','amd64',('main',),False),{key:identity(data)})
        for bad in (clear.replace(b'Ubuntu',b'Synthetic'),clear.replace(b'Suite: noble',b'Suite: noble-updates'),
                    clear+clear.split(b'SHA256:\n')[1],clear.replace(str(len(data)).encode(),b'99999999999')):
            with self.assertRaises(ValueError):U['signed_indexes'](bad,'noble','amd64',('main',),False)
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); path=root/'fixture.gz';path.write_bytes(gzip.compress(data));out=root/'result.gz'
            self.assertEqual(U['retain_index'](path,identity(data),out)['sha256'],identity(data)['sha256'])
            self.assertEqual(gzip.decompress(out.read_bytes()),data)
            with self.assertRaises(ValueError):U['retain_index'](path,identity(data+b'!'),root/'bad')
            self.assertFalse((root/'bad').exists())
            with self.assertRaises(ValueError):U['retain_index'](path,{'sha256':'0'*64,'bytes':len(data)},root/'bad')
            self.assertFalse((root/'bad').exists())

    def test_missing_index_keeps_exact_partial_receipt(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); release=root/'fixture_dists_noble_InRelease';release.write_bytes(b'synthetic')
            good=b'Package: synthetic\n'; keys=['main/binary-amd64/Packages','universe/binary-amd64/Packages']
            clear=('Origin: Ubuntu\nSuite: noble\nCodename: noble\nSHA256:\n'+
                   ''.join(f' {identity(good)["sha256"]} {len(good)} {key}\n' for key in keys)).encode()
            (root/'fixture_dists_noble_main_binary-amd64_Packages.gz').write_bytes(gzip.compress(good))
            result=U['retain_pocket'](release,clear,'noble','amd64',('main','universe'),False,root/'retained')
            self.assertEqual(result['indexes'][keys[1]]['status'],'retention-incomplete')
            self.assertEqual(result['indexes'][keys[0]]['sha256'],identity(good)['sha256'])
            self.assertEqual({p.name for p in (root/'retained').iterdir()},{'InRelease','main_binary-amd64_Packages.gz'})

    def test_exact_published_history_not_runner_image_age(self):
        now=dt.datetime(2026,12,17,12,tzinfo=dt.timezone.utc)
        package={'package':'synthetic','version':'1:1.0-2','architecture':'amd64',
                 'source':'synthetic-source','source_version':'1:1.0-2'}
        row={'archive_link':U['PUBLICATION_API'],'distro_arch_series_link':'https://api.launchpad.net/1.0/ubuntu/noble/amd64',
             'binary_package_name':'synthetic','binary_package_version':'1:1.0-2','source_package_name':'synthetic-source',
             'source_package_version':'1:1.0-2','architecture_specific':True,'pocket':'Updates','component_name':'main',
             'status':'Superseded','date_published':'2026-11-20T08:30:00+00:00','date_superseded':'2026-12-01T10:00:00+00:00',
             'date_removed':'2026-12-02T10:00:00+00:00'}
        def raw(rows, **more):return json.dumps({'entries':rows,'total_size':len(rows),**more})
        windows=U['publication_windows'](raw([row]),package,'amd64',now)
        self.assertEqual(windows,[{'pocket':'noble-updates','component':'main','first':'2026-11-20T08:30:01+00:00','last':'2026-12-01T09:59:59+00:00'}])
        plan=U['snapshot_plan']({'synthetic':windows})
        self.assertEqual(plan,[{'snapshot':'20261201T095959Z','packages':['synthetic'],'pockets':['noble-updates'],'components':['main']}])
        for field,bad in (('archive_link','https://example.invalid/'),('distro_arch_series_link','https://api.launchpad.net/1.0/ubuntu/noble/arm64'),
                          ('binary_package_version','1.0-2'),('source_package_version','1.0-3'),('architecture_specific',False),
                          ('date_published','2026-11-20T08:30:00')):
            with self.subTest(field=field),self.assertRaises(ValueError):U['publication_windows'](raw([{**row,field:bad}]),package,'amd64',now)
        for body in (raw([row],total_size=2),raw([row],next_collection_link='https://example.invalid/'),
                     '{"entries":[],"total_size":0,"entries":[]}'):
            with self.assertRaises(ValueError):U['publication_windows'](body,package,'amd64',now)
        self.assertEqual(U['publication_windows'](raw([{**row,'pocket':'Proposed'}]),package,'amd64',now),[])
        self.assertEqual(U['publication_windows'](raw([{**row,'date_published':'2026-12-18T00:00:00Z'}]),package,'amd64',now),[])
        self.assertEqual(U['publication_windows'](raw([{**row,'date_superseded':None,'date_removed':None}]),package,'amd64',now),[])
        query=U['publication_query'](package,'amd64')
        self.assertIn('version=1%3A1.0-2',query);self.assertIn('exact_match=true',query)
        def fetch(args,*a,**kw):
            self.assertEqual(args[-1],query)
            self.assertNotIn('--insecure',args)
            return raw([row])
        result=U['historical_plan']({'synthetic':{'status':'unavailable','installed':package}},['synthetic'],'amd64',Path('/'),{},fetch,now)
        self.assertEqual(result['plan'],plan)
        def failure(*args,**kw):raise P['ArchiveCommandError']('dns-unavailable')
        result=U['historical_plan']({'synthetic':{'status':'unavailable','installed':package}},['synthetic'],'amd64',Path('/'),{},failure,now)
        self.assertEqual(result['plan'],[]);self.assertEqual(result['publications']['synthetic']['reason'],'dns-unavailable')

    def test_bounded_snapshot_plan_and_validity(self):
        def window(a,b,pocket='noble-updates',component='main'):
            return {'first':a+'T00:00:00+00:00','last':b+'T00:00:00+00:00','pocket':pocket,'component':component}
        histories={'a':[window('2026-11-20','2026-11-30')], 'b':[window('2026-11-25','2026-12-01','noble-security')],
                   'c':[window('2026-12-03','2026-12-04')], 'd':[window('2026-12-05','2026-12-06','noble-updates','universe')]}
        plan=U['snapshot_plan'](histories)
        self.assertEqual(len(plan),2);self.assertEqual(plan[0]['packages'],['a','b']);self.assertEqual(plan[0]['pockets'],['noble-security','noble-updates'])
        self.assertEqual(plan[1]['packages'],['d']);self.assertEqual(plan[1]['components'],['main','universe'])
        now=dt.datetime(2026,12,17,12,tzinfo=dt.timezone.utc)
        release=b'Date: Sun, 29 Nov 2026 08:00:00 UTC\nValid-Until: Fri, 18 Dec 2026 12:00:00 UTC\n'
        self.assertEqual(U['historical_release'](release,'20261129T120000Z',now)['date'],'2026-11-29T08:00:00+00:00')
        with self.assertRaisesRegex(ValueError,'historical-release-expired'):
            U['historical_release'](release.replace(b'Fri, 18 Dec',b'Thu, 03 Dec'),'20261129T120000Z',now)
        with self.assertRaisesRegex(ValueError,'historical-release-date-mismatch'):
            U['historical_release'](release,'20261129T070000Z',now)
        with self.assertRaises(ValueError):U['historical_release'](b'Origin: Ubuntu\n','20261129T120000Z',now)
        for arch,base in (('amd64','https://snapshot.ubuntu.com/ubuntu/'),('arm64','https://snapshot.ports.ubuntu.com/ubuntu-ports/')):
            expected=base+'20261129T120000Z'
            raw=expected+'/dists/noble-updates/main/binary-'+arch+'/Packages\n'
            self.assertEqual(U['snapshot_index_origins'](raw,'20261129T120000Z',arch,['noble-updates']),expected)
            with self.assertRaises(ValueError):U['snapshot_index_origins'](raw.replace(expected,'https://archive.ubuntu.com/ubuntu'),'20261129T120000Z',arch,['noble-updates'])
            with self.assertRaises(ValueError):U['snapshot_index_origins'](raw.replace('20261129','20261128'),'20261129T120000Z',arch,['noble-updates'])
        self.assertEqual(P['archive_failure']('/usr/bin/apt-get',100,b'E: Release file is expired (synthetic private data)'), 'release-expired')
        self.assertEqual(P['archive_failure']('/usr/bin/curl',6,b'synthetic private data'), 'dns-unavailable')

    def test_source_metadata(self):
        text='Package: synthetic\nVersion: 1.0\nDirectory: pool/main/s/synthetic\nChecksums-Sha256:\n '+'a'*64+' 10 synthetic_1.0.dsc\n '+'b'*64+' 30 synthetic_1.0.tar.gz\n'
        self.assertEqual(U['source_files'](text,'synthetic','1.0')['files']['synthetic_1.0.dsc'],{'sha256':'a'*64,'bytes':10})
        for bad in (text.replace('pool/main/s/','pool/main/../'),text.replace('synthetic_1.0.dsc','../synthetic_1.0.dsc'),
                    text.replace('synthetic_1.0.dsc','synthetic_1.0.tar.xz'),text.replace(' 30 ',' 99999999999 '),
                    text+'\n'+text.replace('b'*64,'c'*64)):
            with self.assertRaises(ValueError):U['source_files'](bad,'synthetic','1.0')

    def test_actual_signed_apt_indexes_and_source_download_both_arches(self):
        # All files and the signing key are synthetic. Actual APT, gpgv and
        # apt-helper exercise the same file layout, hash and source transport.
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);home=root/'gnupg';home.mkdir(mode=0o700)
            gpg=['/usr/bin/gpg','--no-options','--batch','--homedir',str(home)]
            subprocess.run(gpg+['--pinentry-mode','loopback','--passphrase','','--quick-generate-key',
                                 'Synthetic fixture <fixture@example.invalid>','ed25519','sign','0'],
                           check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=30)
            try:
                key=next(x.split(':')[9] for x in subprocess.check_output(gpg+['--with-colons','--list-keys']).decode().splitlines() if x.startswith('fpr:'))
                ring=root/'keyring.gpg';ring.write_bytes(subprocess.check_output(gpg+['--export',key]));ring.chmod(0o644)
                repo=root/'repository';pool=repo/'pool/main/s/synthetic';pool.mkdir(parents=True)
                tarpath=pool/'synthetic_1.0.tar.gz'
                with tarfile.open(tarpath,'w:gz') as archive:
                    m=tarfile.TarInfo('synthetic-1.0/README');data=b'synthetic source\n';m.size=len(data);archive.addfile(m,io.BytesIO(data))
                def lines(files, algorithm):
                    return ''.join(f' {hashlib.new(algorithm,p.read_bytes()).hexdigest()} {p.stat().st_size} {p.name}\n' for p in files)
                dsc=pool/'synthetic_1.0.dsc';dsc.write_text('Format: 3.0 (native)\nSource: synthetic\nBinary: synthetic\nArchitecture: any\nVersion: 1.0\nMaintainer: Synthetic <fixture@example.invalid>\nFiles:\n'+lines([tarpath],'md5')+'Checksums-Sha256:\n'+lines([tarpath],'sha256'))
                sources=('Package: synthetic\nBinary: synthetic\nVersion: 1.0\nArchitecture: any\nMaintainer: Synthetic <fixture@example.invalid>\nDirectory: pool/main/s/synthetic\nFiles:\n'+lines([dsc,tarpath],'md5')+'Checksums-Sha256:\n'+lines([dsc,tarpath],'sha256')).encode()
                for suite in U['POCKETS']:
                    directory=repo/'dists'/suite;directory.mkdir(parents=True)
                    indexes={'main/source/Sources':sources}
                    for arch in ('amd64','arm64'):
                        # A real binary package is unnecessary to test APT's
                        # index and source transport; no package is installed.
                        indexes['main/binary-'+arch+'/Packages']=(f'Package: synthetic\nVersion: 1.0\nArchitecture: {arch}\nFilename: pool/main/s/synthetic/synthetic_1.0_{arch}.deb\nSize: 64\nSHA256: '+ 'a'*64 +'\nDescription: synthetic\n').encode()
                    hashes=[]
                    for name,raw in indexes.items():
                        p=directory/name;p.parent.mkdir(parents=True,exist_ok=True);p.write_bytes(raw)
                        compressed=p.with_suffix('.gz');compressed.write_bytes(gzip.compress(raw,mtime=0))
                        for target in (p,compressed):
                            hashes.append(f' {U["sha"](target)} {target.stat().st_size} {target.relative_to(directory)}\n')
                    now=dt.datetime.now(dt.timezone.utc)
                    release=directory/'Release';release.write_text(f'Origin: Ubuntu\nLabel: Ubuntu\nSuite: {suite}\nCodename: noble\nArchitectures: amd64 arm64\nComponents: main\nDate: {email.utils.format_datetime(now)}\nValid-Until: {email.utils.format_datetime(now+dt.timedelta(days=2))}\nSHA256:\n'+''.join(hashes))
                    subprocess.run(gpg+['--yes','--local-user',key,'--output',str(directory/'InRelease'),'--clearsign',str(release)],check=True,timeout=30)
                for arch,machine in (('amd64','x86_64'),('arm64','aarch64')):
                    with self.subTest(arch=arch):
                        work=root/arch;work.mkdir();retained=root/('retained-'+arch);evidence={}
                        with patch.dict(G,{'KEYRING':str(ring),'KEYS':{key},'ARCHES':{arch:(machine,repo.as_uri(),'synthetic')}}),patch.object(G['platform'],'machine',return_value=machine):
                            _,env=P['prepare_archive'](arch,work,evidence,sources=True,retain=retained)
                        self.assertEqual(set(evidence['releases']),set(U['POCKETS']))
                        self.assertIn('Acquire::Check-Valid-Until "true"',(work/'apt.conf').read_text())
                        for suite in U['POCKETS']:
                            row=evidence['releases'][suite]['retained']
                            self.assertEqual(set(row['indexes']),{'main/binary-'+arch+'/Packages','main/source/Sources'})
                            for name,actual in row['indexes'].items():
                                raw=gzip.decompress((retained/suite/(name.replace('/','_')+'.gz')).read_bytes())
                                self.assertEqual(identity(raw),{k:actual[k] for k in ('sha256','bytes')})
                        received=root/('source-'+arch)
                        source=U['retain_source']('synthetic','1.0',work,env,received,P['run'])
                        self.assertEqual(set(source['files']),{dsc.name,tarpath.name})
                        self.assertEqual((received/dsc.name).read_bytes(),dsc.read_bytes())
                        self.assertEqual((received/tarpath.name).read_bytes(),tarpath.read_bytes())
            finally:
                subprocess.run(['/usr/bin/gpgconf','--homedir',str(home),'--kill','gpg-agent'],check=False,timeout=10)


if __name__=='__main__':unittest.main(verbosity=2)
