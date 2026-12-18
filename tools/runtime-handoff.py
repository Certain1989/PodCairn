#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind fixed native artifacts to an externally authenticated build attempt.

The caller supplies the independently established control/receipt digests.
These checks validate artifact identity and source correspondence, not role
security, containment, runtime qualification or release authorization. Do not
invoke for unadmitted experimental outputs. No candidate code is executed.
"""
import argparse
from contextlib import contextmanager, ExitStack
import hashlib
import os
from pathlib import Path
import runpy
import subprocess
import shutil
import stat
import tempfile

R = runpy.run_path(str(Path(__file__).with_name('runtime-oci.py')))
P = R['LAYER']['PROOF']
Q = runpy.run_path(str(Path(__file__).with_name('prepare-release.py')))
require = R['require']
MAX_RECEIPT = 1024 * 1024
PRODUCER = 'producer.json'
SOURCE = 'ffmpeg-source.tar.gz'
LAYER = R['LAYER']['OUTPUT']
CANDIDATE = 'candidate.json'
CONTROLLER = 'native-admission'
ASSEMBLER = 'candidate'
PRODUCER_NAMES = {'amd64': 'qualification (ubuntu-26.04, amd64)',
                  'arm64': 'qualification (ubuntu-26.04-arm, arm64)'}


@contextmanager
def private_directory(path, *, parent=None):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=parent)
    try:
        info = os.fstat(fd)
        require(info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o700,
                'handoff requires a private caller-owned directory')
        yield fd
    finally:
        os.close(fd)


@contextmanager
def regular(directory, name, maximum):
    held = os.open(name, os.O_PATH | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=directory)
    try:
        info = os.fstat(held)
        require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and 0 < info.st_size <= maximum,
                'invalid native handoff input')
        fd = os.open('/proc/self/fd/' + str(held), os.O_RDONLY | os.O_NONBLOCK | os.O_CLOEXEC)
        with os.fdopen(fd, 'rb') as stream:
            require(R['LAYER']['identity'](os.fstat(stream.fileno())) == R['LAYER']['identity'](info),
                    'native handoff input changed before read')
            yield stream
            require(R['LAYER']['identity'](os.fstat(stream.fileno())) == R['LAYER']['identity'](info),
                    'native handoff input changed')
    finally:
        os.close(held)

def receipt(directory, name, expected):
    require(R['digest_id'](expected), 'invalid externally supplied receipt identity')
    with regular(directory, name, MAX_RECEIPT) as stream:
        raw = stream.read(MAX_RECEIPT + 1)
    require(0 < len(raw) <= MAX_RECEIPT and R['OCI']['digest'](raw) == expected,
            'native handoff receipt differs from expected bytes')
    return R['OCI']['decode'](raw)


def control_identity(control):
    R['shape'](control, {'assembly', 'producer_receipts'})
    R['shape'](control['producer_receipts'], R['ARCHES'])
    require(all(R['digest_id'](value) for value in control['producer_receipts'].values()),
            'missing independently bound producer receipts')


def authority_identity(authority, authority_digest, expected):
    """Validate the independently authenticated controller record.

    expected is the trusted workflow context, never derived from a producer
    receipt or artifact. The authority digest must originate outside the
    producer/assembly trust domain, after actual admission and upload binding.
    Merely hashing an untrusted JSON document is not such authorization.
    """
    R['shape'](expected, R['CONTEXT'])
    R['context'](expected)
    require(R['digest_id'](authority_digest) and R['OCI']['digest'](R['canonical'](authority)) == authority_digest,
            'untrusted native controller identity')
    R['shape'](authority, R['CONTEXT'] | {'controller_job_id', 'producers'})
    require(all(authority[k] == expected[k] for k in R['CONTEXT']) and
            R['matches'](authority['controller_job_id'], r'[1-9][0-9]{0,19}'),
            'native controller is not the expected attempt')
    R['shape'](authority['producers'], R['ARCHES'])
    jobs, artifacts = {authority['controller_job_id']}, set()
    for row in authority['producers'].values():
        R['shape'](row, {'job_id', 'artifact_id', 'artifact_digest', 'producer_receipt',
                         'admission_digest', 'status'})
        require(row['status']=='admitted-production' and
                R['matches'](row['job_id'], r'[1-9][0-9]{0,19}') and row['job_id'] not in jobs and
                R['matches'](row['artifact_id'], r'[1-9][0-9]{0,19}') and row['artifact_id'] not in artifacts and
                all(R['digest_id'](row[k]) for k in ('artifact_digest','producer_receipt','admission_digest')),
                'unadmitted or invalid exact native producer authorization')
        jobs.add(row['job_id']); artifacts.add(row['artifact_id'])


def authorize(control, authority, authority_digest, expected):
    authority_identity(authority, authority_digest, expected)
    control_identity(control)
    assembly = control['assembly']
    require(all(assembly.get(k)==expected[k] for k in R['CONTEXT']) and
            assembly.get('job_id') != authority['controller_job_id'] and
            all(control['producer_receipts'][a]==authority['producers'][a]['producer_receipt'] for a in R['ARCHES']),
            'native control differs from authenticated controller attempt')


RUN_STATUSES = frozenset({'requested', 'queued', 'pending', 'waiting', 'in_progress', 'completed'})


def live_jobs(expected, run_record, job_payload, commit):
    run, attempt = int(expected['run_id']), int(expected['run_attempt'])
    revision = expected['revision']
    repo_id = Q['REPO_ID']
    checks = {'commit': commit.get('sha')==revision,
              'tree': commit.get('tree',{}).get('sha')==expected['tree'],
              'run': run_record.get('id')==run, 'attempt': run_record.get('run_attempt')==attempt,
              'head': run_record.get('head_sha')==revision,
              'repository': run_record.get('repository',{}).get('id')==repo_id,
              'head_repository': run_record.get('head_repository',{}).get('id')==repo_id,
              'workflow': run_record.get('path')==Q['WORKFLOW'],
              'event': run_record.get('event') in ('push','pull_request','schedule','workflow_dispatch'),
              'status': run_record.get('status') in ('queued', 'in_progress')}
    failed = sorted(name for name, ok in checks.items() if not ok)
    # Only fixed check names and a documented Actions status value reach the log.
    status = run_record.get('status')
    if status not in RUN_STATUSES:
        status = 'unrecognised'
    observed = f" (status {status})" if 'status' in failed else ''
    require(not failed, f"native controller workflow identity differs: {', '.join(failed)}{observed}")
    jobs=job_payload['jobs']
    require(job_payload['total_count']==len(jobs) and 0<len(jobs)<=100 and
            len({j['id'] for j in jobs})==len(jobs) and
            all(type(j.get('id')) is int and j['id']>0 and j.get('run_id')==run and
                j.get('run_attempt')==attempt and j.get('head_sha')==revision for j in jobs),
            'incomplete or mixed native job inventory')
    require(len({job['name'] for job in jobs}) == len(jobs), 'ambiguous exact workflow job names')
    return {j['name']: j for j in jobs}


def live_producer_artifacts(expected, authority, run_record, job_payload, artifact_payload, commit, *, issuing=False):
    """Check trusted Actions records against producer job output bindings."""
    jobs = live_jobs(expected, run_record, job_payload, commit)
    run, attempt = int(expected['run_id']), int(expected['run_attempt'])
    revision, repo_id = expected['revision'], Q['REPO_ID']
    controller = jobs.get(CONTROLLER, {})
    require(str(controller.get('id')) == authority['controller_job_id'], 'unexpected native controller job')
    started = Q['timestamp'](run_record.get('run_started_at'))
    controller_start = Q['timestamp'](controller.get('started_at'))
    require(started <= controller_start, 'invalid native controller interval')
    if issuing:
        require(controller.get('status') == 'in_progress' and controller.get('conclusion') is None,
                'native controller is not active')
    else:
        assembly = jobs.get(ASSEMBLER, {})
        require(controller.get('status') == 'completed' and controller.get('conclusion') == 'success'
                and assembly.get('status') == 'in_progress' and assembly.get('conclusion') is None
                and controller_start <= Q['timestamp'](controller.get('completed_at'))
                <= Q['timestamp'](assembly.get('started_at')), 'native controller did not authorize active assembly')
    artifacts=artifact_payload['artifacts']
    require(artifact_payload['total_count']==len(artifacts) and 0<len(artifacts)<=1000 and
            all(type(a.get('id')) is int and a['id']>0 for a in artifacts) and
            len({a['id'] for a in artifacts})==len(artifacts), 'incomplete native artifact inventory')
    selected={}
    for arch in sorted(R['ARCHES']):
        approved=authority['producers'][arch]
        job=jobs.get(PRODUCER_NAMES[arch], {})
        require(str(job.get('id')) == approved['job_id'] and
                job.get('status')=='completed' and job.get('conclusion')=='success' and
                started<=Q['timestamp'](job.get('started_at'))<=Q['timestamp'](job.get('completed_at'))<=controller_start,
                'native producer did not complete successfully in this attempt')
        name=f'native-producer-{arch}-{revision}-{attempt}'
        matches=[a for a in artifacts if a.get('name')==name]
        require(len(matches)==1, 'missing or ambiguous exact native artifact')
        artifact=matches[0]; origin=artifact.get('workflow_run',{})
        require(artifact['id']==int(approved['artifact_id']) and artifact.get('digest')==approved['artifact_digest'] and
                artifact.get('expired') is False and origin.get('id')==run and origin.get('head_sha')==revision and
                origin.get('repository_id')==repo_id and origin.get('head_repository_id')==repo_id and
                origin.get('head_branch')==run_record.get('head_branch') and
                Q['timestamp'](job.get('started_at'))<=Q['timestamp'](artifact.get('created_at'))<=Q['timestamp'](job.get('completed_at')) and
                type(artifact.get('size_in_bytes')) is int and 0<artifact['size_in_bytes']<=P['SOURCE_LIMIT']+R['LAYER']['LIMIT']+MAX_RECEIPT+65536,
                'native artifact differs from authenticated producer upload')
        selected[arch]=artifact
    return selected


def materialize_producers(authority, authority_digest, expected, target, run_record, job_payload,
                          artifact_payload, commit, download, *, issuing=False):
    authority_identity(authority,authority_digest,expected)
    selected=live_producer_artifacts(expected,authority,run_record,job_payload,artifact_payload,commit, issuing=issuing)
    target=Path(target)
    with private_directory(target.parent):
        target.mkdir(mode=0o700)
        try:
            with tempfile.TemporaryDirectory(prefix='podcairn-native-download-') as tmp:
                for arch,metadata in selected.items():
                    dest=target/arch; dest.mkdir(mode=0o700)
                    zip_path=Path(tmp)/('producer-'+arch+'.zip')
                    download(metadata,zip_path)
                    require(zip_path.is_file() and not zip_path.is_symlink(), 'invalid native artifact download')
                    Q['extract_members'](zip_path,metadata,{PRODUCER:(MAX_RECEIPT,dest/PRODUCER),
                        SOURCE:(P['SOURCE_LIMIT'],dest/SOURCE),LAYER:(R['LAYER']['LIMIT'],dest/LAYER)})
                    with private_directory(dest) as fd:
                        value=receipt(fd,PRODUCER,authority['producers'][arch]['producer_receipt'])
                        R['shape'](value,{'producer','layer'})
                        producer=value['producer']
                        require(all(producer.get(k)==expected[k] for k in R['CONTEXT']) and
                                producer.get('architecture')==arch and producer.get('job_id')==authority['producers'][arch]['job_id'],
                                'native artifact receipt belongs to a different producer')
                        for name in (PRODUCER,SOURCE,LAYER): (dest/name).chmod(0o400)
                        os.fsync(fd)
        except BaseException:
            shutil.rmtree(target)
            raise


def live_materialize(authority, authority_digest, expected, target):
    """Read back externally authorized uploads in the assembly job."""
    require(os.environ.get('GITHUB_ACTIONS')=='true' and os.environ.get('GITHUB_REPOSITORY')==Q['REPO'] and
            os.environ.get('GITHUB_REPOSITORY_ID')==str(Q['REPO_ID']) and os.environ.get('GITHUB_JOB')=='candidate' and
            all(os.environ.get(key)==expected[field] for key,field in (('GITHUB_RUN_ID','run_id'),
                ('GITHUB_RUN_ATTEMPT','run_attempt'),('EXPECTED_REVISION','revision'))) and
            subprocess.check_output(['git','rev-parse','HEAD'],text=True,timeout=10).strip()==expected['revision'] and
            subprocess.check_output(['git','rev-parse','HEAD^{tree}'],text=True,timeout=10).strip()==expected['tree'] and
            not subprocess.check_output(['git','status','--porcelain','--untracked-files=all'],timeout=10).strip(),
            'native controller requires trusted exact Actions checkout')
    authority_identity(authority,authority_digest,expected)
    path=f"actions/runs/{expected['run_id']}/attempts/{expected['run_attempt']}"
    run_record=Q['api'](path)
    jobs=Q['paginated'](path+'/jobs?per_page=100','jobs')
    artifacts=Q['paginated'](f"actions/runs/{expected['run_id']}/artifacts?per_page=100",'artifacts')
    commit=Q['api'](f"git/commits/{expected['revision']}")
    materialize_producers(authority, authority_digest, expected, target, run_record, jobs, artifacts, commit,
                          Q['download_artifact'])


def source_snapshot(directory, producer, arch, snapshot):
    materials = producer['materials']
    decoder = producer['files']['podcairn-ffmpeg']
    with regular(directory, SOURCE, P['SOURCE_LIMIT']) as stream, snapshot.open('xb') as out:
        digest, size = hashlib.sha256(), 0
        while block := stream.read(1024 * 1024):
            size += len(block)
            require(size <= P['SOURCE_LIMIT'], 'oversize native source snapshot')
            digest.update(block); out.write(block)
        os.fchmod(out.fileno(), 0o400)
        out.flush(); os.fsync(out.fileno())
    require('sha256:' + digest.hexdigest() == materials['corresponding_source'],
            'native source archive differs from producer receipt')
    actual, hashes = P['verify_detached_source'](snapshot, decoder[7:], arch, digest.hexdigest())
    require(actual == digest.hexdigest(), 'native source verification changed identity')
    for field, name in (('native_packages', 'debian/package-closure.json'),
                        ('linked_inputs', 'debian/linked-inputs.tsv'),
                        ('ffmpeg_source', 'ffmpeg-9.1.tar.xz')):
        require('sha256:' + hashes[name] == materials[field], 'native source material identity mismatch')


def verify_source(directory, producer, arch):
    # Verify a private bounded snapshot, not an artifact path which could be
    # replaced between identity and correspondence checks.
    with tempfile.TemporaryDirectory(prefix='podcairn-native-source-') as tmp:
        source_snapshot(directory, producer, arch, Path(tmp) / SOURCE)


def write_receipt(path, value):
    with path.open('xb') as stream:
        stream.write(R['canonical'](value))
        os.fchmod(stream.fileno(), 0o400)
        stream.flush(); os.fsync(stream.fileno())


def record_producer(producer, expected, root, source, target):
    """Record already constructed, independently identified native outputs.

    The identity map is not derived from untrusted files in the build tree.
    Actual compile, relink, role and boundary admission remain external.
    """
    require(R['OCI']['digest'](R['canonical'](producer)) == expected, 'producer differs from expected canonical bytes')
    R['shape'](producer, R['CONTEXT'] | {'architecture', 'job_id', 'materials', 'files'})
    R['context'](producer)
    arch = producer['architecture']
    require(arch in R['ARCHES'] and R['matches'](producer['job_id'], r'[1-9][0-9]{0,19}'),
            'invalid producer platform or job')
    R['shape'](producer['materials'], R['MATERIALS'])
    require(all(R['digest_id'](value) for value in producer['materials'].values()), 'invalid producer material identity')
    R['LAYER']['input_contract'](producer['files'], arch)
    target = Path(target)
    with private_directory(target.parent):
        target.mkdir(mode=0o700)
        try:
            with private_directory(source) as source_fd, private_directory(root) as root_fd, private_directory(target) as out:
                source_snapshot(source_fd, producer, arch, target / SOURCE)
                layer = R['LAYER']['assemble'](root_fd, out, producer['files'], arch)
                record = {'producer': producer, 'layer': layer}
                write_receipt(target / PRODUCER, record)
                os.fsync(out)
        except BaseException:
            shutil.rmtree(target)
            raise
    return record


@contextmanager
def producer_inputs(control, root, authority):
    control_identity(control)
    producers, layers, streams, directories = {}, {}, {}, {}
    with ExitStack() as stack:
        fd = stack.enter_context(private_directory(root))
        R['LAYER']['inventory'](fd, R['ARCHES'])
        for arch in sorted(R['ARCHES']):
            directory = stack.enter_context(private_directory(arch, parent=fd))
            directories[arch] = directory
            R['LAYER']['inventory'](directory, {PRODUCER, SOURCE, LAYER})
            record = receipt(directory, PRODUCER, control['producer_receipts'][arch])
            R['shape'](record, {'producer', 'layer'})
            producers[arch], layers[arch] = record['producer'], record['layer']
            require(producers[arch].get('job_id')==authority['producers'][arch]['job_id'],
                    'native producer job differs from authenticated controller')
        R['contract'](control['assembly'], producers, layers)
        for arch, directory in directories.items():
            verify_source(directory, producers[arch], arch)
            streams[arch] = stack.enter_context(regular(directory, LAYER, R['LAYER']['LIMIT']))
            require(os.fstat(streams[arch].fileno()).st_size == layers[arch]['size'], 'producer layer size differs')
        yield producers, layers, streams


def assemble(control, control_digest, root, target, *, authority, authority_digest, expected):
    """Produce both-platform OCI archive and its externally bound identity receipt."""
    require(R['OCI']['digest'](R['canonical'](control)) == control_digest, 'control differs from expected canonical bytes')
    authorize(control, authority, authority_digest, expected)
    target = Path(target)
    with private_directory(target.parent):
        target.mkdir(mode=0o700)
        try:
            with producer_inputs(control, root, authority) as (producers, layers, streams), private_directory(target) as out:
                observed = R['assemble'](out, control['assembly'], producers, layers, streams)
                value = {**observed, 'control': control_digest, 'authority': authority_digest,
                         'producer_receipts': control['producer_receipts']}
                write_receipt(target / CANDIDATE, value)
                os.fsync(out)
        except BaseException:
            shutil.rmtree(target)
            raise
    return value


def consumer(control, control_digest, root, candidate, candidate_digest, target, arch, tag, *,
             authority, authority_digest, expected):
    """Recheck source and exact OCI bytes before preparing a local load wrapper."""
    require(R['OCI']['digest'](R['canonical'](control)) == control_digest, 'control differs from expected canonical bytes')
    authorize(control, authority, authority_digest, expected)
    created = False
    try:
        with private_directory(candidate) as fd:
            R['LAYER']['inventory'](fd, {CANDIDATE, R['OUTPUT']})
            value = receipt(fd, CANDIDATE, candidate_digest)
            R['shape'](value, {'index', 'archive', 'size', 'control', 'authority', 'producer_receipts'})
            require(type(value['size']) is int and 0 < value['size'] <= R['LIMIT']
                    and R['digest_id'](value['index']) and R['digest_id'](value['archive']), 'invalid candidate archive identity')
            require(value['control'] == control_digest and value['authority']==authority_digest and
                    value['producer_receipts'] == control['producer_receipts'],
                    'candidate differs from externally bound attempt')
            with producer_inputs(control, root, authority) as (producers, layers, streams):
                for name in sorted(producers):
                    layer = layers[name]
                    require(R['LAYER']['verify_layer'](streams[name], producers[name]['files'], name,
                            layer['digest'], layer['diff_id']) == layer, 'producer layer differs from receipt')
                with regular(fd, R['OUTPUT'], R['LIMIT']) as image:
                    require(os.fstat(image.fileno()).st_size == value['size'], 'candidate archive size differs')
                    observed = R['materialize_consumer'](image, control['assembly'], producers, layers,
                                value['index'], value['archive'], target, arch, tag)
                    created = True
    except BaseException:
        if created:
            shutil.rmtree(target)
        raise
    return observed


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='operation', required=True)
    record = sub.add_parser('record')
    record.add_argument('identity', type=Path); record.add_argument('identity_digest')
    record.add_argument('root', type=Path); record.add_argument('source', type=Path)
    record.add_argument('output', type=Path)
    build = sub.add_parser('assemble')
    read = sub.add_parser('consumer')
    fetch = sub.add_parser('materialize')
    fetch.add_argument('output', type=Path)
    for command in (build, read):
        command.add_argument('control', type=Path); command.add_argument('control_digest')
        command.add_argument('producers', type=Path); command.add_argument('output', type=Path)
    for command in (build,read,fetch):
        command.add_argument('--authority', type=Path, required=True)
        command.add_argument('--authority-digest', required=True)
        for field in sorted(R['CONTEXT']):
            command.add_argument('--expected-'+field.replace('_','-'), required=True)
    read.add_argument('candidate', type=Path); read.add_argument('candidate_digest')
    read.add_argument('architecture', choices=sorted(R['ARCHES'])); read.add_argument('load_tag')
    args = parser.parse_args()
    if args.operation == 'record':
        with private_directory(args.identity.parent) as fd:
            producer = receipt(fd, args.identity.name, args.identity_digest)
        value = record_producer(producer, args.identity_digest, args.root, args.source, args.output)
    elif args.operation == 'materialize':
        with private_directory(args.authority.parent) as fd:
            authority = receipt(fd, args.authority.name, args.authority_digest)
        expected = {k:getattr(args,'expected_'+k) for k in R['CONTEXT']}
        live_materialize(authority,args.authority_digest,expected,args.output)
        return
    else:
        with private_directory(args.control.parent) as fd:
            control = receipt(fd, args.control.name, args.control_digest)
        with private_directory(args.authority.parent) as fd:
            authority = receipt(fd, args.authority.name, args.authority_digest)
        expected = {k:getattr(args,'expected_'+k) for k in R['CONTEXT']}
        authorization = {'authority':authority, 'authority_digest':args.authority_digest, 'expected':expected}
        if args.operation == 'assemble':
            value = assemble(control, args.control_digest, args.producers, args.output, **authorization)
        else:
            value = consumer(control, args.control_digest, args.producers, args.candidate,
                             args.candidate_digest, args.output, args.architecture, args.load_tag, **authorization)
    print(R['canonical'](value).decode('ascii'))


if __name__ == '__main__':
    main()
