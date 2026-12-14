#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Conservative advisory evidence for the pinned native decoder inputs.

Use the existing NVD client and the Alpine branch's security fixes, not Go
binary discovery. A version match requires a reviewed upstream fix or vendor
backport. Source-only build exclusions remain pending until exact architecture
configuration and final linker evidence resolve them. Unknown matches fail closed.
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


# CVE-2025-25468 and CVE-2025-25469 cite d5873b; FFmpeg n9.1 (74e4393)
# contains that commit and the signed release archive contains the correction.
# CVE-2026-151033 is separately bound to its hflip commit and source below.
# https://github.com/FFmpeg/FFmpeg/commit/d5873be583ada9e1fb887e2fe8dcfd4b12e0efcd
# https://security-tracker.debian.org/tracker/CVE-2025-25468
# https://security-tracker.debian.org/tracker/CVE-2025-25469
# Never transfer this assessment to another source or local patch revision.
FFMPEG_REVIEW = {
    'version': '9.1',
    'source_sha256': '1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433',
    'patch_sha256': 'a7fc0506e9c469bd5271e4c30b2c038e1ee321215f2b619c3e9c9258ac5db144',
    'release_commit': '74e4393595cf2b5857f0da925c4e0dd74ea306e5',
    'fix_commit': 'd5873be583ada9e1fb887e2fe8dcfd4b12e0efcd',
    'fixed_source_sha256': '628a965e70e3b547eddf78e1b226f85025c466030891e734e1a1e7452028e6d3',
    'hflip_fix_commit': '24f8e5dc69c12bb0eb8bcf471ff00fbb0c9ac49d',
    'hflip_fixed_source_sha256': 'a326235d4220e1a471405cea7c9c3e718a0d1e5a8eb47db2c4bfcbc54c804ed6',
    'advisories': ('CVE-2025-25468', 'CVE-2025-25469', 'CVE-2026-151033'),
}

# Individually reviewed current advisories whose affected implementation is
# excluded from the exact constrained build. The generated configuration and
# final linker map must prove absence for each architecture; this list alone
# never resolves a match. Entries mirror the upstream libavfilter Makefile.
FFMPEG_EXCLUSIONS = {
    'CVE-2026-151018': ('af_tremolo.o', ('TREMOLO',), '210ba2af5399d855005403c9c39b7e5dff398e1b'),
    'CVE-2026-151019': ('f_drawgraph.o', ('DRAWGRAPH',), '05ce3a9da55f606f00abe9efe8a589513870e4c6'),
    'CVE-2026-151020': ('vf_v360.o', ('V360',), '4ed89a0341adf4905114ac1505766377fe599a7f'),
    'CVE-2026-151021': ('vf_v360.o', ('V360',), 'a577ebf55e5dd468c235695922cfee8cfc52e495'),
    'CVE-2026-151022': ('af_ladspa.o', ('LADSPA',), 'bcfc4cc54158c25c939cb7f1805642fe99458ab4'),
    'CVE-2026-151023': ('af_flanger.o', ('FLANGER',), '715069d6abe33632ee4aa4cf210431dfd9ef89d8'),
    'CVE-2026-151024': ('af_vibrato.o', ('VIBRATO',), '881632cc3fbd423662b61a84191d91b147219bf7'),
    'CVE-2026-151025': ('vf_stereo3d.o', ('STEREO3D',), 'de6211144603d4c08c01e0e7d792be6dfa62e93f'),
    'CVE-2026-151026': ('af_mcompand.o', ('MCOMPAND',), 'd7fb8b4fdc7848240be3f1c0e0f32a93422bc430'),
    'CVE-2026-151027': ('vf_drawvg.o', ('DRAWVG',), '45d62dcfadfb1b2f80a15215530f3359d36bc64b'),
    'CVE-2026-151028': ('vf_vaguedenoiser.o', ('VAGUEDENOISER',), '704f413cbb60f97b53ec8948cb2c6f59e245ee25'),
    'CVE-2026-151029': ('avf_showfreqs.o', ('SHOWFREQS',), '755c82c504e32687968fb4105ee421e6e40adc87'),
    'CVE-2026-151030': ('af_headphone.o', ('HEADPHONE',), '9acd76886c31b7f6c080aec534466ca089c64191'),
    'CVE-2026-151031': ('textutils.o', ('DRAWTEXT', 'DRAWVG', 'QRENCODE', 'QRENCODESRC'), '011baa89389d773827390f5daaa8abd046fae8db'),
    'CVE-2026-151032': ('af_aecho.o', ('AECHO',), '247b6b1188bfc0054c16676a1424e9f3b21339d2'),
    'CVE-2026-151034': ('avf_showvolume.o', ('SHOWVOLUME',), '57a107985b6d76092a9aee5ec6585e22844ff7d6'),
    'CVE-2026-151035': ('vf_removelogo.o', ('REMOVELOGO',), 'b417e46f5fe2a93c61ab7dcd52e08af8353b558a'),
    'CVE-2026-151036': ('vf_waveform.o', ('WAVEFORM',), '5f98a8ba3cb427bfa8bc721dc15659cdb0ab4305'),
    'CVE-2026-151037': ('vf_smartblur.o', ('SMARTBLUR',), '96d5c3c2758623e1d73bb0231f93109797c5d9ca'),
    'CVE-2026-151038': ('vf_removegrain.o', ('REMOVEGRAIN',), 'b7703db483449202fe7cfa2327e41af0ef77a339'),
    'CVE-2026-151039': ('vf_swapuv.o', ('SWAPUV',), 'b9cdad4deff361ade1bc8fac5a9aa8256734f07f'),
    'CVE-2026-151040': ('af_headphone.o', ('HEADPHONE',), '139484ae0098d5919be380191beaa75c511c5571'),
    'CVE-2026-151041': ('vf_dctdnoiz.o', ('DCTDNOIZ',), '70ff007fe1ec7526c099830304f638926af501bc'),
    'CVE-2026-151042': ('vf_dctdnoiz.o', ('DCTDNOIZ',), '8bebb7767c5f3b7d7ff0b80979550a876c7f42b6'),
    'CVE-2026-151043': ('af_vibrato.o', ('VIBRATO',), 'f87a7bf531a9fbd7f62f698fe09c78604ff1faa1'),
    'CVE-2026-151044': ('vf_histogram.o', ('HISTOGRAM',), '723ffeeaae08b03ccdf247b74741b6a2f4ea3496'),
    'CVE-2026-151045': ('src_movie.o', ('MOVIE', 'AMOVIE'), '887f4aeb04ce588bcd717e85b52f8f905878b12d'),
}
EXCLUSION_RATIONALE = 'Reviewed CNA record and cited upstream change; affected object is absent from the exact architecture-specific FFmpeg component.'
HFLIP_OLD_LINE = b'    s->bayer_plus1    = !!(pix_desc->flags & AV_PIX_FMT_FLAG_BAYER) + 1;\n'
HFLIP_NEW_LINE = b'    s->bayer_plus1    = (pix_desc->flags & AV_PIX_FMT_FLAG_BAYER && !(inlink->w & 1)) + 1;\n'


def reviewed_hflip_source(source_bytes):
    """Apply the one reviewed hflip line change to the pinned release member."""
    hunk = (b'--- a/libavfilter/vf_hflip.c\n+++ b/libavfilter/vf_hflip.c\n'
            b'@@ -73 +73 @@\n-' + HFLIP_OLD_LINE + b'+' + HFLIP_NEW_LINE)
    require(hunk in (HERE / 'ffmpeg.patch').read_bytes(), 'FFmpeg reviewed hflip patch hunk mismatch')
    require(source_bytes.count(HFLIP_OLD_LINE) == 1 and HFLIP_NEW_LINE not in source_bytes,
            'FFmpeg reviewed hflip source preimage mismatch')
    return source_bytes.replace(HFLIP_OLD_LINE, HFLIP_NEW_LINE, 1)


def ffmpeg_review_matches(version, ids, download=source.fetch):
    review = FFMPEG_REVIEW
    matches = set(ids) & set(review['advisories'])
    relevant = matches | (set(ids) & set(FFMPEG_EXCLUSIONS))
    if not relevant or version != review['version']:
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
            path, digest = ('libavformat/iamf_parse.c', review['fixed_source_sha256'])
            member = tar.getmember('ffmpeg-' + version + '/' + path)
            require(member.isfile() and 0 < member.size <= 1024 * 1024, 'invalid reviewed FFmpeg source member')
            with tar.extractfile(member) as stream:
                require(hashlib.sha256(stream.read()).hexdigest() == digest,
                        'FFmpeg reviewed fix source mismatch: iamf_parse.c')

            path = 'libavfilter/vf_hflip.c'
            member = tar.getmember('ffmpeg-' + version + '/' + path)
            require(member.isfile() and 0 < member.size <= 1024 * 1024, 'invalid reviewed FFmpeg source member')
            with tar.extractfile(member) as stream:
                patched = reviewed_hflip_source(stream.read())
                require(hashlib.sha256(patched).hexdigest() == review['hflip_fixed_source_sha256'],
                        'FFmpeg reviewed fix source mismatch: vf_hflip.c')
    return matches


def require(ok, message):
    if not ok:
        raise ValueError(message)


def diagnostic_detail(error):
    detail = str(error)
    # CI logs are public. Keep diagnostics bounded and exclude URLs, paths,
    # response bodies and control characters from upstream failures.
    if not detail.isascii() or not re.fullmatch(r'[A-Za-z0-9 .,:;()=_-]{1,160}', detail):
        return 'details withheld'
    return detail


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
    print('Retrieving pinned Alpine v3.24 security inventory', flush=True)
    raw = fetch_bytes(SECDB)
    payload = json.loads(raw)
    results = {}
    for origin, (version, product, upstream) in components.items():
        print(f'Querying pinned {origin} {version} advisory inputs', flush=True)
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
        patch_matches = (verify.SOURCE.get('ffmpeg-9.1.tar.xz') == FFMPEG_REVIEW['source_sha256']
                         and verify.sha((HERE / 'ffmpeg.patch').read_bytes()) == FFMPEG_REVIEW['patch_sha256'])
        pending = (set(ids) & set(FFMPEG_EXCLUSIONS)
                   if origin == 'ffmpeg' and version == FFMPEG_REVIEW['version'] and patch_matches else set())
        unresolved = (set(ids) - fixed - upstream_fixed - pending) | vendor_only
        results[origin] = {'version': version, 'cpe': cpe, 'upstream_matches': sorted(ids),
                           'vendor_fixed_matches': sorted(set(ids) & fixed),
                           'upstream_fixed_matches': sorted(upstream_fixed),
                           'excluded_pending': sorted(pending), 'unresolved': sorted(unresolved)}
        if upstream_fixed or pending:
            results[origin]['upstream_fix_evidence'] = {key: value for key, value in FFMPEG_REVIEW.items() if key != 'advisories'}
        print(f'{origin} {version}: upstream matches={len(ids)}, vendor-confirmed fixes={len(set(ids) & fixed)}, reviewed upstream fixes={len(upstream_fixed)}, build exclusions pending={len(pending)}, unresolved={", ".join(sorted(unresolved)) or "none returned"}', flush=True)
    pending = any(row['excluded_pending'] for row in results.values())
    return {'state': 'pending' if pending else 'final',
            'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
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
        raise SystemExit('Native advisory evidence incomplete or unresolved ('
                         + type(error).__name__ + ': ' + diagnostic_detail(error) + ')') from None
