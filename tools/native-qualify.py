#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Qualify the exact locally built scratch filesystem and native sources."""
import argparse
import contextlib
import hashlib
import os
from pathlib import Path
import runpy
import secrets
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
REPO = HERE.parent
H = runpy.run_path(str(HERE/'runtime-handoff.py'))
R, Q = H['R'], H['Q']
W = runpy.run_path(str(HERE/'normal-build-workspace.py'))
DEBIAN = runpy.run_path(str(HERE/'debian-security.py'))
FFMPEG = runpy.run_path(str(HERE/'decoder/native-evidence.py'))
require = H['require']


def digest(path):
    with path.open('rb') as stream:
        return 'sha256:' + hashlib.file_digest(stream, 'sha256').hexdigest()


def read(path, limit=1024*1024):
    return R['OCI']['decode'](DEBIAN['read'](path, limit))


def workspace_identity(arch, revision, receipt):
    context = {key: receipt[key] for key in R['CONTEXT']}
    R['context'](context)
    require(receipt['architecture'] == arch and context['revision'] == revision
            and context['run_id'] == os.environ.get('GITHUB_RUN_ID')
            and context['run_attempt'] == os.environ.get('GITHUB_RUN_ATTEMPT')
            and receipt['status'] == 'observed' and receipt['teardown'] and receipt['image_cleanup']
            and receipt['runtime'].get('maintained_branch') is True
            and receipt['installation']['status'] == 'built' and receipt['installation']['admission'] == 'not-qualified'
            and all(receipt['installation'][role]['configured_controls']
                    and receipt['installation'][role]['effective_controls']
                    and receipt['installation'][role]['snapshot_cleanup']
                    and receipt['installation'][role]['container_cleanup']
                    for role in ('build_installation', 'recipient_installation')),
            'native workspace did not complete exact controlled construction')
    return context


@contextlib.contextmanager
def local_runtime(root, pins, arch, context, workspace):
    runtime = W['LocalRuntime'](workspace)
    stage = workspace/'layer'
    stage.mkdir(mode=0o700)
    with H['private_directory'](root) as source, H['private_directory'](stage) as target:
        layer = R['LAYER']['assemble'](source, target, pins, arch)
    version = (REPO/'pkg/podcairn/VERSION').read_text(encoding='ascii').strip()
    config = R['canonical'](R['image_config']({**context, 'version': version}, arch, layer))
    tag = 'podcairn:qualification-' + secrets.token_hex(4)
    code, _ = runtime.command(['/usr/bin/docker', 'image', 'inspect', tag], check=False)
    require(code != 0, 'unexpected existing native runtime tag')
    wrapper = workspace/'load.tar'
    with (stage/H['LAYER']).open('rb') as stream:
        image_id = R['write_load_wrapper'](stream, config, layer['diff_id'], wrapper, tag)
    store = W['image_store'](W['decode'](runtime.docker('info', '--format', '{{json .}}')))
    loaded = None
    try:
        runtime.docker('load', '--input', str(wrapper), timeout=120)
        wanted = R['image_config']({**context, 'version': version}, arch, layer)
        # Bind platform, layers and the complete config under either image store;
        # every later container and scan uses only the immutable bound ID.
        try:
            loaded = W['LOADED']['bind'](runtime.inspect('image', tag), image_id, wanted, arch, store)
        except ValueError as error:
            raise ValueError(f'loaded scratch image differs from the verified native bytes ({error})') from None
        result = runtime.docker('run', '--rm', '--pull', 'never', '--network', 'none', '--read-only',
                                '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges', loaded, '--version',
                                timeout=25)
        require(result.decode('ascii').strip() == 'PodCairn ' + version, 'native application version smoke failed')
        yield runtime, tag, image_id, loaded, layer
    finally:
        removed = W['remove_own_tag'](runtime, tag, loaded)
        require(removed is not False or loaded is None, 'native smoke tag no longer names the verified image')
        if removed is not False:
            require(not runtime.docker('image', 'ls', '--filter', 'reference='+tag, '--format', '{{.ID}}').strip(),
                    'native smoke image cleanup failed')


def test_runtime(arch, revision, build, native_receipt, target, scans):
    native = read(native_receipt)
    context = workspace_identity(arch, revision, native)
    pins = native['installation']['runtime_inputs']
    with tempfile.TemporaryDirectory(prefix='podcairn-native-smoke-', dir=os.environ['RUNNER_TEMP']) as temp:
        stage = Path(temp)
        with local_runtime(build/'root', pins, arch, context, stage) as (runtime, tag, image_id, ref, layer):
            env = {key: os.environ[key] for key in ('PATH', 'RUNNER_TEMP', 'HOME', 'GOMODCACHE', 'GOCACHE')
                   if key in os.environ}
            env.update(GOTOOLCHAIN='local', GOWORK='off', GOFLAGS='-mod=readonly', LC_ALL='C')
            subprocess.run(['bash', 'tools/decoder/qualify-decoder.sh', ref, str(build/'compiled')],
                           env=env, cwd=REPO, check=True, timeout=600)
            subprocess.run(['bash', 'tools/decoder/qualify-recipient.sh', str(build/'compiled')],
                           env=env, cwd=REPO, check=True, timeout=300)
            subprocess.run(['bash', 'tools/native-trivy.sh', arch, tag, ref, str(build/'root/podcairn'),
                            str(scans)], env=env, cwd=REPO, check=True, timeout=600)
            cid = runtime.docker('create', '--pull', 'never', '--network', 'none', '--read-only',
                                 '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges', ref).decode().strip()
            require(W['ID'].fullmatch(cid), 'invalid scratch inventory container')
            try:
                raw = runtime.docker('export', cid, timeout=90, limit=R['LAYER']['LIMIT'])
            finally:
                runtime.docker('rm', cid)
            archive = stage/'scratch.tar'
            archive.write_bytes(raw)
            inventory = DEBIAN['runtime_inventory'](archive, image_id, build/'root/podcairn', build/'root/podcairn-ffmpeg')
            value = {**context, 'architecture': arch, 'image': image_id, 'image_reference': ref, 'layer': layer, 'inventory': inventory,
                     'workspace': digest(native_receipt), 'runtime_controls': 'passed',
                     'scan_report': digest(scans/'runtime-vulns.json'),
                     'scan_database': digest(scans/'database.json'), 'sbom': digest(scans/'runtime.cdx.json')}
    H['write_receipt'](target, value)


def native_sbom(arch, decoder, source, linked, closure):
    packages, _ = DEBIAN['identities'](closure, arch, 'native')
    components = {}
    for line in linked.splitlines():
        sha, path, package, platform, version, name, source_version = line.split('\t')
        require(packages[(package.split(':')[0], platform)] == (version, name, source_version),
                'SBOM gathered an unverified linked input')
        row = components.setdefault(name, {'type': 'library', 'name': name, 'version': source_version,
                                          'bom-ref': f'debian:{arch}:{name}:{source_version}', 'properties': []})
        require(row['version'] == source_version, 'mixed source versions in native SBOM')
        row['properties'].append({'name': 'podcairn:linked-input',
                                  'value': f'{path} {package}={version} sha256:{sha}'})
    require(components, 'native linked SBOM has no components')
    ref = f'podcairn:{arch}:ffmpeg'
    return {'bomFormat': 'CycloneDX', 'specVersion': '1.6', 'version': 1,
            'metadata': {'component': {'type': 'application', 'bom-ref': ref, 'name': 'FFmpeg (confined CLI)',
                'version': '9.1', 'hashes': [{'alg': 'SHA-256', 'content': decoder[7:]}],
                'licenses': [{'expression': 'LGPL-2.1-or-later'}],
                'properties': [{'name': 'podcairn:corresponding-source', 'value': source}]}},
            'components': list(components.values()),
            'dependencies': [{'ref': ref, 'dependsOn': [row['bom-ref'] for row in components.values()]},
                             *[{'ref': row['bom-ref'], 'dependsOn': []} for row in components.values()]]}


def verify_linked(arch, revision, build, native_receipt, runtime_file, tracker_dir, source_dir, output):
    native = read(native_receipt)
    context = workspace_identity(arch, revision, native)
    runtime = read(runtime_file)
    require(all(runtime[key] == context[key] for key in context) and runtime['architecture'] == arch
            and runtime['workspace'] == digest(native_receipt) and runtime['runtime_controls'] == 'passed',
            'runtime qualification differs from native construction')
    tracker, retrieval = DEBIAN['load_tracker'](tracker_dir)
    compiled = build/'compiled'
    source = compiled/'corresponding-source'
    closure = DEBIAN['read'](source/'debian/package-closure.json', DEBIAN['CLOSURE_LIMIT'])
    linked = DEBIAN['read'](compiled/'linked-inputs.tsv', DEBIAN['CLOSURE_LIMIT']).decode('ascii')
    report = DEBIAN['assess'](closure, tracker, retrieval, arch, 'native', linked)
    reviewed = DEBIAN['actual_linked_review'](compiled, closure, linked, report, tracker, runtime['inventory'])
    record = FFMPEG['read_json'](source_dir/'native-source-record.json')
    scan = FFMPEG['read_json'](source_dir/'native-advisories.json')
    FFMPEG['check_source'](source_dir, revision, context['run_id'], context['run_attempt'])
    ffmpeg = FFMPEG['final_advisories'](
        scan, arch, {name: (source/name).read_bytes() for name in ('config_components.h', 'ffmpeg-link.map')},
        record, {'decoder_sha256': digest(compiled/'podcairn-ffmpeg')[7:],
                 'source_sha256': digest(build/'ffmpeg-source.tar.gz')[7:]})
    decoder_sha = digest(compiled/'podcairn-ffmpeg')
    source_sha = digest(build/'ffmpeg-source.tar.gz')
    value = {**context, 'format': 'fixed-native-v1', 'architecture': arch,
             'runtime': digest(runtime_file), 'workspace': digest(native_receipt),
             'ffmpeg_advisory_record': record, 'decoder_sha256': decoder_sha, 'source_sha256': source_sha,
             'native_root': native['installation']['build_installation']['prepared']['image'],
             'runtime_image': runtime['image'], 'debian_linked': reviewed,
             'debian_advisory_scope': digest_record(report['components']), 'ffmpeg': ffmpeg,
             'sbom': native_sbom(arch, decoder_sha, source_sha, linked, R['OCI']['decode'](closure))}
    H['write_receipt'](output, value)
    review_diagnostic(arch, reviewed, report, runtime, source, ffmpeg['unresolved'], tracker)
    require(reviewed['unresolved'] == 0 and not ffmpeg['unresolved'], 'unresolved shipped native advisories')


# Archive members whose absence the recorded linked reviews rely on.
REVIEW_MEMBERS = ('libstdc++', 'libsupc++', '(glob.o)', '(glob64.o)', '(regex.o)', '(catgets.o)',
                  '(open_catalog.o)', '(res-noaaaa.o)', 'CP1255', 'CP1258')


def review_diagnostic(arch, reviewed, report, runtime, source, ffmpeg_unresolved, tracker):
    """Print public review evidence for exact re-review; never resolves anything.

    Values are digests of public build outputs, public advisory identifiers and
    presence of named archive members in the exact link map.
    """
    link_map = (source/'ffmpeg-link.map').read_text(encoding='utf-8', errors='replace')
    groups = [{'source': component['source'], 'version': component['version'], 'id': issue['id'],
               'vendor': issue, 'findings': []} for component in report['components']
              for issue in component['issues'] if issue['status'] == 'unresolved']
    disputes = {group['id']: DEBIAN['dispute_group_digest'](group) for group in groups
                if (group['source'], group['version']) == ('glibc', DEBIAN['GLIBC_DISPUTE_VERSION'])
                and group['id'] in DEBIAN['GLIBC_DISPUTES']}
    print('native-review-evidence ' + DEBIAN['json'].dumps({
        'architecture': arch, 'linked_evidence': reviewed['evidence'],
        'reviewed_identity_matches': reviewed['reviewed_identity_matches'],
        'glibc_linked_identity': DEBIAN['linked_dispute_identity'](reviewed['evidence'], runtime['inventory'], REPO),
        'glibc_linked_groups': disputes,
        'unresolved': sorted(f"{row['source']}={row['version']}:{row['id']}" for row in reviewed['issues']
                             if row['status'] == 'unresolved'),
        # The public tracker records to read again for an unresolved review.
        'unresolved_records': {f"{row['source']}={row['version']}:{row['id']}":
                               tracker.get(row['source'], {}).get(row['id'])
                               for row in reviewed['issues'] if row['status'] == 'unresolved'},
        'ffmpeg_unresolved': ffmpeg_unresolved,
        # Public Debian tracker content bound by the glibc dispute reviews.
        'glibc_dispute_records': {ident: {'sha256': DEBIAN['canonical_digest'](tracker.get('glibc', {}).get(ident, {})),
                                          'record': tracker.get('glibc', {}).get(ident)}
                                  for ident in sorted(DEBIAN['GLIBC_DISPUTES'])},
        # Paths, modes and digests of the exact scratch runtime bound by the linked review.
        'runtime_entries': runtime['inventory']['entries'],
        'link_map_members_present': {name: name in link_map for name in REVIEW_MEMBERS},
        # Positive control: archive members are recorded in this map form.
        'link_map_libc_members_recorded': 'libc.a(' in link_map},
        sort_keys=True), flush=True)


def digest_record(value):
    return R['OCI']['digest'](R['canonical'](value))


def record_output(arch, revision, build, workspace, runtime_file, linked_file, go_scan_file, output):
    native = read(workspace)
    context = workspace_identity(arch, revision, native)
    installation = native['installation']
    runtime = read(runtime_file)
    linked = read(linked_file)
    go_scan = read(go_scan_file)
    executable = build/'root/podcairn'
    decoder = build/'root/podcairn-ffmpeg'
    source = build/H['SOURCE']
    require(all(record.get(key) == value for record in (runtime, linked) for key, value in context.items())
            and runtime['architecture'] == linked['architecture'] == arch
            and runtime['workspace'] == linked['workspace'] == digest(workspace)
            and linked['runtime'] == digest(runtime_file) and runtime['runtime_controls'] == 'passed'
            and linked['debian_linked']['unresolved'] == 0 and not linked['ffmpeg']['unresolved']
            and go_scan['binary_sha256'] == digest(executable)[7:]
            and runtime['inventory']['entries']['podcairn']['sha256'] == digest(executable)[7:]
            and runtime['inventory']['entries']['podcairn-ffmpeg']['sha256'] == digest(decoder)[7:]
            and installation['runtime_inputs']['podcairn'] == digest(executable)
            and installation['runtime_inputs']['podcairn-ffmpeg'] == digest(decoder)
            and installation['source_archive_sha256'] == digest(source)[7:],
            'native admission evidence differs from the built artifacts')
    jobs = Q['paginated'](f"actions/runs/{context['run_id']}/attempts/{context['run_attempt']}/jobs?per_page=100", 'jobs')
    active = [job for job in jobs['jobs'] if job['name'] == H['PRODUCER_NAMES'][arch]
              and job['head_sha'] == revision and str(job['run_id']) == context['run_id']
              and str(job['run_attempt']) == context['run_attempt'] and job['status'] == 'in_progress']
    require(len(active) == 1, 'cannot bind native producer to its active workflow job')
    corresponding = build/'compiled/corresponding-source'
    recipe = {name: digest(HERE/name) for name in ('native-compile.sh', 'native-compiler.py',
                                                  'native-producer.py', 'normal-build-workspace.py')}
    material = {
        'source_tree': installation['source_tree'], 'recipe': digest_record(recipe),
        'native_root': installation['build_installation']['prepared']['image'],
        'native_packages': digest(corresponding/'debian/package-closure.json'),
        'go_sdk': installation['go_sdk']['archive'], 'go_modules': digest_record(installation['go_module_locks']),
        'ffmpeg_source': digest(corresponding/'ffmpeg-9.1.tar.xz'),
        'linked_inputs': digest(corresponding/'debian/linked-inputs.tsv'),
        'corresponding_source': digest(source), 'producer_tools': digest_record(native['runtime']),
    }
    producer = {**context, 'job_id': str(active[0]['id']), 'architecture': arch,
                'materials': material, 'files': installation['runtime_inputs']}
    H['record_producer'](producer, digest_record(producer), build/'root', build, output)
    with Path(os.environ['GITHUB_OUTPUT']).open('a', encoding='ascii') as out:
        print(f"producer-receipt={digest(output/H['PRODUCER'])}", file=out)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='operation', required=True)
    runtime = sub.add_parser('runtime')
    security = sub.add_parser('linked')
    record = sub.add_parser('record')
    for command in (runtime, security, record):
        command.add_argument('arch', choices=('amd64', 'arm64'))
        command.add_argument('revision')
        command.add_argument('build', type=Path)
        command.add_argument('workspace', type=Path)
    runtime.add_argument('output', type=Path)
    runtime.add_argument('scans', type=Path)
    security.add_argument('runtime', type=Path)
    security.add_argument('tracker', type=Path)
    security.add_argument('source_evidence', type=Path)
    security.add_argument('output', type=Path)
    record.add_argument('runtime', type=Path)
    record.add_argument('linked', type=Path)
    record.add_argument('go_scan', type=Path)
    record.add_argument('output', type=Path)
    args = parser.parse_args()
    if args.operation == 'runtime':
        test_runtime(args.arch, args.revision, args.build, args.workspace, args.output, args.scans)
    elif args.operation == 'linked':
        verify_linked(args.arch, args.revision, args.build, args.workspace, args.runtime,
                      args.tracker, args.source_evidence, args.output)
    else:
        record_output(args.arch, args.revision, args.build, args.workspace, args.runtime,
                      args.linked, args.go_scan, args.output)



if __name__ == '__main__':
    main()
