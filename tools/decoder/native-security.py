#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Conservative advisory evidence for the pinned native decoder inputs.

Use the existing NVD client and the Alpine branch's security fixes, not Go
binary discovery. A version match requires review unless both the exact
Alpine source recipe and the current branch database identify its fix.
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


def query(directory, nvd=maintenance.nvd_matches, fetch_bytes=maintenance.fetch_bytes, components=None):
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
        unresolved = (set(ids) - fixed) | vendor_only
        results[origin] = {'version': version, 'cpe': cpe, 'upstream_matches': sorted(ids),
                           'vendor_fixed_matches': sorted(set(ids) & fixed), 'unresolved': sorted(unresolved)}
        print(f'{origin} {version}: upstream matches={len(ids)}, vendor-confirmed fixes={len(set(ids) & fixed)}, unresolved={", ".join(sorted(unresolved)) or "none returned"}', flush=True)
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
    except (OSError, ValueError, KeyError, TypeError) as error:
        raise SystemExit('Native advisory evidence incomplete or unresolved (' + type(error).__name__ + ')') from None
