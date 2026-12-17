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

    def test_platform_scope_never_exempts_shared_or_unknown_role_packages(self):
        def row(path,name):
            return {**ROW,'path':path,'package':{**PACKAGE,'package':name+':amd64'}}
        data=report();kernel='linux-image-6.8.0-1-generic'
        data['host_kernel']={'packages':{kernel:{**PACKAGE,'package':kernel}},'image':{'status':'unavailable'}}
        pid1=row('/usr/lib/systemd/systemd','systemd')
        data['roles']['isolation']={'systemd':pid1,'systemd-run':row('/usr/bin/systemd-run','systemd')}
        pid1lib=row('/usr/lib/x86_64-linux-gnu/libfixture.so','fixture-lib')
        data['parent_observations']={'pid1_process':{'files':[pid1,pid1lib]},'inspection_process':{'files':[]}}
        data['static_dependencies']={'libraries':{'libfixture.so':{'candidates':[pid1lib]}}}
        records,_=H['observed_packages'](data,ARCH)
        records['metadata-only']={'installed':{**PACKAGE,'package':'metadata-only'},'files':{}}
        scope=H['platform_partition'](data,records,ARCH)
        self.assertEqual(scope['platform_only'],[kernel]);self.assertEqual(scope['exact_role_scope'],['fixture-lib','metadata-only','synthetic','systemd'])
        data['runner_image']='20261201.1.1'
        data['hosted_platform']={'status':'observed-not-reviewed','provider':'github-actions','environment':'github-hosted',
            'runner_label':'ubuntu-24.04','architecture':ARCH,'operating_system':'ubuntu-24.04','image':data['runner_image']}
        result=H['managed_platform_observation'](data,records,ARCH)
        self.assertEqual(result['scope'],scope);self.assertEqual(result['admission'],'not-qualified')
        self.assertEqual(result['inner_containment'],'not-established')
        for key,value in [('architecture','arm64'),('runner_label','ubuntu-latest'),('environment','self-hosted'),('image','20261202.1.1')]:
            bad=dict(data,hosted_platform=dict(data['hosted_platform'],**{key:value}))
            result=H['managed_platform_observation'](bad,records,ARCH)
            self.assertEqual(result['status'],'unverified');self.assertEqual(result['scope']['platform_only'],[])
        # A kernel package with an observed direct tool/member cannot be
        # reclassified from the kernel package name alone.
        data['roles']['bootstrap']={'synthetic':row('/usr/bin/kernel-fixture',kernel)}
        records,_=H['observed_packages'](data,ARCH)
        self.assertNotIn(kernel,H['platform_partition'](data,records,ARCH)['platform_only'])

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
                self.assertEqual(kw['components'],('main',));a[2]['packages']=[]
                raise P['ArchiveCommandError']('release-expired')
            with patch.dict(H['U'],{'historical_plan':lambda *a,**kw:{'plan':[selection]}}),patch.dict(P,{'prepare_archive':fail}):
                H['collect_history'](data,rows,ARCH,root,{},retained,evidence)
            history=evidence['historical_archive'];self.assertEqual(history['status'],'unavailable')
            self.assertEqual(history['attempts'][0]['reason'],'release-expired')
            self.assertEqual(history['attempts'][0]['requested_packages'],['synthetic'])
            self.assertEqual(history['deferred_other_roles'],['other'])
            self.assertEqual(history['remaining_unavailable'],['other','synthetic','synthetic-lib'])
        data['parent_observations']={'inspection_process':{'files':[{**ROW,'path':'/usr/lib/python3.12/lib-dynload/_hashlib.so'}]}}
        rows,_=H['observed_packages'](data,ARCH)
        self.assertIn('/usr/lib/python3.12/lib-dynload/_hashlib.so',rows['synthetic']['files'])

    def test_historical_platform_only_is_observed_not_admitted(self):
        data=report(); kernel='linux-image-6.8.0-1-generic'
        data['host_kernel']={'packages':{kernel:{**PACKAGE,'package':kernel}},'image':{'status':'unavailable'}}
        records,_=H['observed_packages'](data,ARCH)
        for row in records.values(): row['status']='unavailable'
        evidence={'managed_platform':{'scope':{'platform_only':[kernel]}}}
        def plan(rows,names,*args):
            self.assertNotIn(kernel,names)
            return {'plan':[]}
        with tempfile.TemporaryDirectory() as tmp, patch.dict(H['U'],{'historical_plan':plan}):
            H['collect_history'](data,records,ARCH,Path(tmp),{},Path(tmp),evidence)
        self.assertEqual(evidence['historical_archive']['platform_only_observations'],[kernel])
        self.assertEqual(records[kernel]['status'],'unavailable')
        self.assertIn(kernel,evidence['historical_archive']['remaining_unavailable'])

    def test_current_kernel_metadata_is_not_running_identity(self):
        version='7.0.0-1020.21~24.04.2';name='linux-image-7.0.0-1020-azure'
        data={'host_kernel':{'release':name.removeprefix('linux-image-'),'packages':{name:{
            **PACKAGE,'package':name,'version':version,'source':'linux-signed-azure','source_version':version}}}}
        def raw(name,extra=''):
            return (f'Package: {name}\nVersion: {version}\nArchitecture: amd64\nSource: linux-signed-azure\n'
                    f'Filename: pool/main/l/linux-signed-azure/{name}.deb\nSize: 123\nSHA256: '+ 'a'*64+'\n'+extra)
        def run(args,*a,**kw):
            if args[-1].startswith('linux-image-azure='):
                return raw('linux-image-azure',f'Depends: {name} (= {version})\n')
            self.assertEqual(args[-1],name+'='+version);return raw(name)
        with patch.dict(P,{'exact_candidate':lambda *a:version,'run':run}):
            result=H['current_kernel_metadata'](data,ARCH,Path('/synthetic'),{})
            self.assertEqual(result['comparison'],'matches-current-signed-metadata')
            self.assertEqual(result['running_image_binding'],'unverified');self.assertEqual(result['security'],'unreviewed')
            data['host_kernel']['packages'][name]['version']='7.0.0-1020.21~24.04.1'
            self.assertEqual(H['current_kernel_metadata'](data,ARCH,Path('/synthetic'),{})['comparison'],'differs-from-current-signed-metadata')
        with patch.dict(P,{'exact_candidate':lambda *a:version,'run':lambda *a,**kw:raw('linux-image-azure','Depends: linux-image-7.0.0-1020-aws\n')}):
            self.assertEqual(H['current_kernel_metadata'](data,ARCH,Path('/synthetic'),{})['status'],'unavailable')
        data['host_kernel']['release']='synthetic-unknown'
        self.assertEqual(H['current_kernel_metadata'](data,ARCH,Path('/synthetic'),{})['status'],'unavailable')

    def test_current_replacement_scope_reuses_exact_bootstrap_bytes(self):
        def metadata(name):
            return {'package':name,'version':'2.0-1','architecture':ARCH,'source':name,
                'filename':f'pool/main/s/{name}/{name}.deb','size':123,'sha256':'a'*64}
        def raw(name):
            row=metadata(name)
            return ''.join(f'{k.capitalize()}: {v}\n' for k,v in row.items()).replace('Sha256:', 'SHA256:')
        records={n:{'status':'unavailable','installed':{**PACKAGE,'package':n},'files':{}}
                 for n in ('sudo','dpkg','linux-image-fixture','other')}
        evidence={'managed_platform':{'scope':{'platform_only':['linux-image-fixture']}},
                  'bootstrap':{'packages':[metadata('dpkg')]}}
        def acquire(selected,*args,**kw):
            self.assertEqual(selected,{'sudo':'2.0-1'});return [metadata('sudo')]
        # Patch the global function used by the acquisition, not its result.
        with tempfile.TemporaryDirectory() as tmp, patch.dict(H['current_role_replacements'].__globals__,{
                'historical_role_packages':lambda *a:['sudo','dpkg','linux-image-fixture']}), patch.dict(P,{
                'exact_candidate':lambda *a:'2.0-1','run':lambda args,*a,**kw:raw(args[-1].split('=')[0]),
                'authenticate_packages':acquire}),patch.dict(H['U'],{'retain_source':lambda *a,**kw:{'status':'authenticated-source-bytes'}}):
            H['current_role_replacements']({},records,ARCH,Path(tmp),{},evidence,Path(tmp))
        result=evidence['current_role_replacements']
        self.assertEqual(set(result['packages']),{'sudo','dpkg'})
        self.assertTrue(all(x['status']=='authenticated-candidate-not-installed' for x in result['packages'].values()))
        self.assertEqual(result['installation'],'not-run')
        self.assertEqual(set(result['source_archives']),{'sudo=2.0-1','dpkg=2.0-1'})
        self.assertTrue(all(x['status']=='unavailable' for x in records.values()))

    def test_platform_metadata_does_not_download_or_admit(self):
        rows,_=H['observed_packages'](report(),ARCH)
        rows['synthetic']['status']='unavailable'
        raw=('Package: synthetic\nVersion: 1.0-1\nArchitecture: amd64\nSource: synthetic-source (1.0-2)\n'
             'Filename: pool/main/s/synthetic/synthetic.deb\nSize: 123\nSHA256: '+ 'a'*64+'\n')
        def unexpected(*a,**kw):
            self.fail('platform-only metadata must not download archive bytes')
        with patch.dict(P,{'run':lambda *a,**kw:raw,'authenticate_packages':unexpected}):
            H['match_installed'](rows,ARCH,Path('/synthetic'),{},{},metadata_only=['synthetic'])
        self.assertEqual(rows['synthetic']['status'],'signed-metadata')
        self.assertNotIn('file_matches',rows['synthetic'])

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
