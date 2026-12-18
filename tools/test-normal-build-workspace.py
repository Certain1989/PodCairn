#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic tests of the trusted workspace interface; no daemon is needed."""
import copy
import base64
import gzip
import io
import json
from pathlib import Path
import runpy
import tarfile
import tempfile
import unittest
from unittest.mock import patch

W = runpy.run_path(str(Path(__file__).with_name('normal-build-workspace.py')))
D = W['digest']; C = W['canonical']; MIB = W['MIB']
TAG = 'podcairn-workspace:' + 'a' * 24
NAME = 'podcairn-workspace-' + 'b' * 24
IMAGE = 'sha256:' + '1' * 64


def fixture(path, arch='amd64', *, config=None, bad_diff=False):
    path.mkdir()
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode='w') as t:
        h = tarfile.TarInfo('synthetic'); h.size = 3; t.addfile(h, io.BytesIO(b'abc'))
    raw = stream.getvalue(); layer = gzip.compress(raw, mtime=0)
    config = config or {'architecture': arch, 'os': 'linux', 'config': {'Env': ['PATH=/usr/bin:/bin'], 'Cmd': ['bash']},
                        'rootfs': {'type': 'layers', 'diff_ids': [D(raw) if not bad_diff else IMAGE]}}
    c = C(config)
    manifest = C({'schemaVersion': 2, 'mediaType': 'application/vnd.oci.image.manifest.v1+json',
                  'config': {'mediaType': 'application/vnd.oci.image.config.v1+json', 'digest': D(c), 'size': len(c)},
                  'layers': [{'mediaType': 'application/vnd.oci.image.layer.v1.tar+gzip', 'digest': D(layer), 'size': len(layer)}]})
    (path/'manifest.json').write_bytes(manifest); (path/'version').write_bytes(b'Directory Transport Version: 1.1\n')
    (path/D(c)[7:]).write_bytes(c); (path/D(layer)[7:]).write_bytes(layer)
    return D(manifest), c, raw, D(layer)


def inspect_fixture(source):
    return {'Image': IMAGE, 'Config': {'User': '65534:65534', 'Entrypoint': ['/bin/bash'], 'Cmd': ['-ec', W['PROBE']],
            'WorkingDir': '/work', 'Env': ['PATH=/usr/bin:/bin', 'HOME=/work', 'LC_ALL=C']},
            'HostConfig': {'NetworkMode': 'none', 'IpcMode': 'private', 'ReadonlyRootfs': True, 'Privileged': False,
            'CapDrop': ['ALL'], 'CapAdd': None, 'SecurityOpt': ['no-new-privileges'], 'PidsLimit': 32,
            'Memory': 256*MIB, 'MemorySwap': 256*MIB, 'NanoCpus': 1000000000, 'ShmSize': 16*MIB,
            'LogConfig': {'Type': 'none'}, 'Tmpfs': copy.deepcopy(W['TMPFS']), 'Ulimits': [
                {'Name': n, 'Soft': v, 'Hard': v} for n,v in [('fsize', MIB), ('core', 0), ('nofile', 64)]]},
            'Mounts': [{'Type': 'bind', 'Source': str(source), 'Destination': '/input', 'RW': False}]}


class Workspace(unittest.TestCase):
    def test_exact_base_wrapper_both_architectures(self):
        for arch in W['ARCHES']:
            with self.subTest(arch=arch), tempfile.TemporaryDirectory() as temp:
                root = Path(temp); expected, c, raw, _ = fixture(root/'input', arch)
                report = W['base_load_archive'](root/'input', expected, arch, TAG, root/'load.tar')
                self.assertEqual(report, {'manifest': expected, 'config': D(c), 'diff_ids': [D(raw)], 'expanded_bytes': len(raw)})
                with tarfile.open(root/'load.tar') as tar:
                    self.assertEqual(set(tar.getnames()), {'manifest.json', D(c)[7:]+'.json', 'layer-0.tar'})
                    self.assertEqual(tar.extractfile('layer-0.tar').read(), raw)
                    self.assertEqual(tar.extractfile(D(c)[7:]+'.json').read(), c)
                    self.assertEqual(json.load(tar.extractfile('manifest.json'))[0]['RepoTags'], [TAG])

    def test_substituted_or_invalid_base_refused(self):
        for mutation in ('manifest', 'layer', 'extra', 'missing', 'symlink', 'wrong-arch', 'diffid', 'bad-tag'):
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as temp:
                root = Path(temp); path = root/'input'
                expected, c, _, layer = fixture(path, bad_diff=mutation=='diffid')
                if mutation == 'manifest': (path/'manifest.json').write_bytes(b'{}')
                if mutation == 'layer': (path/layer[7:]).write_bytes(b'bad')
                if mutation == 'extra': (path/'unexpected').touch()
                if mutation == 'missing': (path/layer[7:]).unlink()
                if mutation == 'symlink':
                    (path/layer[7:]).rename(root/'original'); (path/layer[7:]).symlink_to(root/'original')
                with self.assertRaises((ValueError, OSError)):
                    W['base_load_archive'](path, expected, 'arm64' if mutation=='wrong-arch' else 'amd64',
                                           'other:tag' if mutation=='bad-tag' else TAG, root/'load.tar')
                self.assertFalse((root/'load.tar').exists())

    def test_unexpected_base_config(self):
        for field,value in [('Volumes', {'/x':{}}), ('OnBuild',['RUN true']), ('Healthcheck', {'Test':['CMD','true']}),
                            ('Entrypoint',['/bin/true']), ('User','1'), ('Env',['TOKEN=synthetic'])]:
            with self.subTest(field=field):
                config={'architecture':'amd64','os':'linux','rootfs':{'type':'layers','diff_ids':[IMAGE]},'config':{field:value}}
                with self.assertRaises(ValueError): W['base_config'](C(config),'amd64',1)

    def test_oci_optional_descriptor_metadata(self):
        raw=b'config'; value={'mediaType':'application/vnd.oci.image.config.v1+json','digest':D(raw),'size':len(raw),
                            'data':base64.b64encode(raw).decode(),'platform':{'os':'linux','architecture':'amd64'}}
        self.assertEqual(W['descriptor'](value,W['CONFIGS'],1024),(D(raw),len(raw)))
        value['data']=base64.b64encode(b'wrong!').decode()
        with self.assertRaises(ValueError): W['descriptor'](value,W['CONFIGS'],1024)

    def test_checked_base_status_tar(self):
        class Runtime:
            def __init__(self, names): self.names=names
            def docker(self,*args,**kwargs):
                self.assertion=args==('cp','c'*64+':/var/lib/dpkg/status','-')
                if not self.assertion: raise AssertionError(args)
                stream=io.BytesIO()
                with tarfile.open(fileobj=stream,mode='w') as t:
                    for n in self.names:
                        h=tarfile.TarInfo(n); h.size=1; t.addfile(h,io.BytesIO(b'a'))
                return stream.getvalue()
        self.assertEqual(W['read_base_status'](Runtime(['status']),'c'*64),b'a')
        for names in (['../status'],['status','extra'],[]):
            with self.assertRaises(ValueError): W['read_base_status'](Runtime(names),'c'*64)

    def test_duplicate_json_rejected(self):
        with self.assertRaises(ValueError): W['decode'](b'{"a":1,"a":2}')

    def test_fixed_probe_args(self):
        args=W['probe_args'](IMAGE,'amd64',NAME,Path('/private/input'))
        self.assertIn('--read-only',args); self.assertIn('--pull',args); self.assertIn('never',args)
        self.assertNotIn('--privileged',args); self.assertNotIn('--cap-add',args)
        self.assertEqual(args[-3:], [IMAGE,'-ec',W['PROBE']])
        with self.assertRaises(ValueError): W['probe_args'](IMAGE,'amd64',NAME,Path('/input,readonly'))

    def test_exact_inspection(self):
        source=Path('/private/input'); W['inspect_probe'](inspect_fixture(source), IMAGE,source)
        for field,value in [('NetworkMode','host'), ('IpcMode','host'), ('PidMode','host'), ('UsernsMode','host'),
                            ('Privileged',True), ('CapAdd',['SYS_ADMIN']), ('ReadonlyRootfs',False), ('Memory',0),
                            ('MemorySwap',-1), ('PidsLimit',-1), ('SecurityOpt',['seccomp=unconfined']), ('Tmpfs',{}),
                            ('Devices',[{}]), ('PortBindings',{'123':[]}), ('LogConfig',{'Type':'json-file'})]:
            with self.subTest(field=field):
                row=inspect_fixture(source); row['HostConfig'][field]=value
                with self.assertRaises(ValueError): W['inspect_probe'](row,IMAGE,source)
        for mutation in ('mount','socket','env','image','user','cmd','limits'):
            with self.subTest(mutation=mutation):
                row=inspect_fixture(source)
                if mutation=='mount': row['Mounts'][0]['RW']=True
                if mutation=='socket': row['Mounts'].append({'Type':'bind','Source':'/var/run/docker.sock','Destination':'/var/run/docker.sock','RW':True})
                if mutation=='env': row['Config']['Env'].append('GITHUB_TOKEN=synthetic')
                if mutation=='image': row['Image']='sha256:'+'2'*64
                if mutation=='user': row['Config']['User']='0'
                if mutation=='cmd': row['Config']['Cmd']=['true']
                if mutation=='limits': row['HostConfig']['Ulimits'].pop()
                with self.assertRaises(ValueError): W['inspect_probe'](row,IMAGE,source)

    def test_probe_success_and_failure_cleanup(self):
        class Runtime:
            def __init__(self, path, fail): self.path=path; self.fail=fail; self.exists=False
            def docker(self,*args,**kwargs):
                if args[0]=='create': self.exists=True; return b'c'*64+b'\n'
                if args[0]=='start': return b'bad\n' if self.fail else b'normal-workspace-controls-ok\n'
                if args[0]=='rm': self.exists=False; return b''
                if args[:2]==('container','ls'): return b'' if not self.exists else b'c'*64
                raise AssertionError(args)
            def inspect(self,kind,value):
                row=inspect_fixture(self.path/'input'); row['State']={'Status':'exited','ExitCode':0,'OOMKilled':False}
                return row
            def command(self,args,**kwargs):
                if not self.exists: return 1,b''
                return 0,C([{'Image':IMAGE,'Id':'c'*64,'Config':{'Labels':{'org.podcairn.workspace':'synthetic'}}}])
        for fail in (True,False):
            with tempfile.TemporaryDirectory() as temp:
                r=Runtime(Path(temp),fail); receipt={}
                if fail:
                    with self.assertRaises(ValueError): W['probe'](r,'amd64',IMAGE,Path(temp),receipt)
                    self.assertNotIn('effective_controls',receipt)
                else:
                    W['probe'](r,'amd64',IMAGE,Path(temp),receipt)
                    self.assertTrue(receipt['effective_controls'])
                self.assertFalse(r.exists); self.assertTrue(receipt['teardown'])

if __name__ == '__main__': unittest.main()
