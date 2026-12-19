#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Authorize same-attempt native uploads on an independent Actions job."""
import argparse
from datetime import timedelta
import hashlib
import os
from pathlib import Path
import runpy
import subprocess
import tarfile
import tempfile

H = runpy.run_path(str(Path(__file__).with_name('runtime-handoff.py')))
R, Q = H['R'], H['Q']
require = H['require']
ADMISSION_STEPS = frozenset((
    'Build native outputs offline',
    'Qualify native decoder and application runtime',
    'Verify shipped security and source evidence',
    'Upload exact native corresponding source',
    'Require exact corresponding-source retention',
    'Upload admitted native outputs',
    'Confirm source outlives native producer artifact',
))


def producer_authority(expected, run, jobs, commit, uploads, sources):
    live = H['live_jobs'](expected, run, jobs, commit)
    require(uploads.keys() == sources.keys() == R['ARCHES'] and H['CONTROLLER'] in live,
            'missing exact native producer or controller')
    controller = live[H['CONTROLLER']]
    require(controller['status'] == 'in_progress' and controller['conclusion'] is None,
            'native admission controller is not active')
    issued = {**expected, 'controller_job_id': str(controller['id']), 'producers': {}}
    for arch, name in sorted(H['PRODUCER_NAMES'].items()):
        R['shape'](uploads[arch], {'artifact_id', 'artifact_digest', 'producer_receipt'})
        require(name in live, 'missing exact native producer job')
        job = live[name]
        require(job.get('status') == 'completed' and job.get('conclusion') == 'success',
                'native producer did not finish successfully')
        steps = job.get('steps', [])
        require(type(steps) is list and 0 < len(steps) <= 64, 'invalid producer job step inventory')
        executed = [step for step in steps if step['name'] in ADMISSION_STEPS]
        require(len(executed) == len(ADMISSION_STEPS)
                and {step['name'] for step in executed} == ADMISSION_STEPS
                and len({step['number'] for step in executed}) == len(executed)
                and all(type(step['number']) is int and step['number'] > 0
                        and step.get('status') == 'completed' and step.get('conclusion') == 'success'
                        for step in executed), 'native qualification evidence missing or incomplete')
        facts = {**expected, **uploads[arch], 'architecture': arch, 'job_id': str(job['id']),
                 'source_artifact_id': sources[arch],
                 'steps': {step['name']: step['number'] for step in executed}}
        issued['producers'][arch] = {**uploads[arch], 'job_id': str(job['id']),
                                     'admission_digest': R['OCI']['digest'](R['canonical'](facts)),
                                     'status': 'admitted-production'}
    H['authority_identity'](issued, R['OCI']['digest'](R['canonical'](issued)), expected)
    return issued


def verify_outputs(downloads, authority, artifacts, source_ids):
    files = artifacts['artifacts']
    for arch, approved in authority['producers'].items():
        with H['private_directory'](downloads/arch) as fd:
            record = H['receipt'](fd, H['PRODUCER'], approved['producer_receipt'])
            producer, layer = record['producer'], record['layer']
            R['shape'](producer, R['CONTEXT'] | {'architecture', 'job_id', 'materials', 'files'})
            R['shape'](producer['materials'], R['MATERIALS'])
            require(all(R['digest_id'](digest) for digest in producer['materials'].values()),
                    'native material identities missing')
            R['shape'](layer, {'digest', 'diff_id', 'size'})
            R['LAYER']['input_contract'](producer['files'], arch)
            H['verify_source'](fd, producer, arch)
            source = source_artifact(files, authority, arch, source_ids[arch])
            with tempfile.TemporaryDirectory(prefix='podcairn-source-readback-') as staged:
                archive = Path(staged)/'source.zip'
                material = Path(staged)/H['SOURCE']
                Q['download_artifact'](source, archive)
                Q['extract'](archive, source, H['SOURCE'], H['P']['SOURCE_LIMIT'], material)
                with material.open('rb') as stream:
                    require('sha256:'+hashlib.file_digest(stream, 'sha256').hexdigest()
                            == producer['materials']['corresponding_source'],
                            'separate corresponding source differs from producer bytes')
            with H['regular'](fd, H['LAYER'], R['LAYER']['LIMIT']) as blob:
                value = R['LAYER']['verify_layer'](blob, producer['files'], arch, layer['digest'], layer['diff_id'])
                require(value['size'] == layer['size'], 'verified native layer extent differs')


def source_artifact(files, authority, arch, source_id):
    require(R['matches'](source_id, r'[1-9][0-9]{0,19}'), 'invalid native source upload identity')
    revision, run, attempt = (authority[key] for key in ('revision', 'run_id', 'run_attempt'))
    matches = [row for row in files if row.get('name') == f'native-ffmpeg-source-{arch}-{revision}-{attempt}']
    require(len(matches) == 1, 'missing or ambiguous exact native corresponding source')
    item = matches[0]
    producer = next(row for row in files if row['id'] == int(authority['producers'][arch]['artifact_id']))
    require(item['id'] == int(source_id) and item['workflow_run'] == producer['workflow_run']
            and item.get('expired') is False and R['digest_id'](item.get('digest'))
            and type(item.get('size_in_bytes')) is int and 0 < item['size_in_bytes'] <= H['P']['SOURCE_LIMIT'] + 65536
            and Q['timestamp'](item['created_at']) <= Q['timestamp'](producer['created_at'])
            and Q['timestamp'](item['expires_at']) - Q['timestamp'](producer['expires_at']) >= timedelta(hours=1),
            'native corresponding source identity or retention differs')
    return item


def extract_test_decoder(downloads, authority, destination):
    approved = authority['producers']['amd64']
    with H['private_directory'](downloads/'amd64') as directory:
        record = H['receipt'](directory, H['PRODUCER'], approved['producer_receipt'])
        expected = record['producer']['files']['podcairn-ffmpeg']
        with H['regular'](directory, H['LAYER'], R['LAYER']['LIMIT']) as blob:
            with tarfile.open(fileobj=blob, mode='r:gz') as archive:
                item = archive.getmember('podcairn-ffmpeg')
                require(item.isfile() and 0 < item.size <= 32*1024*1024, 'invalid test decoder in native layer')
                with archive.extractfile(item) as decoder:
                    data = decoder.read(item.size + 1)
    require(len(data) == item.size and 'sha256:'+hashlib.sha256(data).hexdigest() == expected,
            'test decoder differs from admitted layer')
    destination.mkdir(mode=0o700)
    path = destination/'podcairn-ffmpeg'
    with path.open('xb') as out:
        out.write(data)
    path.chmod(0o555)
    return expected


def uploads_from_environment(env):
    uploaded = {arch: {key.lower(): env[f'{arch.upper()}_{key}'] for key in
                       ('ARTIFACT_ID', 'ARTIFACT_DIGEST', 'PRODUCER_RECEIPT')} for arch in R['ARCHES']}
    for row in uploaded.values():
        row['artifact_digest'] = 'sha256:' + row['artifact_digest'].removeprefix('sha256:')
    return uploaded



def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('revision')
    parser.add_argument('output', type=Path)
    parser.add_argument('--test-decoder', type=Path, required=True)
    args = parser.parse_args()
    require(os.environ.get('GITHUB_ACTIONS') == 'true' and os.environ.get('GITHUB_REPOSITORY') == Q['REPO']
            and os.environ.get('GITHUB_REPOSITORY_ID') == str(Q['REPO_ID'])
            and os.environ.get('GITHUB_JOB') == 'qualification', 'untrusted native controller context')
    revision = subprocess.check_output(['/usr/bin/git', 'rev-parse', 'HEAD'], text=True, timeout=10).strip()
    tree = subprocess.check_output(['/usr/bin/git', 'rev-parse', 'HEAD^{tree}'], text=True, timeout=10).strip()
    require(revision == args.revision and
            not subprocess.check_output(['/usr/bin/git', 'status', '--porcelain', '--untracked-files=all'], timeout=10),
            'native controller needs exact clean source')
    run_id, attempt = os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT']
    expected = {'revision': revision, 'tree': tree, 'run_id': run_id, 'run_attempt': attempt}
    R['context'](expected)
    path = f'actions/runs/{run_id}/attempts/{attempt}'
    run = Q['api'](path)
    jobs = Q['paginated'](path+'/jobs?per_page=100', 'jobs')
    artifacts = Q['paginated'](f'actions/runs/{run_id}/artifacts?per_page=100', 'artifacts')
    commit = Q['api'](f'git/commits/{revision}')
    sources = {arch: os.environ[f'{arch.upper()}_SOURCE_ID'] for arch in R['ARCHES']}
    authority = producer_authority(expected, run, jobs, commit, uploads_from_environment(os.environ), sources)
    digest = R['OCI']['digest'](R['canonical'](authority))
    with tempfile.TemporaryDirectory(prefix='podcairn-native-admission-') as staged:
        downloads = Path(staged)/'downloads'
        H['materialize_producers'](authority, digest, expected, downloads, run, jobs,
                                    artifacts, commit, Q['download_artifact'], issuing=True)
        verify_outputs(downloads, authority, artifacts, sources)
        decoder = extract_test_decoder(downloads, authority, args.test_decoder)
    with H['private_directory'](args.output.parent):
        H['write_receipt'](args.output, authority)
    with Path(os.environ['GITHUB_OUTPUT']).open('a', encoding='ascii') as out:
        print(f'authority-digest={digest}\ndecoder-sha256={decoder}', file=out)


if __name__ == '__main__':
    main()
