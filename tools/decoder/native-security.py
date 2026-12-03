#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Conservative advisory evidence for the pinned native decoder inputs.

Use the existing NVD client and the Alpine branch's security fixes, not Go
binary discovery. A version match requires review unless exact source evidence establishes
that it is fixed (including corroborated Alpine backports).
This is not reachability analysis or a guarantee of absence of vulnerabilities.
"""
import argparse
import datetime as dt
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import sys
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent))


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


source = load('native_source', HERE / 'native-source.py')
verify = load('decoder_verify', HERE / 'verify-artifacts.py')
maintenance = load('maintenance_report', HERE.parent / 'maintenance-report.py')
SECDB = 'https://secdb.alpinelinux.org/v3.24/main.json'
CVE = r'CVE-\d{4}-\d{4,}'


# Both CVE records cite d5873b; FFmpeg n9.1 (74e4393) contains that
# commit, and the signed release archive contains the corrected failure path.
# https://github.com/FFmpeg/FFmpeg/commit/d5873be583ada9e1fb887e2fe8dcfd4b12e0efcd
# https://security-tracker.debian.org/tracker/CVE-2025-25468
# https://security-tracker.debian.org/tracker/CVE-2025-25469
# Never transfer this assessment to another source or local patch revision.
FFMPEG_REVIEW = {
    'version': '9.1',
    'source_sha256': '1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433',
    'patch_sha256': '27c94ef3addd01d66fdaacff9d724a44ba963e773ebcee0e24e4c3fd95ad2384',
    'release_commit': '74e4393595cf2b5857f0da925c4e0dd74ea306e5',
    'fix_commit': 'd5873be583ada9e1fb887e2fe8dcfd4b12e0efcd',
    'fixed_source_sha256': '628a965e70e3b547eddf78e1b226f85025c466030891e734e1a1e7452028e6d3',
    'advisories': ('CVE-2025-25468', 'CVE-2025-25469'),
}


def ffmpeg_review_matches(version, ids, download=source.fetch):
    review = FFMPEG_REVIEW
    matches = set(ids) & set(review['advisories'])
    if not matches or version != review['version']:
        return set()
    name = 'ffmpeg-' + version + '.tar.xz'
    if (verify.SOURCE.get(name) != review['source_sha256']
            or verify.sha((HERE / 'ffmpeg.patch').read_bytes()) != review['patch_sha256']):
        return set()
    # Recheck the exact upstream archive and reviewed source member. Native
    # build admission additionally verifies the release signature and recipe.
    with tempfile.TemporaryDirectory(prefix='ffmpeg-advisory-') as tmp:
        archive = Path(tmp) / name
        download('https://ffmpeg.org/releases/' + name, archive, 'sha256',
                 review['source_sha256'], verify.MAX_FILE)
        require(verify.sha(verify.regular(archive)) == review['source_sha256'], 'FFmpeg reviewed source hash mismatch')
        with tarfile.open(archive, 'r:xz') as tar:
            member = tar.getmember('ffmpeg-' + version + '/libavformat/iamf_parse.c')
            require(member.isfile() and 0 < member.size <= 1024 * 1024, 'invalid reviewed FFmpeg source member')
            with tar.extractfile(member) as stream:
                require(hashlib.sha256(stream.read()).hexdigest() == review['fixed_source_sha256'],
                        'FFmpeg reviewed fix source mismatch')
    return matches


def require(ok, message):
    if not ok:
        raise ValueError(message)


def recipe_fixes(data, component):
    source.manifest(data, component)  # verify exact immutable recipe first
    lines = data.decode('utf-8').splitlines()
    require(lines.count('# secfixes:') == 1, 'missing pinned recipe security fixes')
    version, fixes = None, {}
    for line in lines[lines.index('# secfixes:') + 1:]:
        match = re.fullmatch(r'#   ([0-9][A-Za-z0-9._+-]{0,80}):', line)
        if match:
            version = match[1]
            require(version not in fixes, 'duplicate recipe security fix version')
            fixes[version] = set()
        elif match := re.fullmatch(r'#     - (' + CVE + r')', line):
            require(version is not None, 'security fix without version')
            fixes[version].add(match[1])
        else:
            break
    require(fixes and all(fixes.values()), 'incomplete pinned recipe security fixes')
    return {(version, ident) for version, ids in fixes.items() for ident in ids}


def alpine_fixes(payload, origin):
    require(payload.get('distroversion') == 'v3.24' and payload.get('reponame') == 'main',
            'incorrect Alpine security database branch')
    packages = payload['packages']
    require(type(packages) is list and 0 < len(packages) <= 10000, 'invalid Alpine security inventory')
    matches = [row['pkg'] for row in packages if row['pkg']['name'] == origin]
    require(len(matches) == 1, 'missing or ambiguous native package security entry')
    result = set()
    for version, advisories in matches[0]['secfixes'].items():
        require(re.fullmatch(r'[0-9][A-Za-z0-9._+-]{0,80}', version)
                and type(advisories) is list and advisories, 'invalid Alpine security fix entry')
        for ident in advisories:
            require(type(ident) is str and re.fullmatch(CVE + r'|GHSA-[a-z0-9-]{14}', ident),
                    'unknown Alpine security advisory identifier')
            result.add((version, ident))
    require(result, 'empty native package security inventory')
    return result


def identities():
    source.check_lock()
    for arch in verify.ARCHES:
        verify.native_input_rows(arch)
    ffmpeg = maintenance.pinned(r'/releases/ffmpeg-(\d+\.\d+(?:\.\d+)?)\.tar\.xz', (HERE / 'fetch-source.sh').read_text())
    return {'ffmpeg': (ffmpeg, 'ffmpeg:ffmpeg', ffmpeg),
            'musl': (source.COMPONENTS['musl']['version'], 'musl-libc:musl', source.COMPONENTS['musl']['version'].split('-r')[0]),
            'gcc': (source.COMPONENTS['gcc']['version'], 'gnu:gcc', source.COMPONENTS['gcc']['version'].split('-r')[0])}


def query(directory, nvd=maintenance.nvd_matches, fetch_bytes=maintenance.fetch_bytes, components=None, ffmpeg_review=ffmpeg_review_matches):
    components = identities() if components is None else components
    raw = fetch_bytes(SECDB)
    payload = json.loads(raw)
    results = {}
    for origin, (version, product, upstream) in components.items():
        cpe = f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*'
        ids = nvd(cpe)
        require(type(ids) is list and len(ids) == len(set(ids)) and all(re.fullmatch(CVE, ident) for ident in ids),
                'invalid native upstream advisory inventory')
        fixed, vendor_only = set(), set()
        if origin != 'ffmpeg':
            pinned = recipe_fixes((directory / origin / 'APKBUILD').read_bytes(), source.COMPONENTS[origin])
            current = alpine_fixes(payload, origin)
            # Exact recipe history includes downstream backports. An advisory
            # fixed at a version not present in the pinned recipe is unresolved;
            # don't implement a second package-manager version comparator.
            fixed = {ident for _, ident in pinned & current}
            vendor_only = {ident for _, ident in current - pinned}
        upstream_fixed = ffmpeg_review(version, ids) if origin == 'ffmpeg' else set()
        require(upstream_fixed <= set(ids), 'invalid reviewed advisory inventory')
        unresolved = (set(ids) - fixed - upstream_fixed) | vendor_only
        results[origin] = {'version': version, 'cpe': cpe, 'upstream_matches': sorted(ids),
                           'vendor_fixed_matches': sorted(set(ids) & fixed),
                           'upstream_fixed_matches': sorted(upstream_fixed), 'unresolved': sorted(unresolved)}
        if upstream_fixed:
            results[origin]['upstream_fix_evidence'] = {key: value for key, value in FFMPEG_REVIEW.items() if key != 'advisories'}
        print(f'{origin} {version}: upstream matches={len(ids)}, vendor-confirmed fixes={len(set(ids) & fixed)}, reviewed upstream fixes={len(upstream_fixed)}, unresolved={", ".join(sorted(unresolved)) or "none returned"}', flush=True)
    return {'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
            'alpine_source': SECDB, 'alpine_sha256': hashlib.sha256(raw).hexdigest(), 'components': results}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('source', type=Path)
    parser.add_argument('receipt', type=Path)
    args = parser.parse_args()
    try:
        result = query(args.source)
        with args.receipt.open('x') as out:
            json.dump(result, out, sort_keys=True, indent=2)
            out.write('\n')
        require(not any(row['unresolved'] for row in result['components'].values()),
                'unresolved native advisory matches require applicability review')
        print('Native version-specific advisory queries completed without unresolved matches; not a reachability finding')
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError) as error:
        raise SystemExit('Native advisory evidence incomplete or unresolved (' + type(error).__name__ + ')') from None
