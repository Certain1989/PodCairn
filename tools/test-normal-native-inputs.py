#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic tests of actual-base transaction planning, without installation."""
import hashlib
import json
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch
import subprocess

N=runpy.run_path(str(Path(__file__).with_name('normal-native-inputs.py')))
P=N['P']; SPEC=json.loads(P['N']['LOCK'].read_text())

def status(name='base',version='1.0',architecture='amd64',state='install ok installed'):
    return f'Package: {name}\nStatus: {state}\nVersion: {version}\nArchitecture: {architecture}\n\n'

def stanza(name,version,architecture='amd64',sha='a'*64,source=None):
    return f'Package: {name}\nVersion: {version}\nArchitecture: {architecture}\n'+(f'Source: {source}\n' if source else '')+f'Filename: pool/main/f/{name}/{name}_{version}_{architecture}.deb\nSize: 100\nSHA256: {sha}\n\n'

class Plan(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory(); self.addCleanup(tmp.cleanup); self.root=Path(tmp.name)
        self.index=self.root/'Packages'; self.index.write_text(stanza('base','1.0')+stanza('compiler','2.0',sha='b'*64))
        self.before=N['base_inventory'](status().encode(),'amd64')
        self.compiler=P['bind_binaries']({(P['prefix_for'](SPEC,'debian'),'pool/main/f/compiler/compiler_2.0_amd64.deb'):100},SPEC,{'trixie':self.index},'amd64',[])

    def final(self,downloads=None,requested=('base','compiler')):
        return N['transaction_final'](self.before,self.compiler if downloads is None else downloads,requested,{'trixie':self.index},SPEC,'amd64')

    def test_base_is_not_a_download(self):
        self.assertEqual([x['name'] for x in self.final()],['base','compiler'])
        self.assertEqual([x['name'] for x in self.compiler],['compiler'])

    def test_unsigned_base_or_source_mismatch(self):
        self.index.write_text(stanza('compiler','2.0',sha='b'*64))
        with self.assertRaises(ValueError): self.final()
        self.index.write_text(stanza('base','1.0',source='other (1.0)')+stanza('compiler','2.0',sha='b'*64))
        with self.assertRaises(ValueError): self.final()

    def test_missing_root_conflicting_or_substituted_download(self):
        with self.assertRaises(ValueError): self.final(requested=('base','compiler','missing'))
        with self.assertRaises(ValueError): self.final(self.compiler*2)
        with self.assertRaises(ValueError): self.final([{**self.compiler[0],'sha256':'c'*64}])
        self.index.write_text(self.index.read_text()+stanza('base','1.0',sha='d'*64))
        with self.assertRaises(ValueError): self.final()

    def test_downgrade_and_architecture_change(self):
        for row in ({**self.before['base'],'version':'0.9'}, {**self.before['base'],'architecture':'all'}):
            with self.subTest(row=row),self.assertRaises(ValueError): self.final(self.compiler+[row])

    def test_base_status_errors(self):
        for raw in ('',status()*2,status(architecture='arm64'),status(state='deinstall ok config-files'),status(name='../../bad')):
            with self.subTest(raw=raw),self.assertRaises(ValueError): N['base_inventory'](raw.encode(),'amd64')

    def test_print_only_against_real_state_not_empty_state(self):
        config=self.root/'apt.conf'; config.touch()
        prefix=P['prefix_for'](SPEC,'debian')
        text=f"'https://snapshot.debian.org{prefix}pool/main/f/compiler/compiler_2.0_amd64.deb' compiler_2.0_amd64.deb 100 "
        with patch.object(N['subprocess'],'run',return_value=subprocess.CompletedProcess([],0,text.encode(),b'')) as run:
            rows=N['resolve'](config,['base','compiler'],SPEC,{'trixie':self.index},'amd64')
            self.assertEqual(rows,self.compiler)
            self.assertIn('--print-uris',run.call_args.args[0]); self.assertIn('--no-remove',run.call_args.args[0])
            self.assertNotIn('update',run.call_args.args[0]); self.assertEqual(run.call_args.kwargs['env']['APT_CONFIG'],str(config))

    def linked_plan(self):
        packages = [{'name': name, 'source': source, 'source_version': '1.0', 'architecture': 'amd64'}
                    for name, source in [('libc6-dev', 'glibc'), ('libgcc-14-dev', 'gcc-14')]]
        sources = []
        for package in packages:
            name = package['source']
            directory = 'pool/main/g/' + name
            sources.append({'name': name, 'version': '1.0', 'directories': [directory],
                            'archive_paths': [P['prefix_for'](SPEC, 'debian') + directory],
                            'files': {name + '.dsc': {'bytes': 3, 'sha256': hashlib.sha256(b'abc').hexdigest()}}})
        return {'architecture': 'amd64', 'packages': packages, 'sources': sources}

    def test_exact_static_source_acquisition(self):
        plan = self.linked_plan()
        target = self.root/'sources'
        requests = []
        def fetch(url, path, limit, *, ca):
            requests.append((url, limit, ca))
            path.write_bytes(b'abc')
            return b'abc'
        self.assertEqual(N['acquire_linked_sources'](plan, SPEC, target, fetch=fetch),
                         [('gcc-14', '1.0'), ('glibc', '1.0')])
        self.assertEqual({p.name for p in target.iterdir()}, {'gcc-14.dsc', 'glibc.dsc'})
        self.assertEqual([url.rsplit('/',1)[1] for url, _, _ in requests], ['gcc-14.dsc', 'glibc.dsc'])
        self.assertTrue(all(url.startswith(P['I']['SNAPSHOT']) and n == 3 for url, n, _ in requests))
        self.assertTrue(all('archive_paths' not in row for row in N['native_closure'](plan)['sources']))

    def test_static_source_rejects_mismatch_and_unexpected_path(self):
        plan = self.linked_plan()
        target = self.root/'sources'
        def corrupt(url, path, limit, *, ca):
            path.write_bytes(b'xyz')
            return b'xyz'
        with self.assertRaisesRegex(ValueError, 'signed identity'):
            N['acquire_linked_sources'](plan, SPEC, target, fetch=corrupt)
        self.assertFalse(target.exists())
        plan['sources'][0]['archive_paths'][0] = 'https://example.invalid/glibc'
        with self.assertRaisesRegex(ValueError, 'signed source location'):
            N['acquire_linked_sources'](plan, SPEC, target, fetch=corrupt)

if __name__=='__main__': unittest.main()
