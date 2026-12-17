#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic signed file-only APT replay and retention refusal controls."""
import datetime as dt
import email.utils
import gzip
import hashlib
import io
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

    def test_snapshot_identity_and_source_metadata(self):
        now=dt.datetime(2026,12,17,12,tzinfo=dt.timezone.utc)
        self.assertEqual(U['snapshot_stamp']('20261213.212.1',now),'20261213T000000Z')
        for value in (None,'20261201.1.1','20261218.1.1','20261301.1.1','/synthetic','20261213.1.1\n'):
            self.assertIsNone(U['snapshot_stamp'](value,now))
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
