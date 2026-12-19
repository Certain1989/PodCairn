#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Assemble the fixed native OCI from a separately authorized Actions attempt."""
import argparse
import hashlib
import os
from pathlib import Path
import runpy
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
H = runpy.run_path(str(HERE/'runtime-handoff.py'))
R, Q = H['R'], H['Q']
require = H['require']


def digest(value):
    return R['OCI']['digest'](R['canonical'](value))


def context(revision):
    head = subprocess.check_output(['/usr/bin/git', 'rev-parse', 'HEAD'], text=True, timeout=10).strip()
    tree = subprocess.check_output(['/usr/bin/git', 'rev-parse', 'HEAD^{tree}'], text=True, timeout=10).strip()
    require(head == revision and os.environ.get('GITHUB_JOB') == H['ASSEMBLER'],
            'assembly requires exact checkout and designated job')
    expected = {'revision': revision, 'tree': tree, 'run_id': os.environ['GITHUB_RUN_ID'],
                'run_attempt': os.environ['GITHUB_RUN_ATTEMPT']}
    R['context'](expected)
    return expected


def run(args):
    expected = context(args.revision)
    with H['private_directory'](args.authority.parent) as directory:
        authority = H['receipt'](directory, args.authority.name, args.authority_digest)
    jobs = Q['paginated'](f"actions/runs/{expected['run_id']}/attempts/{expected['run_attempt']}/jobs?per_page=100", 'jobs')
    candidates = [job for job in jobs['jobs'] if job['name'] == H['ASSEMBLER'] and job['status'] == 'in_progress'
                  and job['head_sha'] == args.revision and str(job['run_id']) == expected['run_id']
                  and str(job['run_attempt']) == expected['run_attempt']]
    require(len(candidates) == 1, 'cannot bind active assembly to exact Actions job')
    tools = {}
    for filename in ('runtime-oci.py', 'runtime-layer.py', 'runtime-handoff.py', 'native-assembly.py'):
        with (HERE/filename).open('rb') as stream:
            tools[filename] = 'sha256:' + hashlib.file_digest(stream, 'sha256').hexdigest()
    control = {'assembly': {**expected, 'job_id': str(candidates[0]['id']),
                            'origin': 'https://github.com/'+Q['REPO'],
                            'version': (HERE.parent/'pkg/podcairn/VERSION').read_text(encoding='ascii').strip(),
                            'tools': digest(tools)},
               'producer_receipts': {arch: entry['producer_receipt'] for arch, entry in authority['producers'].items()}}
    with tempfile.TemporaryDirectory(prefix='podcairn-native-assembly-') as staged:
        downloads = Path(staged)/'downloads'
        H['live_materialize'](authority, args.authority_digest, expected, downloads)
        value = H['assemble'](control, digest(control), downloads, args.output, authority=authority,
                              authority_digest=args.authority_digest, expected=expected)
    with Path(os.environ['GITHUB_OUTPUT']).open('a', encoding='ascii') as out:
        print(f"revision={args.revision}\nindex={value['index']}\narchive-sha256={value['archive'][7:]}", file=out)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('revision')
    parser.add_argument('authority', type=Path)
    parser.add_argument('authority_digest')
    parser.add_argument('output', type=Path)
    run(parser.parse_args())


if __name__ == '__main__':
    main()
