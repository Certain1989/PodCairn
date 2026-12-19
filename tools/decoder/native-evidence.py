#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind verified native source and advisory evidence to actual CLI bytes.

The qualified Actions artifact is the trust origin, not these JSON records.
This supplement preserves the scanner's original CycloneDX output separately.
External archive attribution is conservative (link inputs, not retained objects).
"""
import argparse
import datetime as dt
import importlib.util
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
verify = load('verify-artifacts')
JSON_LIMIT = 128 * 1024
SOURCE_FILES = {'native-runtime-source.tar', 'native-advisories.json', 'native-source-record.json'}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def read_json(path):
    raw = handoff.file_bytes(path, security.ADVISORY_LIMIT if path.name == 'native-advisories.json' else JSON_LIMIT)
    return handoff.oci.decode(raw)


def write_json(path, value):
    with path.open('xb') as out:
        out.write(handoff.canonical(value) + b'\n')


def advisory_time(stamp, now=None):
    require(type(stamp) is str and re.fullmatch(r'20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z', stamp),
            'invalid native advisory timestamp')
    when = dt.datetime.fromisoformat(stamp)
    current = now or dt.datetime.now(dt.timezone.utc)
    require(when <= current, 'future native advisory evidence')
    return when


def recent(stamp, now=None):
    when = advisory_time(stamp, now)
    current = now or dt.datetime.now(dt.timezone.utc)
    require(current - when <= dt.timedelta(days=7),
            'stale or future native advisory evidence')


def advisories(item, bundle, require_fresh=True, now=None):
    keys = {'state', 'retrieved', 'alpine_source', 'alpine_sha256', 'components'}
    require(type(item) is dict and set(item) == keys | {'observations'}
            and item['state'] in {'pending', 'final'},
            'invalid native advisory receipt')
    advisory_time(item['retrieved'], now)
    if require_fresh:
        recent(item['retrieved'], now)
    require(item['alpine_source'] == security.SECDB and re.fullmatch(r'[a-f0-9]{64}', item['alpine_sha256']),
            'invalid native advisory database identity')
    identities = security.identities()
    require(set(item['components']) == set(identities), 'incomplete native advisory components')
    observed = item['observations']
    security.observation_projection(observed, identities)
    with tarfile.open(bundle, 'r:') as tar:
        for origin, (version, product, upstream) in identities.items():
            row = item['components'][origin]
            keys = {'version', 'cpe', 'upstream_matches', 'vendor_fixed_matches',
                    'upstream_fixed_matches', 'excluded_pending', 'unresolved'}
            if origin == 'ffmpeg':
                keys.add('reviewed_record_sha256')
            require(keys <= set(row) and set(row) - keys <= {'upstream_fix_evidence'},
                    'unexpected native advisory fields')
            require(row['version'] == version and row['cpe'] == f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*',
                    'native advisory version mismatch')
            for field in ('upstream_matches', 'vendor_fixed_matches', 'upstream_fixed_matches',
                          'excluded_pending', 'unresolved'):
                ids = row[field]
                require(type(ids) is list and ids == sorted(set(ids)) and len(ids) <= 20000
                        and all(type(i) is str and re.fullmatch(security.CVE, i) for i in ids),
                        'invalid native advisory match list')
            matched, vendor, fixed, pending = (set(row[k]) for k in
                ('upstream_matches', 'vendor_fixed_matches', 'upstream_fixed_matches', 'excluded_pending'))
            require(matched == {ident for ident, record in observed['nvd'][origin].items()
                                if record['vulnStatus'] != 'Rejected'},
                    'native advisory matches differ from raw observations')
            require(not row['unresolved'] and not vendor & fixed and not (vendor | fixed) & pending
                    and matched == vendor | fixed | pending,
                    'unresolved or unaccounted native advisory match')
            if origin == 'ffmpeg':
                require(not vendor and fixed <= set(security.FFMPEG_REVIEW['advisories']), 'unreviewed FFmpeg advisory')
                require(pending <= set(security.FFMPEG_EXCLUSIONS), 'unreviewed FFmpeg build exclusion')
                expected_records = security.FFMPEG_REVIEWED_RECORD_SHA256
                require(set(matched) == set(expected_records),
                        'FFmpeg advisory inventory differs from reviewed records')
                require(row['reviewed_record_sha256'] == expected_records,
                        'FFmpeg reviewed advisory material identity mismatch')
                if fixed or pending:
                    require(row.get('upstream_fix_evidence') == {k: v for k, v in security.FFMPEG_REVIEW.items() if k != 'advisories'}
                            and verify.SOURCE['ffmpeg-9.1.tar.xz'] == security.FFMPEG_REVIEW['source_sha256']
                            and verify.sha((HERE / 'ffmpeg.patch').read_bytes()) == security.FFMPEG_REVIEW['patch_sha256'],
                            'FFmpeg reviewed source identity changed')
                else:
                    require('upstream_fix_evidence' not in row, 'unexpected FFmpeg fix evidence')
            else:
                require(not fixed and not pending and 'upstream_fix_evidence' not in row, 'unexpected upstream fix disposition')
                with tar.extractfile(origin + '/APKBUILD') as recipe:
                    known = security.recipe_fixes(recipe.read(source.RECIPE_LIMIT + 1), source.COMPONENTS[origin])
                require(vendor <= {ident for _, ident in known}, 'vendor fix not in pinned source recipe')
                current = security.alpine_fixes(observed['alpine'], origin)
                require(not current - known and vendor == matched & {ident for _, ident in current & known},
                        'native vendor fix differs from retained observations')
    has_pending = any(row['excluded_pending'] for row in item['components'].values())
    require(item['state'] == ('pending' if has_pending else 'final'),
            'native advisory state does not match pending dispositions')


def source_identity(directory, revision, run, attempt, require_fresh=True):
    handoff.context(revision, run, attempt)
    bundle = directory / 'native-runtime-source.tar'
    bundle_hash = source.check_bundle(bundle)
    scan = read_json(directory / 'native-advisories.json')
    advisories(scan, bundle, require_fresh=require_fresh)
    return {'revision': revision, 'run': run, 'attempt': attempt,
            'runtime_source_sha256': bundle_hash,
            'advisories_sha256': handoff.hash_file(directory / 'native-advisories.json', security.ADVISORY_LIMIT)}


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


def final_advisories(scan, arch, source_files, source_record, producer, source_dir, *, require_fresh=True):
    """Resolve only reviewed exclusions proven absent from this native binary."""
    advisories(scan, source_dir / 'native-runtime-source.tar', require_fresh=require_fresh)
    row = scan['components']['ffmpeg']
    pending = row['excluded_pending']
    config = source_files['config_components.h'].decode('ascii')
    link_map = source_files['ffmpeg-link.map'].decode('utf-8', errors='strict')
    for symbol, object_file in (('ARESAMPLE', 'af_aresample.o'), ('HFLIP', 'vf_hflip.o')):
        require(f'#define CONFIG_{symbol}_FILTER 1' in config
                and re.search(rf'^libavfilter/libavfilter\.a\({re.escape(object_file)}\)$', link_map, re.M),
                'native positive-control filter missing from generated build')
    patch_sha = verify.sha((HERE / 'ffmpeg.patch').read_bytes())
    require(patch_sha == security.FFMPEG_REVIEW['patch_sha256']
            and verify.SOURCE['ffmpeg-9.1.tar.xz'] == security.FFMPEG_REVIEW['source_sha256'],
            'native reviewed source or patch identity changed')
    result = []
    for ident in pending:
        object_file, symbols, upstream = security.FFMPEG_EXCLUSIONS[ident]
        for symbol in symbols:
            require(f'#define CONFIG_{symbol}_FILTER 0' in config,
                    'reviewed filter is enabled in generated native configuration')
        require(not re.search(rf'^libavfilter/libavfilter\.a\({re.escape(object_file)}\)$', link_map, re.M),
                'reviewed affected object is present in native link map')
        result.append({'advisory': ident, 'status': 'excluded', 'affected_object': object_file,
            'affected_source': object_file[:-2] + '.c',
            'upstream_reference': 'https://github.com/FFmpeg/FFmpeg/commit/' + upstream,
            'rationale': security.EXCLUSION_RATIONALE,
            'review_scope': 'FFmpeg 9.1 pinned source and the exact native component build for this architecture.',
            'evidence': {'architecture': arch, 'source_archive_sha256': security.FFMPEG_REVIEW['source_sha256'],
                'patch_sha256': patch_sha, 'source_package_sha256': producer['source_sha256'],
                'runtime_source_sha256': source_record['runtime_source_sha256'],
                'config_components_sha256': verify.sha(source_files['config_components.h']),
                'link_map_sha256': verify.sha(source_files['ffmpeg-link.map']),
                'binary_sha256': producer['decoder_sha256']}})
    result = {'state': 'final', 'architecture': arch,
        'advisories_sha256': source_record['advisories_sha256'],
        'upstream_matches': row['upstream_matches'],
        'reviewed_upstream_fixes': row['upstream_fixed_matches'],
        'excluded': result, 'unresolved': row['unresolved']}
    result['reviewed_record_sha256'] = row['reviewed_record_sha256']
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=('record-source',))
    parser.add_argument('source', type=Path)
    args = parser.parse_args()
    revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=ROOT, text=True).strip()
    record_source(args.source, revision, os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT'])

if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError, subprocess.SubprocessError) as error:
        raise SystemExit('Native evidence admission failed (' + type(error).__name__ + ')') from None
