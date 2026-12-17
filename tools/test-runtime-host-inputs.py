#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic package-source and archive member controls; no installation."""
import hashlib
import io
from pathlib import Path
import runpy
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

H = runpy.run_path(str(Path(__file__).with_name('runtime-host-inputs.py')))
P = H['P']
ARCH = 'amd64'
DATA = b'synthetic installed bytes'
FILE = {'size':len(DATA),'sha256':hashlib.sha256(DATA).hexdigest()}
PACKAGE = {'package':'synthetic:amd64','architecture':ARCH,'version':'1.0-1',
           'source':'synthetic-source','source_version':'1.0-2'}
ROW = {'status':'observed','path':'/usr/bin/synthetic',**FILE,'package':PACKAGE}


def report(row=ROW):
    return {'roles':{'runtime':{'synthetic':row}}, 'static_dependencies':{'libraries':{}},
            'provisioning_observations':{}}


class HostInputs(unittest.TestCase):
    def test_archive_command_output_bound(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.assertEqual(P['run'](['/usr/bin/printf', 'synthetic'], Path(tmp), {}), 'synthetic')
            with self.assertRaises(ValueError):
                P['run'](['/usr/bin/python3', '-c', 'print("x" * (8*1024*1024+1))'], Path(tmp), {})

    def test_report_is_bounded_and_unambiguous(self):
        self.assertEqual(H['decode_report'](b'{"synthetic":{}}'), {'synthetic':{}})
        for raw in (b'', b'[]', b'{"a":1,"a":2}', b'{"a":{"b":1,"b":2}}', b' '*((4*1024*1024)+1)):
            with self.assertRaises(ValueError): H['decode_report'](raw)

    def test_exact_installed_source_and_unowned(self):
        rows, unknown = H['observed_packages'](report(), ARCH)
        self.assertEqual(rows['synthetic']['installed'], {**PACKAGE,'package':'synthetic'})
        self.assertEqual(rows['synthetic']['files'], {'/usr/bin/synthetic':FILE})
        self.assertEqual(unknown,[])
        self.assertEqual(H['observed_packages'](report({**ROW,'package':None}),ARCH),({},['/usr/bin/synthetic']))
        for path in ('/private/synthetic','/usr/bin/../synthetic','/usr/bin//synthetic','/usr/lib/systemd/../../synthetic'):
            with self.assertRaises(ValueError): H['observed_packages'](report({**ROW,'path':path}),ARCH)
        with self.assertRaises(ValueError): H['observed_packages'](report({**ROW,'package':{**PACKAGE,'architecture':'arm64'}}),ARCH)
        self.assertEqual(H['source_identity']({'source':'synthetic-source (1.0-2)','version':'1.0-1'}),('synthetic-source','1.0-2'))
        for arch, triplet in H['R']['TRIPLETS'].items():
            path=f'/usr/lib/{triplet}/systemd/libsystemd-shared-255.so'
            self.assertEqual(H['fixed_path'](path,arch),path)
            other='arm64' if arch=='amd64' else 'amd64'
            with self.assertRaises(ValueError): H['fixed_path'](path,other)

    def test_kernel_metadata_does_not_bind_running_image(self):
        data=report(); name='linux-image-6.8.0-1-generic'
        data['host_kernel']={'packages':{name:{**PACKAGE,'package':name,'source':'linux'}},'image':{'status':'unavailable'}}
        rows,unknown=H['observed_packages'](data,ARCH)
        self.assertEqual(rows[name]['files'],{})
        self.assertEqual(unknown,[])
        self.assertEqual(H['fixed_path']('/boot/vmlinuz-6.8.0-1-generic',ARCH),'/boot/vmlinuz-6.8.0-1-generic')
        with self.assertRaises(ValueError):H['fixed_path']('/boot/vmlinuz-../../synthetic',ARCH)

    def test_historical_target_scope_and_failure_evidence(self):
        data=report();data['roles']['bootstrap']={'synthetic':ROW};data['roles']['runtime']={}
        data['roles']['runtime']['other']={**ROW,'path':'/usr/bin/other','package':{**PACKAGE,'package':'other:amd64'}}
        data['static_dependencies']={'programs':{'bootstrap/synthetic':{'needed':['libsynthetic.so']}},
            'libraries':{'libsynthetic.so':{'candidates':[{**ROW,'path':'/usr/lib/x86_64-linux-gnu/libsynthetic.so',
                'package':{**PACKAGE,'package':'synthetic-lib:amd64'},'elf':{'needed':[]}}]}}}
        rows,_=H['observed_packages'](data,ARCH)
        for row in rows.values():row['status']='unavailable'
        self.assertEqual(H['historical_role_packages'](data,rows),['synthetic','synthetic-lib'])
        self.assertIn('other',rows)
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);retained=root/'retained';retained.mkdir();evidence={}
            selection={'snapshot':'20261129T120000Z','packages':['synthetic'],'pockets':['noble-updates'],'components':['main']}
            def fail(*a,**kw):
                self.assertEqual(kw['snapshot'],selection['snapshot']);self.assertEqual(kw['pockets'],('noble-updates',))
                self.assertEqual(kw['components'],('main',));raise P['ArchiveCommandError']('release-expired')
            with patch.dict(H['U'],{'historical_plan':lambda *a,**kw:{'plan':[selection]}}),patch.dict(P,{'prepare_archive':fail}):
                H['collect_history'](data,rows,ARCH,root,{},retained,evidence)
            history=evidence['historical_archive'];self.assertEqual(history['status'],'unavailable')
            self.assertEqual(history['attempts'][0]['reason'],'release-expired')
            self.assertEqual(history['deferred_other_roles'],['other'])
            self.assertEqual(history['remaining_unavailable'],['other','synthetic','synthetic-lib'])
        data['parent_observations']={'inspection_process':{'files':[{**ROW,'path':'/usr/lib/python3.12/lib-dynload/_hashlib.so'}]}}
        rows,_=H['observed_packages'](data,ARCH)
        self.assertIn('/usr/lib/python3.12/lib-dynload/_hashlib.so',rows['synthetic']['files'])

    def test_file_members_are_byte_bound_not_extracted(self):
        for mode,expected in (('match','matches'),('different','different'),('missing','missing'),('symlink','missing'),('alias','matches')):
            stream=io.BytesIO()
            with tarfile.open(fileobj=stream,mode='w') as archive:
                escape=tarfile.TarInfo('../../synthetic');escape.size=3;archive.addfile(escape,io.BytesIO(b'bad'))
                if mode!='missing':
                    name='./bin/synthetic' if mode=='alias' else './usr/bin/synthetic'
                    item=tarfile.TarInfo(name);payload=DATA if mode!='different' else b'wrong'
                    if mode=='symlink':item.type=tarfile.SYMTYPE;item.linkname='/synthetic';payload=b''
                    item.size=len(payload);archive.addfile(item,io.BytesIO(payload))
            stream.seek(0)
            row=H['archive_file_matches'](stream,{'/usr/bin/synthetic':FILE})['/usr/bin/synthetic']
            self.assertEqual(row['status'],expected)
        stream=io.BytesIO()
        with tarfile.open(fileobj=stream,mode='w') as archive:
            for name in ('usr/bin/synthetic','bin/synthetic'):
                item=tarfile.TarInfo(name);item.size=len(DATA);archive.addfile(item,io.BytesIO(DATA))
        stream.seek(0)
        with self.assertRaises(ValueError):H['archive_file_matches'](stream,{'/usr/bin/synthetic':FILE})

    def test_shared_archive_component_is_explicit(self):
        uri='https://archive.ubuntu.com/ubuntu'
        raw=('Package: mmdebstrap\nVersion: 1.0-1\nArchitecture: all\nSource: mmdebstrap\n'
             'Filename: pool/universe/m/mmdebstrap/mmdebstrap.deb\nSize: 123\nSHA256: '+'a'*64+'\n')
        args=(raw,'mmdebstrap','1.0-1',ARCH)
        with self.assertRaises(ValueError):P['package_metadata'](*args,emulator_only=False)
        self.assertEqual(P['package_metadata'](*args,emulator_only=False,components=H['COMPONENTS'])['architecture'],'all')
        plan=f"'{uri}/pool/universe/m/mmdebstrap/mmdebstrap.deb' mmdebstrap_1.0-1_all.deb 123 SHA256:{'a'*64}\n"
        with self.assertRaises(ValueError):P['download_plan'](plan,ARCH,{'mmdebstrap':'1.0-1'},uri)
        self.assertEqual(P['download_plan'](plan,ARCH,{'mmdebstrap':'1.0-1'},uri,components=H['COMPONENTS'])['mmdebstrap']['size'],123)
        for components in (('universe',),('main','multiverse'),('main','../synthetic')):
            with self.assertRaises(ValueError):P['archive_components'](components)

    def test_complete_static_replay_and_partial_acquisition(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); staging=root/'staging';(staging/'DEBIAN').mkdir(parents=True)
            (staging/'DEBIAN/control').write_text('Package: synthetic\nVersion: 1.0-1\nArchitecture: amd64\nMaintainer: Test <test@example.invalid>\nDescription: synthetic\n')
            (staging/'usr/bin').mkdir(parents=True);(staging/'usr/bin/synthetic').write_bytes(DATA)
            archive=root/'synthetic.deb';subprocess.run(['/usr/bin/dpkg-deb','--build',str(staging),str(archive)],check=True,stdout=subprocess.DEVNULL)
            raw=f'Package: synthetic\nVersion: 1.0-1\nArchitecture: amd64\nSource: synthetic-source (1.0-2)\nFilename: pool/main/s/synthetic/synthetic.deb\nSize: {archive.stat().st_size}\nSHA256: {hashlib.sha256(archive.read_bytes()).hexdigest()}\n'
            uri='https://archive.ubuntu.com/ubuntu'
            bootplan=''.join(f"'{uri}/pool/main/{n[0]}/{n}/{n}.deb' {n}_1.0-1_all.deb 123 SHA256:{'a'*64}\n" for n in ('mmdebstrap','uidmap','apparmor'))
            def run(args,*a,**kw):
                if 'show' in args:return raw
                if '--print-uris' in args:return bootplan
                if '-f' in args:return 'synthetic\n'
                raise AssertionError(args)
            for mode in ('complete','installed-download-failure','wrong-source'):
                with self.subTest(mode=mode):
                    workspace=root/mode;workspace.mkdir();evidence={}
                    def acquire(selected,arch,work,env,**kw):
                        location=kw['location'];location.mkdir()
                        if 'synthetic' in selected:
                            if mode=='installed-download-failure':raise ValueError('synthetic failure')
                            (location/'synthetic.deb').write_bytes(archive.read_bytes())
                            return [P['package_metadata'](raw,'synthetic','1.0-1',ARCH,emulator_only=False)]
                        return [{'package':name,'version':version} for name,version in selected.items()]
                    observed=report() if mode!='wrong-source' else report({**ROW,'package':{**PACKAGE,'source_version':'1.0-3'}})
                    with patch.dict(P,{'prepare_archive':lambda *a,**kw:(uri,{}),'run':run,
                                         'exact_candidate':lambda *a:'1.0-1','authenticate_packages':acquire}):
                        H['collect'](observed,ARCH,workspace,evidence)
                    self.assertEqual(evidence['bootstrap']['status'],'authenticated-candidate-package-bytes')
                    self.assertEqual(evidence['loader_binding'],'unverified')
                    self.assertEqual(evidence['installed_coverage'],'complete-observed-ubuntu-files' if mode=='complete' else 'incomplete')
                    self.assertEqual(evidence['installed']['synthetic']['status'],{'complete':'authenticated-file-match','installed-download-failure':'signed-metadata','wrong-source':'unavailable'}[mode])


if __name__=='__main__':unittest.main()
