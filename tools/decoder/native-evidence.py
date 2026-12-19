#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind verified FFmpeg advisory evidence to actual CLI bytes.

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

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]


def load(name):
    spec = importlib.util.spec_from_file_location(name, HERE / (name + '.py'))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


handoff = load('native-handoff')
security = load('native-security')
verify = load('verify-artifacts')
JSON_LIMIT = 128 * 1024
SOURCE_FILES = {'native-advisories.json', 'native-source-record.json'}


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


def advisories(item, require_fresh=True, now=None):
    keys = {'state', 'retrieved', 'components', 'observations'}
    require(type(item) is dict and set(item) == keys and item['state'] in {'pending', 'final'},
            'invalid native advisory receipt')
    advisory_time(item['retrieved'], now)
    if require_fresh:
        recent(item['retrieved'], now)
    identities = security.identities()
    require(type(item['components']) is dict and set(item['components']) == set(identities),
            'incomplete native advisory components')
    observed = item['observations']
    security.observation_projection(observed, identities)
    version, product, upstream = identities['ffmpeg']
    row = item['components']['ffmpeg']
    keys = {'version', 'cpe', 'upstream_matches', 'upstream_fixed_matches', 'excluded_pending',
            'unresolved', 'reviewed_record_sha256'}
    require(type(row) is dict and keys <= set(row) and set(row) - keys <= {'upstream_fix_evidence'},
            'unexpected native advisory fields')
    require(row['version'] == version and row['cpe'] == f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*',
            'native advisory version mismatch')
    for field in ('upstream_matches', 'upstream_fixed_matches', 'excluded_pending', 'unresolved'):
        ids = row[field]
        require(type(ids) is list and ids == sorted(set(ids)) and len(ids) <= 20000
                and all(type(i) is str and re.fullmatch(security.CVE, i) for i in ids),
                'invalid native advisory match list')
    matched, fixed, pending = (set(row[k]) for k in ('upstream_matches', 'upstream_fixed_matches', 'excluded_pending'))
    require(matched == {ident for ident, record in observed['nvd']['ffmpeg'].items()
                        if record['vulnStatus'] != 'Rejected'},
            'native advisory matches differ from raw observations')
    require(not row['unresolved'] and not fixed & pending and matched == fixed | pending,
            'unresolved or unaccounted native advisory match')
    require(fixed <= set(security.FFMPEG_REVIEW['advisories']), 'unreviewed FFmpeg advisory')
    require(pending <= set(security.FFMPEG_EXCLUSIONS), 'unreviewed FFmpeg build exclusion')
    expected_records = security.FFMPEG_REVIEWED_RECORD_SHA256
    require(set(matched) == set(expected_records), 'FFmpeg advisory inventory differs from reviewed records')
    require(row['reviewed_record_sha256'] == expected_records, 'FFmpeg reviewed advisory material identity mismatch')
    if fixed or pending:
        require(row.get('upstream_fix_evidence') == {k: v for k, v in security.FFMPEG_REVIEW.items() if k != 'advisories'}
                and verify.SOURCE['ffmpeg-9.1.tar.xz'] == security.FFMPEG_REVIEW['source_sha256']
                and verify.sha((HERE / 'ffmpeg.patch').read_bytes()) == security.FFMPEG_REVIEW['patch_sha256'],
                'FFmpeg reviewed source identity changed')
    else:
        require('upstream_fix_evidence' not in row, 'unexpected FFmpeg fix evidence')
    require(item['state'] == ('pending' if pending else 'final'),
            'native advisory state does not match pending dispositions')


def source_identity(directory, revision, run, attempt, require_fresh=True):
    handoff.context(revision, run, attempt)
    scan = read_json(directory / 'native-advisories.json')
    advisories(scan, require_fresh=require_fresh)
    return {'revision': revision, 'run': run, 'attempt': attempt,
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


def final_advisories(scan, arch, source_files, source_record, producer, *, require_fresh=True):
    """Resolve only reviewed exclusions proven absent from this native binary."""
    advisories(scan, require_fresh=require_fresh)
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
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        raise SystemExit('Native evidence admission failed (' + type(error).__name__ + ')') from None
