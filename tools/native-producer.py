#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Drive the offline compiler, source verification and separate recipient rebuild."""
import hashlib
import io
import json
from pathlib import Path
import runpy
import resource
import subprocess
import tarfile

HERE = Path(__file__).resolve().parent
REPO = HERE.parent
MATERIAL = runpy.run_path(str(HERE/'native-material.py'))
COMPILER = runpy.run_path(str(HERE/'native-compiler.py'))
SDK = runpy.run_path(str(HERE/'native-go-sdk.py'))
ROOT = COMPILER['ROOT']
PLAN = MATERIAL['PLAN']
PROOF = MATERIAL['PROOF']
require = MATERIAL['require']


def project_tree(runtime, destination, expected):
    def git(*args):
        return runtime.command(['/usr/bin/git', '-C', str(REPO), *args], limit=96*1024*1024)[1]
    require(git('rev-parse', 'HEAD').decode().strip() == expected['revision'] and
            git('rev-parse', 'HEAD^{tree}').decode().strip() == expected['tree'],
            'compiler source differs from exact requested revision')
    raw = git('archive', '--format=tar', expected['revision'])
    destination.mkdir(mode=0o755)
    with tarfile.open(fileobj=io.BytesIO(raw), mode='r:') as archive:
        members = archive.getmembers()
        require(0 < len(members) <= 16_000 and all(row.isfile() or row.isdir() for row in members),
                'unsupported compiler source member')
        archive.extractall(destination, members=members, filter='data')

    return 'sha256:' + hashlib.sha256(raw).hexdigest()

def stage_inputs(runtime, work, arch, context, ffmpeg):
    repository, source = work/'repository', work/'ffmpeg'
    project = project_tree(runtime, repository, context)
    source.mkdir(mode=0o755)
    for name, digest in PROOF['VERIFY']['SOURCE'].items():
        MATERIAL['copy_regular'](ffmpeg/name, source/name, 0o444)
        require(PROOF['VERIFY']['sha'](PROOF['regular'](source/name)) == digest,
                'FFmpeg build material does not match the reviewed source')
    sdk_dir = work/'sdk'
    sdk = SDK['acquire'](sdk_dir, arch)
    modules = work/'modules'
    modules.mkdir(mode=0o755)
    go = sdk_dir/'go/bin/go'
    env = {'PATH': '/usr/bin:/bin', 'LC_ALL': 'C', 'HOME': runtime.env['HOME'], 'GOTOOLCHAIN': 'local',
           'GOENV': 'off', 'GOWORK': 'off', 'GOFLAGS': '-mod=readonly', 'GOMODCACHE': str(modules),
           'GOCACHE': str(work/'go-cache'), 'GOPROXY': 'https://proxy.golang.org', 'GOSUMDB': 'sum.golang.org'}
    for operation in ('download', 'verify'):
        # The exact project source and go.sum are mounted read-only in the
        # compiler. The acquisition process has only public module settings.
        def bounds():
            limit = 1024 * 1024
            resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
            # Module ZIPs can exceed the diagnostic log allowance. Cap the
            # private command transcript separately after the download.
            resource.setrlimit(resource.RLIMIT_FSIZE, (128*limit, 128*limit))
        with (work/f'go-mod-{operation}.log').open('xb') as log:
            result = subprocess.run([str(go), 'mod', operation], cwd=repository, env=env, stdin=subprocess.DEVNULL,
                                    stdout=log, stderr=subprocess.STDOUT, timeout=300, preexec_fn=bounds)
            require(log.tell() <= 1024*1024, 'Go module diagnostic log exceeds bound')
        require(result.returncode == 0, 'locked Go module preparation failed')
        env['GOPROXY'] = 'off'
    hashes = {name: hashlib.sha256((repository/name).read_bytes()).hexdigest() for name in ('go.mod', 'go.sum')}
    return {'/repository': repository, '/ffmpeg': source, '/sdk': sdk_dir/'go', '/modules': modules}, sdk, hashes, project


def assemble_material(compiled, plan, inputs, sources, work):
    snapshots = work/'snapshot-inputs'
    PLAN['I']['materialize'](PLAN['P']['N']['LOCK'], plan['architecture'], snapshots)
    material = compiled/'corresponding-source'
    closure = MATERIAL['source_tree'](compiled, plan, inputs['/ffmpeg'], sources, material, snapshots)
    with (work/'native-closure.json').open('x') as out:
        json.dump(closure, out, sort_keys=True, indent=2)
        out.write('\n')
    return material, closure


def produce(runtime, arch, base, plan, spec, mirror, indexes, base_status, context, ffmpeg,
            work, output, receipt, *, write_control):
    receipt['producer_phase'] = 'build-inputs'
    inputs, sdk, modules, project = stage_inputs(runtime, work, arch, context, ffmpeg)
    sources = work/'debian-sources'
    receipt['producer_phase'] = 'linked-source-inputs'
    PLAN['acquire_linked_sources'](plan, spec, sources)
    recipient_work = work/'recipient-inputs'
    recipient_work.mkdir(mode=0o700)
    receipt['producer_phase'] = 'recipient-inputs'
    recipient, config, verified, recipient_spec = PLAN['prepare'](
        indexes, base_status, arch, context, recipient_work, 'recipient')
    recipient_mirror, recipient['acquisition'] = PLAN['acquire_transaction'](
        recipient, config, verified, recipient_spec, recipient_work)
    output.mkdir(mode=0o700)
    compiled = output/'compiled'
    install = {'runtime_driver': receipt['runtime_driver'], 'snapshot_cleanup': False}
    receipt.update({'go_sdk': sdk, 'go_module_locks': modules, 'source_tree': project, 'build_installation': install,
                    'admission': 'not-qualified'})
    receipt['producer_phase'] = 'build'
    receipt['compiler'] = {}
    with ROOT['prepare'](runtime, arch, base, mirror, plan, spec, PLAN['I']['SUITES'], work, install,
                         write_control=write_control) as image:
        receipt['compiler_outputs'] = COMPILER['compile_outputs'](runtime, arch, image, 'build', inputs, compiled, receipt['compiler'])
    receipt['producer_phase'] = 'verify-native-source'
    material, closure = assemble_material(compiled, plan, inputs, sources, work)
    source = output/'ffmpeg-source.tar.gz'
    PROOF['verify'](compiled, closure, arch, source)
    receipt['runtime_inputs'] = MATERIAL['runtime_tree'](compiled, output/'root', arch)
    with source.open('rb') as archive:
        receipt['source_archive_sha256'] = hashlib.file_digest(archive, 'sha256').hexdigest()
    receipt['original_source_and_runtime'] = 'verified'
    recipient_record = {'runtime_driver': receipt['runtime_driver'], 'snapshot_cleanup': False}
    receipt['producer_phase'] = 'recipient'
    receipt['recipient_installation'] = recipient_record
    receipt['recipient_compiler'] = {}
    with ROOT['prepare'](runtime, arch, base, recipient_mirror, recipient, recipient_spec, PLAN['I']['SUITES'],
                         recipient_work, recipient_record, write_control=write_control) as image:
        recipient_inputs = {'/repository': inputs['/repository'], '/material': material, '/debian-sources': sources}
        receipt['recipient_outputs'] = COMPILER['compile_outputs'](
            runtime, arch, image, 'relink', recipient_inputs, compiled/'relink', receipt['recipient_compiler'])
    receipt['producer_phase'] = 'verify-recipient-relink'
    PROOF['verify_relink'](compiled, closure, arch)
    receipt['status'] = 'built'
