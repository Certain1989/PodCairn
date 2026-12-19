#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Refresh exact main's last qualified native and runtime security scope."""
import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import runpy
import secrets
import subprocess
import sys
import tarfile
from datetime import datetime, timedelta, timezone

HERE = Path(__file__).resolve().parent
Q = runpy.run_path(str(HERE/'prepare-release.py'))
N = runpy.run_path(str(HERE/'native-qualify.py'))
A = runpy.run_path(str(HERE/'native-role-advisories.py'))
S = runpy.run_path(str(HERE/'release-sbom.py'))
MODE = runpy.run_path(str(HERE/'qualification-mode.py'))
W = N['W']
require = Q['require']
ARCHES = ('amd64', 'arm64')


def last_full(revision, now, get=Q['api'], jobs=Q['paginated'], classify=MODE['classify']):
    runs = get('actions/workflows/validate.yaml/runs?branch=main&status=success&per_page=100')['workflow_runs']
    require(type(runs) is list and 0 < len(runs) <= 100, 'no bounded exact-main validation history')
    for run in sorted(runs, key=lambda row: Q['timestamp'](row['updated_at']), reverse=True):
        previous = run['head_sha']
        require(re.fullmatch(r'[0-9a-f]{40}', previous), 'invalid historical qualification revision')
        age = now-Q['timestamp'](run['updated_at'])
        if age < timedelta(0) or age >= timedelta(days=35):
            continue
        if previous != revision and classify('push', previous, revision) != 'documentation':
            continue
        origin, attempt = str(run['id']), str(run['run_attempt'])
        require(all(re.fullmatch(r'[1-9][0-9]{0,19}', value) for value in (origin, attempt)),
                'invalid historical qualification attempt')
        Q['validate_run'](run, previous, origin, attempt)
        route = f'actions/runs/{origin}/attempts/{attempt}'
        live = get(route)
        inventory = jobs(route+'/jobs?per_page=100', 'jobs')
        completed = {row['name']: row['conclusion'] for row in inventory['jobs']}
        # Weekly and documentation-only success cannot identify a full candidate.
        if completed.get('deep') == 'skipped' or 'classify-security' in completed:
            continue
        Q['validate_jobs'](inventory, previous, origin, attempt, live)
        return previous, origin, attempt, Q['timestamp'](live['updated_at'])
    raise Q['PreflightError']('no retained full exact-main qualification applies to this revision')



def context(revision, env):
    require(env.get('GITHUB_ACTIONS') == 'true' and env.get('GITHUB_REPOSITORY') == Q['REPO']
            and env.get('GITHUB_REPOSITORY_ID') == str(Q['REPO_ID']) and env.get('GITHUB_REF') == 'refs/heads/main'
            and env.get('GITHUB_SHA') == revision and env.get('GITHUB_WORKFLOW_SHA') == revision
            and env.get('GITHUB_JOB') == 'weekly-security' and env.get('GITHUB_EVENT_NAME') == 'schedule'
            and env.get('GITHUB_EVENT_SCHEDULE') == '17 5 * * 1', 'invalid weekly evidence context')
    require(subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True, timeout=10).strip() == revision,
            'weekly evidence checkout differs')


def stage(revision, work):
    previous, run, attempt, finished = last_full(revision, datetime.now(timezone.utc))
    artifacts = Q['paginated'](f'actions/runs/{run}/artifacts?per_page=100', 'artifacts')
    work.mkdir(mode=0o700)
    Q['stage_candidate'](work, artifacts, previous, run, attempt)
    Q['stage_sources'](work, artifacts, previous, run, attempt)
    member = 'build-runtime-advisories.json'
    Q['exact_artifact'](artifacts['artifacts'], previous, run, f'build-runtime-advisories-{previous}-{attempt}',
                   1024*1024, work/'vendor.zip', {member: (1024*1024, work/member)})
    for arch in ARCHES:
        Q['exact_artifact'](artifacts['artifacts'], previous, run, f'native-build-evidence-{arch}-{previous}-{attempt}',
                       6*1024*1024, work/'build.zip',
                       {'native-build.json': (2*1024*1024, work/f'{arch}-build.json'),
                        'normal-native-plan.json': (4*1024*1024, work/f'{arch}-plan.json')})
    N['H']['write_receipt'](work/'scope.json', {'revision': previous, 'run_id': run, 'run_attempt': attempt,
                                                'qualified_at': finished.isoformat()})


def compare_vendor(old, current, previous, revision, now):
    require((old['revision'], old['run_id'], old['run_attempt']) == previous
            and (current['revision'], current['run_id'], current['run_attempt'])
            == (revision, os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT']),
            'mixed build runtime advisory observations')
    retrieved = datetime.fromisoformat(current['retrieved'])
    require(timedelta(0) <= now-retrieved <= timedelta(hours=24)
            and old['vendors'].keys() == current['vendors'].keys() == set(A['REPOS'])
            and old['vendors'] == current['vendors'], 'build runtime vendor scope changed or missing; require triage')
    A['check_review'](current['vendors'], json.loads(A['REVIEW'].read_bytes()), now)


def scan_platform(work, image, index, revision, arch, runtime, scanner, database, expected):
    inspect = runpy.run_path(str(HERE/'inspect-oci.py'))['inspect']
    tag = 'podcairn:qualification-'+secrets.token_hex(4)
    code, _ = runtime.command(['/usr/bin/docker', 'image', 'inspect', tag], check=False)
    require(code != 0, 'unexpected existing weekly scan tag')
    wrapper = work/f'{arch}-load.tar'
    inspect(image, index, revision, HERE.parent, arch=arch, output=wrapper,
            origin='https://github.com/'+Q['REPO'], load_tag=tag)
    binary = work/f'{arch}-podcairn'
    with tarfile.open(wrapper) as envelope:
        with envelope.extractfile('layer-0.tar') as layer, tarfile.open(fileobj=io.BytesIO(layer.read())) as root:
            data = root.extractfile('podcairn').read()
    require(hashlib.sha256(data).hexdigest() == expected['binary_sha256'], 'weekly Go scan binary differs')
    binary.write_bytes(data)
    env = {**os.environ, 'GOPROXY': 'off'}
    scan = runpy.run_path(str(HERE/'go-vulndb.py'))['scan']
    scan(database, scanner, ['-mode=binary', str(binary)])
    fresh_go = N['read'](database/'scan.json', 16384)
    require(fresh_go['relevant_sha256'] == expected['go_relevant_sha256']
            and fresh_go['module_scope'] == expected['go_module_scope'],
            'linked Go advisory scope changed; require fresh native qualification')
    (database/'scan.json').unlink()
    with tarfile.open(wrapper) as envelope, envelope.extractfile('layer-0.tar') as layer:
        diff_id = 'sha256:' + hashlib.file_digest(layer, 'sha256').hexdigest()
    store = W['image_store'](W['decode'](runtime.docker('info', '--format', '{{json .}}')))
    config_digest, config = W['LOADED']['archive_config'](wrapper)
    require(config_digest == expected['runtime_config'] and config.get('rootfs', {}).get('diff_ids') == [diff_id],
            'weekly image scan config differs')
    loaded = None
    try:
        runtime.docker('load', '--input', str(wrapper), timeout=120)
        try:
            loaded = W['LOADED']['bind'](runtime.inspect('image', tag), config_digest, config, arch, store)
        except ValueError:
            raise ValueError('weekly image scan config differs') from None
        subprocess.run(['bash', 'tools/native-trivy.sh', 'amd64', tag, loaded, str(binary),
                        str(work/f'{arch}-scan')], env=env, check=True, timeout=720)
    finally:
        removed = W['remove_own_tag'](runtime, tag, loaded)
        require(removed is not False or loaded is None, 'weekly scan tag no longer names the verified image')


def refresh(revision, work, current_source, current_vendor, scanner):
    require('GH_TOKEN' not in os.environ and 'GITHUB_TOKEN' not in os.environ, 'weekly scanner needs no API token')
    scope = N['read'](work/'scope.json')
    previous = tuple(scope[key] for key in ('revision', 'run_id', 'run_attempt'))
    age = datetime.fromisoformat(scope['qualified_at'])
    now = datetime.now(timezone.utc)
    require(timedelta(0) <= now-age < timedelta(days=35), 'expired exact-main security scope')
    compare_vendor(N['read'](work/'build-runtime-advisories.json'), N['read'](current_vendor), previous, revision, now)
    current = (revision, os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT'])
    native = N['FFMPEG']
    native['check_source'](current_source, *current)
    initial = native['read_json'](work/'sources/runtime/native-advisories.json')
    refreshed = native['read_json'](current_source/'native-advisories.json')
    security = native['security']
    components = security.identities()
    require(security.observation_projection(initial['observations'], components)
            == security.observation_projection(refreshed['observations'], components),
            'native source advisory scope changed; require fresh native qualification')
    debian = N['DEBIAN']
    debian['fetch'](work/'debian-tracker')
    tracker = debian['load_tracker'](work/'debian-tracker')
    image = work/'podcairn.oci.tar'
    archive = N['digest'](image)[7:]
    first = N['read'](work/'scans/amd64.json', 16384)
    index = first['index']
    with (work/'inspection.txt').open('x') as out:
        subprocess.run([sys.executable, '-B', 'tools/inspect-oci.py', str(image), index, previous[0],
                        '--origin', 'https://github.com/'+Q['REPO']], stdout=out, check=True, timeout=120)
    S['check'](work/'scans', work/'inspection.txt', work/'sboms')
    database = work/'go-db'
    runpy.run_path(str(HERE/'go-vulndb.py'))['fetch'](database)
    runtime = N['W']['LocalRuntime'](work)
    require(N['W']['maintained_runtime'](runtime.observe('amd64')), 'weekly scanner runtime is unmaintained')
    for arch in ARCHES:
        scan = N['read'](work/'scans'/f'{arch}.json', 16384)
        expected = S['identity'](work/'scans'/f'{arch}.json', work/'inspection.txt', arch)
        build = N['read'](work/f'{arch}-build.json', 2*1024*1024)
        require((build['revision'], build['run_id'], build['run_attempt']) == previous
                and build['architecture'] == arch and build['status'] == 'observed'
                and N['W']['maintained_runtime'](build['runtime']) and build['image_cleanup']
                and build['installation']['status'] == 'built'
                and expected['revision'] == previous[0] and expected['run_id'] == previous[1]
                and expected['run_attempt'] == previous[2] and expected['archive_sha256'] == archive
                and expected['index'] == index and 'corresponding_source' in expected,
                'historical actual build and security scope differs')
        evidence = N['read'](work/'sboms'/f'{arch}-native-evidence.json')
        Q['check_fixed_source'](work, evidence, arch, *previous, compare_ffmpeg_inputs=True,
                                current_tracker=tracker, qualified_at=age)
        scan_platform(work, image, index, previous[0], arch, runtime, scanner, database,
                      {**expected, **{key: scan[key] for key in ('binary_sha256', 'go_relevant_sha256', 'go_module_scope')}})
    print('Refreshed vendor, source and shipped security evidence for qualified revision', previous[0])


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('revision')
    parser.add_argument('work', type=Path)
    modes = parser.add_subparsers(dest='operation', required=True)
    modes.add_parser('stage')
    current = modes.add_parser('refresh')
    for key in ('source', 'vendor', 'scanner'):
        current.add_argument(key, type=Path)
    args = parser.parse_args()
    try:
        context(args.revision, os.environ)
        if args.operation == 'stage':
            stage(args.revision, args.work)
        else:
            refresh(args.revision, args.work, args.source, args.vendor, args.scanner)
    except Q['PreflightError'] as error:
        raise SystemExit(str(error)) from None
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError) as error:
        raise SystemExit(f'Weekly security qualification failed ({type(error).__name__})') from None
