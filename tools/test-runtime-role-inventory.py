#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic parser controls for read-only native role observations."""
import hashlib
import json
from pathlib import Path
import runpy
import struct
import tempfile
import unittest
from unittest.mock import patch

R = runpy.run_path(str(Path(__file__).with_name('runtime-role-inventory.py')))
G = R['collect'].__globals__


class RoleInventory(unittest.TestCase):
    def test_managed_platform_observations_are_not_provider_attestation(self):
        os_release={'ID':'ubuntu','VERSION_ID':'24.04','VERSION_CODENAME':'noble'}
        for arch,machine in R['HOSTED_ARCHES'].items():
            env={'RUNNER_ENVIRONMENT':'github-hosted','GITHUB_ACTIONS':'true','RUNNER_OS':'Linux',
                 'RUNNER_ARCH':machine,'ImageVersion':'20261201.1.1','PRIVATE':'synthetic'}
            row=R['hosted_platform'](arch,env,os_release)
            self.assertEqual(row['status'],'observed-not-reviewed')
            self.assertEqual(row['provider_identity'],'unverified')
            self.assertEqual(row['support'],'unreviewed')
            self.assertNotIn('synthetic',str(row))
            for k,v in [('RUNNER_ENVIRONMENT','self-hosted'),('GITHUB_ACTIONS','false'),
                        ('RUNNER_OS','Windows'),('RUNNER_ARCH','unknown'),('ImageVersion','arbitrary synthetic')]:
                row=R['hosted_platform'](arch,dict(env,**{k:v}),os_release)
                self.assertEqual(row['status'],'unverified');self.assertNotIn('synthetic',str(row))
            for k,v in [('ID','debian'),('VERSION_ID','26.04'),('VERSION_CODENAME','unknown')]:
                self.assertEqual(R['hosted_platform'](arch,env,dict(os_release,**{k:v}))['status'],'unverified')

    def test_stock_profile_state_and_fixed_search_path(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile=Path(tmp)/'profiles'
            for raw,expected in ((b'mmdebstrap (enforce)\nprivate-synthetic (complain)\n','enforce'),
                                 (b'/usr/bin/mmdebstrap (complain)\n','complain'),
                                 (b'private-synthetic (enforce)\n','not-listed'),
                                 (b'mmdebstrap (enforce)\n/usr/bin/mmdebstrap (complain)\n','unverified')):
                profile.write_bytes(raw); self.assertEqual(R['loaded_profile'](profile),expected)
            self.assertEqual(R['loaded_profile'](profile.with_name('absent')),'unverified')
        for path,status in (('/usr/lib/x86_64-linux-gnu/systemd','systemd-private-directory'),
                            ('/usr/lib/systemd:/synthetic','unresolved'),('$ORIGIN','unresolved')):
            self.assertEqual(R['search_path']('(RUNPATH) Library runpath: ['+path+']','amd64'),status)

    def test_fixed_mapped_file_and_kernel_notes_observations(self):
        data=(b'1000-2000 r-xp 00000000 08:02 42 /usr/bin/python3.12\n'
              b'2000-3000 r--p 00000000 08:02 42 /usr/bin/python3.12\n'
              b'3000-4000 r-xp 00000000 08:02 43 /usr/lib/python3.12/lib-dynload/_hashlib.so\n'
              b'4000-5000 rw-p 00000000 00:00 0 [heap]\n'
              b'5000-6000 r-xp 00000000 08:02 44 /synthetic/private\n')
        records,unknown=R['mapped_file_records'](data,'amd64')
        self.assertEqual(records,{Path('/usr/bin/python3.12'):((8,2),42),
            Path('/usr/lib/python3.12/lib-dynload/_hashlib.so'):((8,2),43)})
        self.assertEqual(unknown,1);self.assertNotIn('private',str(records))
        with self.assertRaises(ValueError):R['mapped_file_records'](data+data.splitlines()[0].replace(b'42',b'99')+b'\n','amd64')
        with self.assertRaises(ValueError):R['mapped_file_records'](b'bad row','amd64')
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'notes';buildid=b'\x11'*20
            note=struct.pack('<III',4,len(buildid),3)+b'GNU\0'+buildid
            path.write_bytes(note)
            self.assertEqual(R['kernel_notes'](path),{'status':'observed','build_id':buildid.hex(),
                'notes_sha256':hashlib.sha256(note).hexdigest()})
            for raw in (note[:-1],note+note,b'',struct.pack('<III',999999,20,3)+note):
                path.write_bytes(raw);self.assertEqual(R['kernel_notes'](path),{'status':'unverified'})
        for path,status in (('/usr/libexec/sudo','sudo-private-directory'),('/usr/libexec/sudo:/synthetic','unresolved')):
            self.assertEqual(R['search_path']('(RUNPATH) Library runpath: ['+path+']','amd64'),status)

    def test_subordinate_local_collision_without_identity_disclosure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);alloc=root/'alloc';db=root/'identities'
            alloc.write_text('fixture:100000:65536\nother:200000:65536\n')
            db.write_text('fixture:x:1000:1000:synthetic:/synthetic:/bin/false\nother:x:2000:2000:synthetic:/synthetic:/bin/false\n')
            clean=R['subordinate_collisions'](alloc,db,'fixture',1000)
            self.assertEqual(clean,{'status':'observed-local-files-only','overlaps_other_allocations':False,'overlaps_local_ids':False})
            alloc.write_text('fixture:100000:65536\nother:150000:65536\n')
            db.write_text('other:x:100001:1000:synthetic:/synthetic:/bin/false\n')
            overlap=R['subordinate_collisions'](alloc,db,'fixture',1000)
            self.assertEqual(overlap,{'status':'observed-local-files-only','overlaps_other_allocations':True,'overlaps_local_ids':True})
            self.assertNotIn('100001',str(overlap));self.assertNotIn('fixture',str(overlap))
            alloc.write_text('fixture:0:65536\n');self.assertEqual(R['subordinate_collisions'](alloc,db,'fixture',1000),{'status':'unverified'})

    def test_exact_package_source(self):
        with patch.dict(G, {'command': lambda args: ('containerd.io: /usr/bin/runc\n' if '-S' in args else
                'ii \tcontainerd.io\t1.2.3-1\tamd64\tcontainerd.io\t1.2.3-1')}):
            self.assertEqual(R['owner'](Path('/usr/bin/runc')), {'package':'containerd.io','version':'1.2.3-1',
                             'architecture':'amd64','source':'containerd.io','source_version':'1.2.3-1'})
        with patch.dict(G, {'command': lambda args: 'a: /usr/bin/runc\nb: /usr/bin/runc\n'}):
            self.assertIsNone(R['owner'](Path('/usr/bin/runc')))

    def test_go_metadata_and_unresolved_replacement(self):
        info = {'GoVersion':'go1.27.5', 'Settings':[{'Key':'GOARCH','Value':'arm64'},{'Key':'GOOS','Value':'linux'},
                {'Key':'unrelated','Value':'synthetic hidden build data'}],
                'Main':{'Path':'example.invalid/runtime','Version':'v1.2.3'},
                'Deps':[{'Path':'example.invalid/library','Version':'v2.0.0','Replace':{'Path':'/local/synthetic'}}]}
        parsed = R['go_metadata'](json.dumps(info), 'arm64')
        self.assertEqual(parsed['modules'][0]['replacement'],'unresolved')
        self.assertNotIn('/local/synthetic', json.dumps(parsed))
        self.assertNotIn('hidden build data', json.dumps(parsed))
        with self.assertRaises(ValueError):
            R['go_metadata'](json.dumps(info), 'amd64')
        info['Deps'].append(info['Deps'][0])
        with self.assertRaises(ValueError):
            R['go_metadata'](json.dumps(info), 'arm64')

    def test_omitted_empty_go_setting_is_not_missing_target(self):
        info = {'GoVersion':'go1.27.5', 'Settings':[{'Key':'GOARCH','Value':'amd64'},
                {'Key':'GOOS','Value':'linux'}, {'Key':'CGO_CFLAGS'}],
                'Main':{'Path':'example.invalid/runtime','Version':'v1.2.3'}}
        self.assertEqual(R['go_metadata'](json.dumps(info), 'amd64'),
                         {'go_version':'go1.27.5','modules':[{'module':'example.invalid/runtime','version':'v1.2.3'}]})
        for invalid in ({'Key':'CGO_CFLAGS'}, {'Key':'GOARCH'}, {'Key':'new','Value':None}, {'Value':'synthetic'},
                        {'Key':'new','Value':'ok','Extra':False}):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                R['go_metadata'](json.dumps({**info,'Settings':info['Settings']+[invalid]}), 'amd64')
        with self.assertRaises(ValueError):
            R['go_metadata'](json.dumps({**info,'Settings':[{'Key':'GOARCH'},{'Key':'GOOS','Value':'linux'}]}), 'amd64')

    def test_go_metadata_failure_identity_without_raw_fields(self):
        info = {'GoVersion':'go1.27.5', 'Settings':[{'Key':'GOARCH','Value':'amd64'},
                {'Key':'GOOS','Value':'linux'}, {'Key':'CGO_CFLAGS','Value':'/private/synthetic'}],
                'Main':{'Path':'example.invalid/runtime','Version':'v1.2.3'}}
        for value, reason in (({**info, 'Main':{}}, 'missing-main-module'),
                              ({**info, 'Deps':None}, 'invalid-dependency-inventory'),
                              ({**info, 'Deps':[None]}, 'invalid-module-row'),
                              ({**info, 'Main':{'Path':'/private/synthetic','Version':'v1.0.0'}}, 'invalid-module-path'),
                              ({**info, 'Main':{'Path':'example.invalid/runtime'}}, 'invalid-module-version')):
            with self.subTest(reason=reason):
                raw = json.dumps(value).encode()
                parsed, evidence = R['observe_go_metadata'](raw, 'amd64')
                self.assertIsNone(parsed)
                self.assertEqual(evidence, {'sha256':hashlib.sha256(raw).hexdigest(),'bytes':len(raw),'reason':reason})
                self.assertNotIn('/private/synthetic',json.dumps(evidence))
        raw = json.dumps(info).encode()
        parsed, evidence = R['observe_go_metadata'](raw, 'amd64')
        self.assertEqual(parsed, R['go_metadata'](raw, 'amd64'))
        self.assertEqual(evidence, {'sha256':hashlib.sha256(raw).hexdigest(),'bytes':len(raw)})
        for raw,reason in ((b'not-json','invalid-json'), (b'{"Main":{},"Main":{}}','duplicate-json-key'),
                           (b'[]','invalid-json-object'), (b'\xff','invalid-json'),
                           (b'{"synthetic":'+b'1'*10000+b'}','invalid-json')):
            with self.subTest(reason=reason):
                parsed,evidence = R['observe_go_metadata'](raw,'amd64')
                self.assertIsNone(parsed); self.assertEqual(evidence['reason'],reason)
        for raw in (b'',b' '*((2*1024*1024)+1)):
            with self.assertRaises(ValueError):
                R['observe_go_metadata'](raw,'amd64')

    def test_library_observation_does_not_claim_linkage(self):
        target = Path('/usr/lib/x86_64-linux-gnu/libseccomp.so.2.5.5')
        observed = {'sha256':'a'*64,'size':42}
        with patch.object(Path,'resolve',return_value=target), patch.dict(G, {'hash_regular':lambda p:observed,
                'owner':lambda p:{'package':'libseccomp2'}}):
            self.assertEqual(R['seccomp_library']('amd64'), {'status':'observed',**observed,
                             'package':{'package':'libseccomp2'},'loader_binding':'unverified'})
        with patch.object(Path,'resolve',return_value=Path('/arbitrary/libseccomp.so.2')):
            with self.assertRaises(ValueError):
                R['seccomp_library']('amd64')
        with patch.object(Path,'resolve',side_effect=FileNotFoundError):
            self.assertEqual(R['seccomp_library']('amd64'), {'status':'absent'})

    def test_elf_summary(self):
        self.assertEqual(R['elf_metadata']('Requesting program interpreter: /lib/loader\n (NEEDED) Shared library: [libc.so.6]\n (RUNPATH) Library runpath: [/synthetic]'),
                         {'needed':['libc.so.6'],'has_interpreter':True,'has_search_path':True})
        with self.assertRaises(ValueError):
            R['elf_metadata']('(NEEDED) Shared library: [/arbitrary/path]')

    def test_static_dependency_graph_preserves_missing_and_competing_candidates(self):
        def row(needed, interpreter=None, search=False, package=True):
            return {'sha256':'a'*64, 'package':{'package':'synthetic'} if package else None,
                    'elf':{'needed':needed,'has_interpreter':interpreter is not None,'has_search_path':search},
                    'interpreter':interpreter}
        arch = 'amd64'; loader = R['INTERPRETERS'][arch]
        entries = {'liba.so.1':[row(['libb.so.2'])], 'libb.so.2':[row(['liba.so.1'])],
                   Path(loader).name:[row([])]}
        program = {'synthetic':row(['liba.so.1'], loader)}
        for mode in ('complete','missing','ambiguous','unknown-package','search-path','wrong-interpreter','no-elf','empty'):
            with self.subTest(mode=mode):
                values = dict(entries); roots = dict(program)
                if mode == 'missing': values['libb.so.2'] = []
                if mode == 'ambiguous': values['libb.so.2'] = [row([]),row([])]
                if mode == 'unknown-package': values['libb.so.2'] = [row([],package=False)]
                if mode == 'search-path': roots['synthetic'] = row(['liba.so.1'],loader,True)
                if mode == 'wrong-interpreter': roots['synthetic'] = row(['liba.so.1'],'unexpected')
                if mode == 'no-elf': roots['synthetic'] = {'sha256':'a'*64}
                if mode == 'empty': roots = {}
                with patch.dict(G,{'library_candidates':lambda name,arch:values[name]}):
                    result = R['static_dependencies'](roots,arch)
                self.assertEqual(result['status'],'default-directory-observations-complete' if mode=='complete' else 'incomplete')
                self.assertEqual(result['loader_binding'],'unverified')
                self.assertEqual(result['package_authentication'],'unverified')
                if mode == 'complete':
                    self.assertEqual(set(result['libraries']),set(entries))
        with patch.dict(G, {'library_candidates':lambda name,arch:[row([])]}):
            result = R['static_dependencies']({'synthetic':row(['libsystemd-shared-255.so'])},arch)
        self.assertEqual(result['status'],'incomplete')
        self.assertEqual(len(result['libraries']['libsystemd-shared-255.so']['candidates']),1)
        with patch.dict(G,{'library_candidates':lambda name,arch:[row(['lib'+str(int(name[3:-3])+1)+'.so'])],
                           'MAX_LIBRARIES':4}):
            result = R['static_dependencies']({'synthetic':row(['lib0.so'])},arch)
        self.assertEqual(result['status'],'incomplete');self.assertTrue(result['limit_reached'])
        self.assertEqual(len(result['libraries']),4)

    def test_interpreter_and_library_boundaries(self):
        for arch,expected in R['INTERPRETERS'].items():
            self.assertEqual(R['elf_interpreter'](' [Requesting program interpreter: '+expected+']',arch),expected)
            self.assertEqual(R['elf_interpreter']('[Requesting program interpreter: /private/synthetic]',arch),'unexpected')
            self.assertIsNone(R['elf_interpreter']('no interpreter',arch))
            self.assertEqual(R['elf_interpreter']('Requesting program interpreter: '+expected+'\nRequesting program interpreter: '+expected,arch),'unexpected')
        for name in ('..','/arbitrary/libc.so','foo/bar'):
            with self.assertRaises(ValueError): R['library_candidates'](name,'amd64')
        # A symlink outside the fixed distro directories must be rejected
        # before any readelf or digest call. No private target is exported.
        with patch.dict(G,{'library_directories':lambda arch:(Path('/usr/lib/x86_64-linux-gnu'),)}), patch.object(Path,'resolve',side_effect=lambda strict=True:Path('/private/synthetic')):
            with self.assertRaises(ValueError): R['library_candidates']('libc.so.6','amd64')

    def test_subordinate_ranges_no_offsets_or_names(self):
        with tempfile.TemporaryDirectory() as tmp:
            f=Path(tmp)/'subuid'
            for raw,expected in [('synthetic:100000:65536\nother:200000:65536\n123:300000:42\n',{'status':'observed','ranges':2,'ids':65578,'largest_range':65536}),
                                 ('other:100000:65536\n',{'status':'observed','ranges':0,'ids':0,'largest_range':0}),
                                 ('synthetic:100000:65536\n123:100001:42\n',{'status':'unresolved'}),
                                 ('synthetic:bad:10\n',{'status':'unresolved'}),
                                 ('synthetic:4294967294:4\n',{'status':'unresolved'})]:
                f.write_text(raw);self.assertEqual(R['subordinate_ranges'](f,'synthetic',123),expected)
            self.assertEqual(R['subordinate_ranges'](f.with_name('absent'),'synthetic',123),{'status':'unavailable'})

    def test_source_correlation_is_bounded_and_not_provenance(self):
        info={'Path':'example.invalid/synthetic/cli','GoVersion':'go1.27.5',
              'Main':{'Path':'example.invalid/synthetic','Version':'v1.0.0'},
              'Deps':[{'Path':'example.invalid/dependency','Version':'v2.0.0','Replace':{'Path':'/private/synthetic'}},None],
              'Settings':[{'Key':'vcs.revision','Value':'a'*40},{'Key':'vcs.modified','Value':'false'},
                          {'Key':'CGO_ENABLED','Value':'1'},{'Key':'CGO_CFLAGS','Value':'/private/synthetic'}]}
        actual=R['go_source_observations'](json.dumps(info).encode())
        self.assertEqual((actual['module_rows'],actual['valid_module_rows']),(3,1))
        self.assertEqual(actual['vcs.revision'],'a'*40);self.assertEqual(actual['vcs.modified'],'false')
        self.assertEqual(actual['main'],{'module':'example.invalid/synthetic','version':'v1.0.0'})
        self.assertNotIn('/private/synthetic',json.dumps(actual));self.assertNotIn('CGO_CFLAGS',actual)
        for raw in (b'{"Path":"example.invalid/a","Path":"example.invalid/b"}',b'[]',b'not-json'):
            self.assertEqual(R['go_source_observations'](raw)['status'],'unverified')

    def test_role_capture_bound(self):
        self.assertEqual(R['command'](['/usr/bin/printf','%s','synthetic'],limit=64),'synthetic')
        with self.assertRaises(ValueError): R['command'](['/usr/bin/printf','%s','x'*128],limit=64)

    def test_hash_rejects_link(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)/'binary'; path.write_bytes(b'synthetic')
            self.assertEqual(R['hash_regular'](path)['size'],9)
            link = Path(tmp)/'link'; link.symlink_to(path)
            with self.assertRaises(OSError):
                R['hash_regular'](link)

    def test_service_identity_does_not_expose_process_data(self):
        with patch.dict(G, {'command':lambda args:'0\n'}):
            self.assertEqual(R['service_identity']('docker.service','dockerd'), 'not-running')
        with patch.dict(G, {'command':lambda args:'unexpected'}):
            self.assertEqual(R['service_identity']('docker.service','dockerd'), 'unverified')

    def test_collect_never_confers_admission(self):
        def observe(name, arch, go):
            if name == 'runc': raise ValueError('synthetic')
            return {'status':'absent'}
        arch = 'amd64'
        with patch.dict(G, {'observe':observe, 'package_record':lambda name: None, 'service_identity':lambda service,binary: 'unverified', 'seccomp_library':lambda arch: {'status':'absent'}}), patch.object(G['platform'],'machine',return_value='x86_64'):
            data = R['collect'](arch,'1'*40,'2'*40,'3','1',None)
        self.assertEqual(data['admission'],'not-qualified')
        self.assertEqual(data['candidate_execution'],'not-run')
        self.assertEqual(data['closure'],'unverified')
        self.assertEqual(data['roles']['runtime']['runc'],{'status':'unresolved','error':'ValueError'})


if __name__ == '__main__':
    unittest.main(verbosity=2)
