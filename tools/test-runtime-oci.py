#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic exact-byte native OCI envelope controls; no candidate execution."""
import contextlib
import copy
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import runpy
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import zlib

R = runpy.run_path(str(Path(__file__).with_name('runtime-oci.py')))
L = R['LAYER']
FIXTURES = runpy.run_path(str(Path(__file__).with_name('test-runtime-layer.py')))


def digest(data):
    return 'sha256:' + hashlib.sha256(data).hexdigest()


class RuntimeOCI(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.dest = self.root / 'output'
        self.dest.mkdir(mode=0o700)
        self.outfd = os.open(self.dest, os.O_RDONLY | os.O_DIRECTORY)
        self.addCleanup(os.close, self.outfd)
        self.assembly = {'revision': '1'*40, 'tree': '2'*40, 'run_id': '3', 'run_attempt': '1',
                         'job_id': '4', 'origin': 'https://github.com/example/synthetic',
                         'version': '1.2.3', 'tools': digest(b'synthetic assembler')}
        self.producers, self.layers, self.streams = {}, {}, {}
        for arch, machine, job in (('amd64', 62, '5'), ('arm64', 183, '6')):
            data = FIXTURES['synthetic'](machine)
            pins = FIXTURES['pins'](data)
            root, dest = self.root / arch, self.root / (arch+'-layer')
            root.mkdir(mode=0o700)
            dest.mkdir(mode=0o700)
            for name in L['DIRS']:
                path = root / name
                path.mkdir(mode=0o755, parents=True, exist_ok=True)
                # Normalize implicit parents independently of the caller's umask.
                path.chmod(0o755)
            for name, payload in data.items():
                path = root / name
                path.write_bytes(payload)
                path.chmod(L['MODES'][name])
            a = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
            b = os.open(dest, os.O_RDONLY | os.O_DIRECTORY)
            try:
                self.layers[arch] = L['assemble'](a, b, pins, arch)
            finally:
                os.close(a)
                os.close(b)
            self.streams[arch] = (dest / L['OUTPUT']).open('rb')
            self.addCleanup(self.streams[arch].close)
            self.producers[arch] = {**{k: self.assembly[k] for k in R['CONTEXT']},
                                    'architecture': arch, 'job_id': job, 'files': pins,
                                    'materials': {k: digest(('synthetic '+k+' '+arch).encode()) for k in R['MATERIALS']}}

    def assemble(self):
        return R['assemble'](self.outfd, self.assembly, self.producers, self.layers, self.streams)

    @property
    def output(self):
        return self.dest / R['OUTPUT']

    def verify(self, raw, receipt, *, index=None, producers=None, layers=None, assembly=None):
        return R['verify'](io.BytesIO(raw), self.assembly if assembly is None else assembly,
                           self.producers if producers is None else producers,
                           self.layers if layers is None else layers,
                           receipt['index'] if index is None else index, digest(raw))

    def test_exact_repeatable_two_platforms(self):
        receipt = self.assemble()
        raw = self.output.read_bytes()
        self.assertEqual(receipt, {'index': receipt['index'], 'archive': digest(raw), 'size': len(raw)})
        self.assertEqual(receipt, self.verify(raw, receipt))
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o400)
        self.assertEqual(self.output.stat().st_nlink, 1)
        self.output.unlink()
        self.producers = dict(reversed(list(self.producers.items())))
        self.layers = dict(reversed(list(self.layers.items())))
        self.assertEqual(receipt, self.assemble())
        self.assertEqual(raw, self.output.read_bytes())

    def test_independent_descriptor_and_subject_inspection(self):
        receipt = self.assemble()
        with tarfile.open(self.output, 'r:') as tar:
            files = {m.name: tar.extractfile(m).read() for m in tar if m.isfile()}
        def load(desc):
            data = files['blobs/sha256/'+desc['digest'][7:]]
            self.assertEqual(desc['digest'], digest(data))
            self.assertEqual(desc['size'], len(data))
            return json.loads(data)
        self.assertEqual(json.loads(files['oci-layout']), {'imageLayoutVersion':'1.0.0'})
        outer = json.loads(files['index.json'])['manifests'][0]
        self.assertEqual(outer['digest'], receipt['index'])
        index = load(outer)
        self.assertEqual(len(index['manifests']), 4)
        for arch, image_desc, att_desc in zip(('amd64','arm64'),index['manifests'][:2],index['manifests'][2:],strict=True):
            self.assertEqual(image_desc['platform'], {'architecture':arch,'os':'linux'})
            image = load(image_desc)
            config = load(image['config'])
            self.assertEqual(config['rootfs']['diff_ids'], [self.layers[arch]['diff_id']])
            self.assertEqual(config['config']['User'], 'nobody')
            self.assertEqual(config['config']['Entrypoint'], ['/podcairn'])
            self.assertEqual(config['config']['ExposedPorts'], {'8080/tcp':{}})
            self.assertEqual(config['config']['Labels']['org.opencontainers.image.revision'], self.assembly['revision'])
            self.assertEqual(image['layers'][0]['digest'], self.layers[arch]['digest'])
            self.assertEqual(att_desc['annotations']['vnd.docker.reference.digest'], image_desc['digest'])
            attestation = load(att_desc)
            self.assertEqual(attestation['subject']['digest'], image_desc['digest'])
            self.assertEqual(load(attestation['config']), {})
            stmt = load(attestation['layers'][0])
            self.assertEqual(stmt['subject'], [{'name':'podcairn','digest':{'sha256':image_desc['digest'][7:]}}])
            self.assertEqual(stmt['predicate']['producer'], self.producers[arch])
            self.assertEqual(stmt['predicate']['assembly'], self.assembly)
            self.assertEqual(stmt['predicate']['layer'], self.layers[arch])
            self.assertNotIn(receipt['index'], json.dumps(stmt))
            self.assertNotIn('slsa', stmt['predicateType'])

    def test_release_consumer_verifies_direct_image_and_corresponding_source(self):
        inspection = R['OCI']['inspect']
        source = self.root / 'checked-source'
        (source / 'pkg/podcairn').mkdir(parents=True)
        (source / 'pkg/podcairn/VERSION').write_text(self.assembly['version']+'\n')
        sample = FIXTURES['synthetic'](62)
        (source / 'LICENSE').write_bytes(sample['licenses/LICENSE'])
        (source / 'THIRD_PARTY_NOTICES.md').write_bytes(sample['licenses/THIRD_PARTY_NOTICES.md'])
        notices = {name: digest(sample['licenses/ffmpeg/'+name])[7:] for name in L['VERIFY']['NOTICES']}
        debian = {name: digest(sample['licenses/ffmpeg/debian-'+name])[7:] for name in L['PROOF']['DEBIAN_NOTICES']}
        receipt = self.assemble()
        original = runpy.run_path
        def load(path):
            return R if Path(path).name == 'runtime-oci.py' else original(path)
        with patch.object(runpy, 'run_path', load), patch.dict(L['PROOF']['DEBIAN_NOTICES'], debian), \
                patch.dict(inspection.__globals__['NOTICE_HASHES'], notices):
            config_tar = self.root/'native-load.tar'
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                values = inspection(self.output, receipt['index'], self.assembly['revision'], source,
                                    arch='arm64', output=config_tar, origin=self.assembly['origin'])
            self.assertEqual(values.keys(), {'amd64', 'arm64'})
            for arch, producer in self.producers.items():
                self.assertIn(f"{arch} native-source {producer['materials']['corresponding_source']}", out.getvalue())
            with tarfile.open(config_tar) as uncompressed:
                self.assertEqual(digest(uncompressed.extractfile('layer-0.tar').read()), self.layers['arm64']['diff_id'])
            for revision, origin, index in (('0'*40, self.assembly['origin'], receipt['index']),
                                            (self.assembly['revision'], 'https://github.com/example/other', receipt['index']),
                                            (self.assembly['revision'], self.assembly['origin'], digest(b'other'))):
                with self.assertRaises(ValueError):
                    inspection(self.output, index, revision, source, origin=origin)

    def test_consumer_exact_layout_and_load_wrapper(self):
        receipt = self.assemble()
        raw = self.output.read_bytes()
        for arch in self.producers:
            target = self.root / ('consumer-' + arch)
            with self.subTest(arch=arch):
                result = R['materialize_consumer'](io.BytesIO(raw), self.assembly,
                            self.producers, self.layers, receipt['index'], receipt['archive'],
                            target, arch, 'podcairn:qualification-1234abcd')
                with tarfile.open(fileobj=io.BytesIO(raw)) as tar:
                    entries = {m.name: tar.extractfile(m).read() for m in tar if m.isfile()}
                actual = {str(p.relative_to(target / 'layout')): p.read_bytes()
                          for p in (target / 'layout').rglob('*') if p.is_file()}
                self.assertEqual(actual, entries)
                self.assertEqual(result['index'], receipt['index'])
                self.assertEqual(result['architecture'], arch)
                cfg = result['config'][7:] + '.json'
                with tarfile.open(target / 'load.tar') as tar:
                    self.assertEqual(tar.getnames(), [cfg, 'layer-0.tar', 'manifest.json'])
                    self.assertEqual(tar.extractfile(cfg).read(), entries[R['blob_path'](result['config'])])
                    layer = tar.extractfile('layer-0.tar').read()
                    self.assertEqual(layer, gzip.decompress(entries[R['blob_path'](self.layers[arch]['digest'])]))
                    self.assertEqual(digest(layer), self.layers[arch]['diff_id'])
                    self.assertEqual(json.load(tar.extractfile('manifest.json')), [{
                        'Config': cfg, 'RepoTags': ['podcairn:qualification-1234abcd'], 'Layers': ['layer-0.tar']}])
                with self.assertRaises(FileExistsError):
                    R['materialize_consumer'](io.BytesIO(raw), self.assembly, self.producers,
                        self.layers, receipt['index'], receipt['archive'], target, arch,
                        'podcairn:qualification-1234abcd')
                self.assertEqual({p.name for p in target.iterdir()}, {'layout', 'load.tar'})

    def test_consumer_refuses_untrusted_inputs_without_output(self):
        receipt = self.assemble()
        raw = self.output.read_bytes()
        target = self.root / 'consumer'
        for content, index, archive, arch, tag in (
                (raw[:-1], receipt['index'], receipt['archive'], 'amd64', 'podcairn:qualification-1234abcd'),
                (raw + b'x', receipt['index'], receipt['archive'], 'amd64', 'podcairn:qualification-1234abcd'),
                (raw, digest(b'wrong'), receipt['archive'], 'amd64', 'podcairn:qualification-1234abcd'),
                (raw, receipt['index'], digest(b'wrong'), 'amd64', 'podcairn:qualification-1234abcd'),
                (raw, receipt['index'], receipt['archive'], 'other', 'podcairn:qualification-1234abcd'),
                (raw, receipt['index'], receipt['archive'], 'arm64', 'podcairn:latest')):
            with self.subTest(arch=arch, tag=tag, extent=len(content)), self.assertRaises(ValueError):
                R['materialize_consumer'](io.BytesIO(content), self.assembly, self.producers,
                    self.layers, index, archive, target, arch, tag)
            self.assertFalse(target.exists())

    def test_single_platform(self):
        for inventory in (self.producers, self.layers, self.streams):
            del inventory['arm64']
        receipt = self.assemble()
        self.assertEqual(receipt, self.verify(self.output.read_bytes(), receipt))
        with tarfile.open(self.output) as tar:
            outer = json.load(tar.extractfile('index.json'))['manifests'][0]
            index = json.load(tar.extractfile('blobs/sha256/'+outer['digest'][7:]))
            self.assertEqual(len(index['manifests']), 2)

    def test_mixed_context_refused(self):
        for key, value in (('revision','0'*40),('tree','0'*40),('run_id','9'),('run_attempt','2'),
                           ('architecture','amd64'),('job_id','5'),('job_id','4')):
            with self.subTest(key=key,value=value):
                mutated = copy.deepcopy(self.producers)
                mutated['arm64'][key] = value
                with self.assertRaises(ValueError):
                    R['assemble'](self.outfd,self.assembly,mutated,self.layers,self.streams)
                self.assertEqual(list(self.dest.iterdir()), [])

    def test_malformed_context_and_hidden_metadata_refused(self):
        for field,value in (('origin','https://github.com/example/..'),('origin','https://github.com/example/synthetic.git'),
                            ('origin','https://github.com/example/synthetic?key=synthetic'),('version','01.2.3'),
                            ('version','1.2.3-beta'),('version','1.2.3-preview.1'),('version','1.2.3+build.1'),
                            ('job_id','0'),('tools','not-a-digest')):
            with self.subTest(field=field,value=value), self.assertRaises(ValueError):
                R['plan']({**self.assembly,field:value},self.producers,self.layers)
        with self.assertRaises(ValueError):
            R['plan']({**self.assembly,'environment':'synthetic'},self.producers,self.layers)
        R['plan']({**self.assembly,'version':'1.2.3-beta.1'},self.producers,self.layers)

    def test_bad_material_or_extra_producer_field_refused(self):
        for change in ('missing','extra','bad-digest','admission'):
            with self.subTest(change=change):
                mutated = copy.deepcopy(self.producers)
                p = mutated['amd64']
                if change == 'missing': del p['materials']['corresponding_source']
                elif change == 'extra': p['materials']['arbitrary'] = digest(b'unknown')
                elif change == 'bad-digest': p['materials']['go_sdk'] = 'not-a-digest'
                else: p['admission'] = 'qualified'
                with self.assertRaises(ValueError): R['plan'](self.assembly,mutated,self.layers)

    def test_mutated_external_receipt_refused(self):
        receipt = self.assemble(); raw = self.output.read_bytes()
        mutated = copy.deepcopy(self.producers)
        mutated['amd64']['materials']['linked_inputs'] = digest(b'other')
        with self.assertRaises(ValueError): self.verify(raw,receipt,producers=mutated)
        with self.assertRaises(ValueError): self.verify(raw,receipt,index=digest(b'other'))
        with self.assertRaises(ValueError): R['verify'](io.BytesIO(raw),self.assembly,self.producers,self.layers,receipt['index'],digest(b'wrong'))

    def rewrite(self, raw, change):
        with tarfile.open(fileobj=io.BytesIO(raw),mode='r:') as tar:
            members = [(m,tar.extractfile(m).read() if m.isfile() else None) for m in tar]
        members = change(members)
        out = io.BytesIO()
        with tarfile.open(fileobj=out,mode='w',format=tarfile.USTAR_FORMAT) as tar:
            for member, data in members:
                tar.addfile(member,io.BytesIO(data) if data is not None else None)
        return out.getvalue()

    def test_metadata_tamper_even_with_recomputed_archive_digest(self):
        receipt = self.assemble(); raw = self.output.read_bytes()
        def change(members):
            for i,(member,data) in enumerate(members):
                if data and b'"User":"nobody"' in data:
                    members[i] = member,data.replace(b'"User":"nobody"',b'"User":"root  "')
                    return members
            self.fail('missing config')
        altered = self.rewrite(raw,change)
        self.assertNotEqual(altered,raw)
        with self.assertRaises(ValueError): self.verify(altered,receipt)

    def test_tampered_layer_refused(self):
        receipt = self.assemble(); raw = self.output.read_bytes()
        def change(members):
            path = 'blobs/sha256/'+self.layers['amd64']['digest'][7:]
            return [(m,data[:-1]+bytes([data[-1]^1]) if m.name==path else data) for m,data in members]
        with self.assertRaises((ValueError, zlib.error)):
            self.verify(self.rewrite(raw,change),receipt)

    def test_extra_missing_reordered_link_or_mode_refused(self):
        receipt = self.assemble(); raw = self.output.read_bytes()
        def extra(members):
            m = tarfile.TarInfo('blobs/sha256/'+'f'*64); m.size=1
            return members+[(m,b'x')]
        def link(members):
            m,_ = members[-1]; m.type=tarfile.SYMTYPE; m.linkname='index.json'; m.size=0
            return members[:-1]+[(m,None)]
        def mode(members):
            members[-1][0].mode=0o777
            return members
        for change in (extra,lambda m:m[:-1],lambda m:list(reversed(m)),link,mode):
            with self.subTest(change=change), self.assertRaises(ValueError):
                self.verify(self.rewrite(raw,change),receipt)

    def test_noncanonical_extent_refused(self):
        receipt = self.assemble(); raw = self.output.read_bytes()
        with self.assertRaises(ValueError): self.verify(raw+b'\0'*10240,receipt)
        with self.assertRaises(ValueError): self.verify(raw[:-512],receipt)

    def test_output_never_overwritten(self):
        self.output.write_bytes(b'previous image')
        with self.assertRaises(FileExistsError): self.assemble()
        self.assertEqual(self.output.read_bytes(),b'previous image')
        self.assertEqual(list(self.dest.iterdir()),[self.output])

    def test_short_or_grown_layer_no_publication(self):
        raw = self.streams['amd64'].read()
        for data in (raw[:-1],raw+b'x'):
            with self.subTest(size=len(data)):
                self.streams['amd64']=io.BytesIO(data)
                with self.assertRaises((OSError,ValueError)): self.assemble()
                self.assertEqual(list(self.dest.iterdir()),[])

    def test_wrong_platform_and_limits_refused(self):
        bad = copy.deepcopy(self.layers)
        bad['arm64']=dict(bad['amd64'])
        with self.assertRaises(ValueError): R['plan'](self.assembly,self.producers,bad)
        for size in (True,0,L['LIMIT']+1):
            bad=copy.deepcopy(self.layers);bad['amd64']['size']=size
            with self.assertRaises(ValueError): R['plan'](self.assembly,self.producers,bad)
        bad=copy.deepcopy(self.layers)
        for layer in bad.values(): layer['size']=L['LIMIT']
        metadata,paths,_=R['plan'](self.assembly,self.producers,bad)
        with self.assertRaises(ValueError): R['inventory'](metadata,paths,bad)


if __name__ == '__main__':
    unittest.main(verbosity=2)
