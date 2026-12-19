#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic end-to-end file handoff tests; source verifier separately tested."""
import copy
import hashlib
from pathlib import Path
import runpy
import shutil
import unittest
import zlib
import zipfile
from unittest.mock import patch

H = runpy.run_path(str(Path(__file__).with_name('runtime-handoff.py')))
R = H['R']
FIXTURES = runpy.run_path(str(Path(__file__).with_name('test-runtime-oci.py')))
VERIFY_SOURCE = H['P']['verify_detached_source']


def digest(data):
    return 'sha256:' + hashlib.sha256(data).hexdigest()


class Handoff(unittest.TestCase):
    def setUp(self):
        fixture = FIXTURES['RuntimeOCI']('test_exact_repeatable_two_platforms')
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        self.root = fixture.root
        self.inputs = self.root / 'producers'; self.inputs.mkdir(mode=0o700)
        self.target = self.root / 'candidate'
        self.control = {'assembly':fixture.assembly, 'producer_receipts':{}}
        self.records, self.hashes = {}, {}
        self.expected={k:fixture.assembly[k] for k in R['CONTEXT']}
        self.authority={**self.expected,'controller_job_id':'444','producers':{}}
        for arch in sorted(R['ARCHES']):
            directory = self.inputs / arch; directory.mkdir(mode=0o700)
            producer = copy.deepcopy(fixture.producers[arch])
            source = ('synthetic source archive ' + arch).encode()
            (directory / H['SOURCE']).write_bytes(source)
            producer['materials']['corresponding_source'] = digest(source)
            self.hashes[arch] = {name: producer['materials'][field][7:] for field, name in
                (('native_packages','debian/package-closure.json'),('linked_inputs','debian/linked-inputs.tsv'),
                 ('ffmpeg_source','ffmpeg-9.1.tar.xz'))}
            self.records[arch] = {'producer':producer,'layer':fixture.layers[arch]}
            self.update(arch)
            self.authority['producers'][arch]={'job_id':producer['job_id'],'artifact_id':str(20+len(self.records)),
                'artifact_digest':digest(('synthetic artifact '+arch).encode()),
                'producer_receipt':self.control['producer_receipts'][arch],
                'admission_digest':digest(('synthetic admission '+arch).encode()),'status':'admitted-production'}
            fixture.streams[arch].seek(0)
            with (directory / H['LAYER']).open('xb') as out:
                shutil.copyfileobj(fixture.streams[arch], out)
        self.authority_pin=digest(R['canonical'](self.authority))
        def source_verifier(path, decoder, arch, archive):
            # This is deliberately not a real corresponding-source fixture.
            # The actual verifier's archive/material controls have their own tests.
            self.assertEqual(path.read_bytes(), ('synthetic source archive ' + arch).encode())
            self.assertEqual(decoder, self.records[arch]['producer']['files']['podcairn-ffmpeg'][7:])
            self.assertEqual(archive, digest(path.read_bytes())[7:])
            return archive, self.hashes[arch]
        mocked = patch.dict(H['P'], {'verify_detached_source':source_verifier})
        mocked.start(); self.addCleanup(mocked.stop)

    def update(self, arch):
        data = R['canonical'](self.records[arch])
        (self.inputs / arch / H['PRODUCER']).write_bytes(data)
        self.control['producer_receipts'][arch] = digest(data)

    @property
    def pin(self): return digest(R['canonical'](self.control))

    def authorization(self):
        return {'authority':self.authority,'authority_digest':self.authority_pin,'expected':self.expected}

    def assemble(self): return H['assemble'](self.control, self.pin, self.inputs, self.target, **self.authorization())

    def test_record_reconstructs_exact_producer_artifacts(self):
        for arch in sorted(R['ARCHES']):
            producer=self.records[arch]['producer']; pin=digest(R['canonical'](producer))
            original=self.inputs/arch; dest=self.root/('record-'+arch)
            with self.assertRaises(ValueError):
                H['record_producer'](producer,digest(b'wrong'),self.root/arch,original,dest)
            self.assertFalse(dest.exists())
            observed=H['record_producer'](producer,pin,self.root/arch,original,dest)
            self.assertEqual(observed,self.records[arch])
            self.assertEqual({p.name for p in dest.iterdir()},{H['PRODUCER'],H['SOURCE'],H['LAYER']})
            for name in (H['PRODUCER'],H['SOURCE'],H['LAYER']):
                self.assertEqual((dest/name).read_bytes(),(original/name).read_bytes())
            with self.assertRaises(FileExistsError):
                H['record_producer'](producer,pin,self.root/arch,original,dest)
        producer=self.records['amd64']['producer']; pin=digest(R['canonical'](producer))
        bad=self.root/'record-bad'; (self.root/'amd64'/'podcairn').write_bytes(b'wrong')
        with self.assertRaises(ValueError):
            H['record_producer'](producer,pin,self.root/'amd64',self.inputs/'amd64',bad)
        self.assertFalse(bad.exists())

    def test_exact_file_handoff(self):
        result = self.assemble()
        self.assertEqual(result['control'],self.pin)
        self.assertEqual(result['producer_receipts'],self.control['producer_receipts'])
        self.assertEqual({p.name for p in self.target.iterdir()}, {R['OUTPUT'],H['CANDIDATE']})
        self.assertEqual(digest((self.target/R['OUTPUT']).read_bytes()),result['archive'])
        receipt_digest = digest((self.target/H['CANDIDATE']).read_bytes())
        for arch in sorted(R['ARCHES']):
            dest = self.root / ('consumer-' + arch)
            received = H['consumer'](self.control,self.pin,self.inputs,self.target,receipt_digest,
                                     dest,arch,'podcairn:qualification-1234abcd', **self.authorization())
            self.assertEqual(received['archive'],result['archive'])
            self.assertEqual(received['architecture'],arch)
            self.assertEqual({p.name for p in dest.iterdir()},{'load.tar','layout'})
        with self.assertRaises(FileExistsError): self.assemble()
        self.assertEqual(digest((self.target/R['OUTPUT']).read_bytes()),result['archive'])

    def test_real_source_verifier_refuses_invalid_archive(self):
        with patch.dict(H['P'], {'verify_detached_source': VERIFY_SOURCE}):
            with self.assertRaises((ValueError, OSError, zlib.error)): self.assemble()
        self.assertFalse(self.target.exists())

    def test_wrong_control_and_mixed_attempt_refused(self):
        with self.assertRaises(ValueError):
            H['assemble'](self.control,digest(b'wrong'),self.inputs,self.target, **self.authorization())
        self.records['arm64']['producer']['run_attempt']='2'; self.update('arm64')
        with self.assertRaises(ValueError): self.assemble()
        self.assertFalse(self.target.exists())

    def test_stale_self_consistent_attempt_and_unadmitted_authority_refused(self):
        # Even a coherent control and receipt set from another attempt cannot
        # satisfy the separately established expected workflow context.
        old_expected=dict(self.expected)
        self.expected['run_attempt']='2'
        with self.assertRaises(ValueError): self.assemble()
        self.assertFalse(self.target.exists())
        self.expected=old_expected
        original=copy.deepcopy(self.authority)
        self.authority['producers']['amd64']['status']='experimental'
        self.authority_pin=digest(R['canonical'](self.authority))
        with self.assertRaises(ValueError): self.assemble()
        self.assertFalse(self.target.exists())
        self.authority=original; self.authority_pin=digest(R['canonical'](self.authority))
        self.authority['producers']['amd64']['admission_digest']=digest(b'forged')
        with self.assertRaises(ValueError): self.assemble()
        self.assertFalse(self.target.exists())

    def test_job_identity_bound_even_with_consistent_receipt_digest(self):
        self.records['amd64']['producer']['job_id']='999'; self.update('amd64')
        self.authority['producers']['amd64']['producer_receipt']=self.control['producer_receipts']['amd64']
        self.authority_pin=digest(R['canonical'](self.authority))
        with self.assertRaises(ValueError): self.assemble()
        self.assertFalse(self.target.exists())

    def test_missing_extra_or_substituted_files_refused(self):
        path=self.inputs/'amd64'/H['PRODUCER']; raw=path.read_bytes()
        path.write_bytes(raw+b' ')
        with self.assertRaises(ValueError): self.assemble()
        path.write_bytes(raw); extra=self.inputs/'amd64'/'extra'; extra.touch()
        with self.assertRaises(ValueError): self.assemble()
        extra.unlink(); source=self.inputs/'amd64'/H['SOURCE']; source.unlink(); source.symlink_to('/dev/zero')
        with self.assertRaises((ValueError,OSError)): self.assemble()
        source.unlink()
        with self.assertRaises(ValueError): self.assemble()
        self.assertFalse(self.target.exists())

    def test_source_and_layer_digests_are_checked(self):
        path=self.inputs/'amd64'/H['SOURCE']; raw=path.read_bytes(); path.write_bytes(raw+b'x')
        with self.assertRaises(ValueError): self.assemble()
        path.write_bytes(raw); old=self.hashes['amd64']['debian/linked-inputs.tsv']; self.hashes['amd64']['debian/linked-inputs.tsv']='0'*64
        with self.assertRaises(ValueError): self.assemble()
        self.hashes['amd64']['debian/linked-inputs.tsv']=old
        layer=self.inputs/'amd64'/H['LAYER']; raw=layer.read_bytes(); layer.write_bytes(raw[:-1])
        with self.assertRaises((ValueError,EOFError)): self.assemble()
        self.assertFalse(self.target.exists())

    def test_consumer_rejects_mismatched_receipt_and_tampered_archive(self):
        self.assemble(); candidate=self.target/H['CANDIDATE']; good=digest(candidate.read_bytes())
        dest=self.root/'consumer'; image=self.target/R['OUTPUT']; raw=image.read_bytes()
        def consume(pin): return H['consumer'](self.control,self.pin,self.inputs,self.target,pin,dest,
                                              'amd64','podcairn:qualification-1234abcd', **self.authorization())
        with self.assertRaises(ValueError): consume(digest(b'wrong'))
        image.chmod(0o600); image.write_bytes(raw[:-1])
        with self.assertRaises(ValueError): consume(good)
        self.assertFalse(dest.exists())

    def live_fixture(self):
        expected=self.expected; run=int(expected['run_id']); attempt=int(expected['run_attempt'])
        repo=H['Q']['REPO_ID']; revision=expected['revision']
        start='2026-01-01T00:00:00Z'; finish='2026-01-01T00:02:00Z'; assembly='2026-01-01T00:03:00Z'
        record={'id':run,'run_attempt':attempt,'head_sha':revision,'repository':{'id':repo},
                'head_repository':{'id':repo},'path':H['Q']['WORKFLOW'],'event':'pull_request',
                'status':'in_progress','head_branch':'synthetic','run_started_at':start}
        common={'run_id':run,'run_attempt':attempt,'head_sha':revision,'started_at':start}
        jobs=[{**common,'id':int(self.control['assembly']['job_id']),'name':'candidate',
               'status':'in_progress','conclusion':None,'started_at':assembly},
              {**common,'id':int(self.authority['controller_job_id']),'name':H['CONTROLLER'],
               'status':'completed','conclusion':'success','started_at':finish,'completed_at':assembly}]
        artifacts=[]; paths={}
        for arch in sorted(R['ARCHES']):
            approved=self.authority['producers'][arch]; runner='ubuntu-26.04' if arch=='amd64' else 'ubuntu-26.04-arm'
            jobs.append({**common,'id':int(approved['job_id']),'name':f'qualification ({runner}, {arch})',
                         'status':'completed','conclusion':'success','completed_at':finish})
            path=self.root/(arch+'.zip')
            with zipfile.ZipFile(path,'w',compression=zipfile.ZIP_DEFLATED) as out:
                for name in (H['PRODUCER'],H['SOURCE'],H['LAYER']): out.write(self.inputs/arch/name,name)
            approved['artifact_digest']=digest(path.read_bytes()); aid=int(approved['artifact_id']); paths[aid]=path
            artifacts.append({'id':aid,'digest':approved['artifact_digest'],'expired':False,
                'name':f'native-producer-{arch}-{revision}-{attempt}','size_in_bytes':path.stat().st_size,
                'created_at':'2026-01-01T00:01:00Z','workflow_run':{'id':run,'head_sha':revision,
                'repository_id':repo,'head_repository_id':repo,'head_branch':'synthetic'}})
        self.authority_pin=digest(R['canonical'](self.authority))
        return record,{'total_count':len(jobs),'jobs':jobs},{'total_count':len(artifacts),'artifacts':artifacts}, \
               {'sha':revision,'tree':{'sha':expected['tree']}},paths

    def test_live_materialization_then_assembly(self):
        run,jobs,artifacts,commit,paths=self.live_fixture(); dest=self.root/'downloaded'
        H['materialize_producers'](self.authority,self.authority_pin,self.expected,dest,run,jobs,artifacts,commit,
            lambda row,path:shutil.copyfile(paths[row['id']],path))
        self.inputs=dest
        self.assertEqual(self.assemble()['producer_receipts'],self.control['producer_receipts'])

    def test_live_run_may_still_queue_sibling_jobs(self):
        # A wide matrix starting beside the assembler leaves the run itself queued.
        run,jobs,artifacts,commit,paths=self.live_fixture(); dest=self.root/'downloaded'
        H['materialize_producers'](self.authority,self.authority_pin,self.expected,dest,{**run,'status':'queued'},
            jobs,artifacts,commit,lambda row,path:shutil.copyfile(paths[row['id']],path))
        self.assertTrue(dest.exists())

    def test_live_identity_and_download_fail_closed(self):
        run,jobs,artifacts,commit,paths=self.live_fixture(); dest=self.root/'downloaded'
        def materialize(r=run,j=jobs,a=artifacts,c=commit,download=None):
            return H['materialize_producers'](self.authority,self.authority_pin,self.expected,dest,r,j,a,c,
                download or (lambda row,path:shutil.copyfile(paths[row['id']],path)))
        bad=copy.deepcopy(jobs); bad['jobs'][1]['run_attempt']+=1
        with self.assertRaises(ValueError): materialize(j=bad)
        bad=copy.deepcopy(jobs); bad['jobs'][1]['conclusion']='failure'
        with self.assertRaises(ValueError): materialize(j=bad)
        bad=copy.deepcopy(artifacts); bad['artifacts'][0]['expired']=True
        with self.assertRaises(ValueError): materialize(a=bad)
        bad=copy.deepcopy(artifacts); bad['artifacts'][0]['created_at']='2025-01-01T00:01:00Z'
        with self.assertRaises(ValueError): materialize(a=bad)
        bad=copy.deepcopy(artifacts); bad['artifacts'].append({**bad['artifacts'][0],'id':999}); bad['total_count']+=1
        with self.assertRaises(ValueError): materialize(a=bad)
        with self.assertRaisesRegex(ValueError, r'differs: tree$'): materialize(c={**commit,'tree':{'sha':'0'*40}})
        with self.assertRaisesRegex(ValueError, r'differs: head, status \(status completed\)$'):
            materialize(r={**run,'status':'completed','head_sha':'0'*40})
        with self.assertRaisesRegex(ValueError, r'differs: status \(status unrecognised\)$'):
            materialize(r={**run,'status':'unexpected'})
        with self.assertRaisesRegex(ValueError, r'differs: status \(status unrecognised\)$'):
            materialize(r={**run,'status':'secret value'})
        with self.assertRaises(ValueError): materialize(download=lambda row,path:path.write_bytes(b'wrong'))
        self.assertFalse(dest.exists())

    def test_controller_requires_every_admission_step_and_binds_uploads(self):
        controller = runpy.run_path(str(Path(__file__).with_name('native-controller.py')))
        run, jobs, artifacts, commit, paths = self.live_fixture()
        admission = jobs['jobs'][1]
        admission.update(status='in_progress', conclusion=None)
        for job in jobs['jobs'][2:]:
            job['steps'] = [{'number': i, 'name': name, 'status': 'completed', 'conclusion': 'success'}
                            for i, name in enumerate(sorted(controller['ADMISSION_STEPS']), 1)]
        uploads = {arch: {key: record[key] for key in ('artifact_id', 'artifact_digest', 'producer_receipt')}
                   for arch, record in self.authority['producers'].items()}
        issue = controller['producer_authority']
        sources = {'amd64': '21', 'arm64': '22'}
        issued = issue(self.expected, run, jobs, commit, uploads, sources)
        self.assertEqual(issued['controller_job_id'], str(admission['id']))
        digested = digest(R['canonical'](issued))
        dest = self.root/'controller-readback'
        H['materialize_producers'](issued, digested, self.expected, dest, run, jobs, artifacts, commit,
                                  lambda row,path:shutil.copyfile(paths[row['id']],path), issuing=True)
        for arch in R['ARCHES']:
            self.assertEqual(issued['producers'][arch]['artifact_id'], uploads[arch]['artifact_id'])
        jobs['jobs'][2]['steps'][0]['conclusion'] = 'skipped'
        with self.assertRaisesRegex(ValueError, 'missing or incomplete'):
            issue(self.expected, run, jobs, commit, uploads, sources)

    def test_read_control_rejects_duplicate_and_untrusted_bytes(self):
        path=self.root/'control.json'; data=R['canonical'](self.control); path.write_bytes(data)
        with H['private_directory'](self.root) as fd:
            self.assertEqual(H['receipt'](fd,path.name,self.pin),self.control)
            with self.assertRaises(ValueError): H['receipt'](fd,path.name,digest(b'wrong'))
            raw=b'{"assembly":{},"assembly":{}}'; path.write_bytes(raw)
            with self.assertRaises(ValueError): H['receipt'](fd,path.name,digest(raw))


if __name__ == '__main__': unittest.main()
