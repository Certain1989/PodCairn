#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind verified native components, source and advisory evidence to actual CLI bytes.

The qualified Actions artifact is the trust origin, not these JSON records.
This supplement preserves the scanner's original CycloneDX output separately.
External archive attribution is conservative (link inputs, not retained objects).
"""
import argparse
import datetime as dt
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]


def load(name):
    spec = importlib.util.spec_from_file_location(name, HERE / (name + '.py'))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


handoff = load('native-handoff')
security = load('native-security')
source = security.source
verify = handoff.verify
JSON_LIMIT = 128 * 1024
SOURCE_FILES = {'native-runtime-source.tar', 'native-advisories.json', 'native-source-record.json'}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def read_json(path):
    raw = handoff.file_bytes(path, JSON_LIMIT)
    return handoff.oci.decode(raw)


def write_json(path, value):
    with path.open('xb') as out:
        out.write(handoff.canonical(value) + b'\n')


def recent(stamp):
    require(type(stamp) is str and re.fullmatch(r'20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z', stamp),
            'invalid native advisory timestamp')
    when = dt.datetime.fromisoformat(stamp)
    require(dt.timedelta(0) <= dt.datetime.now(dt.timezone.utc) - when <= dt.timedelta(days=7),
            'stale or future native advisory evidence')


def advisories(item, bundle, require_fresh=True):
    require(type(item) is dict and set(item) == {'retrieved', 'alpine_source', 'alpine_sha256', 'components'},
            'invalid native advisory receipt')
    if require_fresh:
        recent(item['retrieved'])
    require(item['alpine_source'] == security.SECDB and re.fullmatch(r'[a-f0-9]{64}', item['alpine_sha256']),
            'invalid native advisory database identity')
    identities = security.identities()
    require(set(item['components']) == set(identities), 'incomplete native advisory components')
    with tarfile.open(bundle, 'r:') as tar:
        for origin, (version, product, upstream) in identities.items():
            row = item['components'][origin]
            keys = {'version', 'cpe', 'upstream_matches', 'vendor_fixed_matches', 'upstream_fixed_matches', 'unresolved'}
            require(set(row) in (keys, keys | {'upstream_fix_evidence'}), 'unexpected native advisory fields')
            require(row['version'] == version and row['cpe'] == f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*',
                    'native advisory version mismatch')
            for field in ('upstream_matches', 'vendor_fixed_matches', 'upstream_fixed_matches', 'unresolved'):
                ids = row[field]
                require(type(ids) is list and ids == sorted(set(ids)) and len(ids) <= 20000
                        and all(type(i) is str and re.fullmatch(security.CVE, i) for i in ids),
                        'invalid native advisory match list')
            matched, vendor, fixed = (set(row[k]) for k in ('upstream_matches', 'vendor_fixed_matches', 'upstream_fixed_matches'))
            require(not row['unresolved'] and not vendor & fixed and matched == vendor | fixed,
                    'unresolved native advisory match')
            if origin == 'ffmpeg':
                require(not vendor and fixed <= set(security.FFMPEG_REVIEW['advisories']), 'unreviewed FFmpeg advisory')
                if fixed:
                    require(row.get('upstream_fix_evidence') == {k: v for k, v in security.FFMPEG_REVIEW.items() if k != 'advisories'}
                            and verify.SOURCE['ffmpeg-9.1.tar.xz'] == security.FFMPEG_REVIEW['source_sha256']
                            and verify.sha((HERE / 'ffmpeg.patch').read_bytes()) == security.FFMPEG_REVIEW['patch_sha256'],
                            'FFmpeg reviewed source identity changed')
                else:
                    require('upstream_fix_evidence' not in row, 'unexpected FFmpeg fix evidence')
            else:
                require(not fixed and 'upstream_fix_evidence' not in row, 'unexpected upstream fix disposition')
                with tar.extractfile(origin + '/APKBUILD') as recipe:
                    known = security.recipe_fixes(recipe.read(source.RECIPE_LIMIT + 1), source.COMPONENTS[origin])
                require(vendor <= {ident for _, ident in known}, 'vendor fix not in pinned source recipe')


def source_identity(directory, revision, run, attempt, require_fresh=True):
    handoff.context(revision, run, attempt)
    bundle = directory / 'native-runtime-source.tar'
    bundle_hash = source.check_bundle(bundle)
    scan = read_json(directory / 'native-advisories.json')
    advisories(scan, bundle, require_fresh=require_fresh)
    return {'revision': revision, 'run': run, 'attempt': attempt,
            'runtime_source_sha256': bundle_hash,
            'advisories_sha256': handoff.hash_file(directory / 'native-advisories.json', JSON_LIMIT)}


def record_source(directory, revision, run, attempt):
    require({p.name for p in directory.iterdir()} == SOURCE_FILES - {'native-source-record.json'},
            'unexpected source evidence files')
    write_json(directory / 'native-source-record.json', source_identity(directory, revision, run, attempt))


def check_source(directory, revision, run, attempt, require_fresh=True):
    require(directory.is_dir() and not directory.is_symlink() and {p.name for p in directory.iterdir()} == SOURCE_FILES,
            'unexpected source evidence inventory')
    item = read_json(directory / 'native-source-record.json')
    require(item == source_identity(directory, revision, run, attempt, require_fresh=require_fresh),
            'native source evidence mismatch')
    return item


def sbom(item, source_record):
    arch = item['arch']
    rows = verify.native_input_rows(arch).decode('ascii').splitlines()
    identities = security.identities()
    refs = {origin: f'podcairn-native:{arch}:{origin}' for origin in identities}
    components = []
    notices = verify.native_notice_pins()
    for origin in ('musl', 'gcc'):
        version, product, upstream = identities[origin]
        pkgs = {'musl-dev'} if origin == 'musl' else {'gcc', 'libgcc-static'}
        inputs = [line.split() for line in rows if line.split()[2] in pkgs]
        props = [{'name': 'podcairn:link-input:' + r[4], 'value': r[2] + '=' + r[3] + ' sha256:' + r[1]} for r in inputs]
        props.extend([{'name': 'podcairn:attribution', 'value': 'conservative static linker inputs'},
                      {'name': 'podcairn:source-recipe', 'value': source.COMPONENTS[origin]['commit']},
                      {'name': 'podcairn:source-bundle-sha256', 'value': source_record['runtime_source_sha256']},
                      {'name': 'podcairn:alpine-package-declared-license', 'value': 'MIT' if origin == 'musl' else 'GPL-2.0-or-later AND LGPL-2.1-or-later'}])
        props.extend({'name': 'podcairn:notice-sha256:' + name, 'value': value}
                     for name, value in sorted(notices.items()) if name.startswith(origin + '-'))
        component = {'type': 'library', 'bom-ref': refs[origin], 'name': origin if origin == 'musl' else 'GCC runtime inputs',
                     'version': version, 'cpe': f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*', 'properties': props}
        if origin == 'musl':
            component['licenses'] = [{'expression': 'MIT'}]
        # GCC package declarations describe more than the retained runtime
        # objects. Keep the actual notices and exception evidence, not a
        # claim that the entire compiler is a shipped GPL component.
        components.append(component)
    ffmpeg = identities['ffmpeg'][0]
    return {'bomFormat': 'CycloneDX', 'specVersion': '1.6', 'version': 1,
            'metadata': {'component': {'type': 'application', 'bom-ref': refs['ffmpeg'], 'name': 'FFmpeg (confined CLI)',
                'version': ffmpeg, 'cpe': f'cpe:2.3:a:ffmpeg:ffmpeg:{ffmpeg}:*:*:*:*:*:*:*',
                'hashes': [{'alg': 'SHA-256', 'content': item['decoder_sha256']}],
                'licenses': [{'expression': 'LGPL-2.1-or-later'}],
                'properties': [{'name': 'podcairn:architecture', 'value': arch},
                    {'name': 'podcairn:revision', 'value': item['revision']},
                    {'name': 'podcairn:ffmpeg-source-sha256', 'value': item['source_sha256']},
                    {'name': 'podcairn:advisories-sha256', 'value': source_record['advisories_sha256']}]}},
            'components': components,
            'dependencies': [{'ref': refs['ffmpeg'], 'dependsOn': [refs['musl'], refs['gcc']]},
                             *[{'ref': refs[x], 'dependsOn': []} for x in ('musl', 'gcc')]]}


def platform_identity(directory, source_record, arch, revision, run, attempt, origin):
    item = handoff.receipt(directory, arch, revision, run, attempt)
    require({p.name for p in directory.iterdir()} == {'native.json', 'platform.oci.tar', 'ffmpeg-source.tar.gz'},
            'unexpected native producer inventory')
    require(handoff.hash_file(directory / 'platform.oci.tar', handoff.oci.LIMIT) == item['archive_sha256'], 'native image digest mismatch')
    require(handoff.check_source(directory / 'ffmpeg-source.tar.gz', item['decoder_sha256'], arch) == item['source_sha256'],
            'native FFmpeg source digest mismatch')
    evidence = {}
    handoff.oci.inspect(directory / 'platform.oci.tar', item['index'], revision, ROOT, origin=origin, native=arch, evidence=evidence)
    require(evidence[arch]['decoder'] == 'sha256:' + item['decoder_sha256'], 'native decoder digest mismatch')
    return {'producer': item, 'runtime_source': source_record, 'platform': evidence[arch], 'sbom': sbom(item, source_record)}


def check_platform_record(record, identity):
    """Check a producer's evidence against the independently inspected merged image.

    This is metadata admission; the release preflight must also recheck the
    exact source packages and advisory record bytes before publication.
    """
    require(type(record) is dict and set(record) == {'producer', 'runtime_source', 'platform', 'sbom'},
            'unexpected native platform evidence')
    arch, revision, run, attempt = (identity[k] for k in ('architecture', 'revision', 'run_id', 'run_attempt'))
    item = handoff.check_receipt(record['producer'], arch, revision, run, attempt)
    expected_source = {'revision': revision, 'run': run, 'attempt': attempt}
    source_record = record['runtime_source']
    require(type(source_record) is dict and set(source_record) == set(expected_source) | {'runtime_source_sha256', 'advisories_sha256'}
            and all(source_record[k] == v for k, v in expected_source.items())
            and all(re.fullmatch(r'[a-f0-9]{64}', source_record[k]) for k in ('runtime_source_sha256', 'advisories_sha256')),
            'native source identity mismatch')
    require(item['decoder_sha256'] == identity['decoder_sha256'] and item['builder_fingerprint'] == identity['native_builder'],
            'native producer does not match inspected decoder or builder')
    require(record['platform'] == {'decoder': 'sha256:' + identity['decoder_sha256'],
                                  'manifest': identity['manifest'], 'config': identity['runtime_config']},
            'native platform does not match inspected image')
    require(record['sbom'] == sbom(item, source_record), 'native SBOM component or source binding mismatch')
    return source_record


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=('record-source', 'record-platform'))
    parser.add_argument('source', type=Path)
    parser.add_argument('--native', type=Path)
    parser.add_argument('--arch', choices=handoff.ARCHES)
    parser.add_argument('--output', type=Path)
    args = parser.parse_args()
    revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=ROOT, text=True).strip()
    run, attempt = os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT']
    if args.mode == 'record-source':
        record_source(args.source, revision, run, attempt)
    else:
        origin = subprocess.check_output(['git', 'remote', 'get-url', 'origin'], cwd=ROOT, text=True).strip().removesuffix('.git')
        item = platform_identity(args.native, check_source(args.source, revision, run, attempt), args.arch, revision, run, attempt, origin)
        write_json(args.output, item)
        print(f'Exact {args.arch} native SBOM, source and advisory evidence bound to decoder {item["producer"]["decoder_sha256"]}')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError, subprocess.SubprocessError) as error:
        raise SystemExit('Native evidence admission failed (' + type(error).__name__ + ')') from None
