#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic parser controls for read-only native role observations."""
import json
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch

R = runpy.run_path(str(Path(__file__).with_name('runtime-role-inventory.py')))
G = R['collect'].__globals__


class RoleInventory(unittest.TestCase):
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
