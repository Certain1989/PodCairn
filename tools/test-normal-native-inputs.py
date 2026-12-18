#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic tests of actual-base transaction planning, without installation."""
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

if __name__=='__main__': unittest.main()
