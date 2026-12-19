#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Conservative advisory evidence for the pinned FFmpeg decoder source.

Use the existing NVD client and the reviewed CNA records, not Go binary
discovery. A version match requires a reviewed upstream fix. Source-only build
exclusions remain pending until exact architecture configuration and final
linker evidence resolve them. Unknown matches fail closed. The linked Debian
runtime inputs are assessed separately by debian-security.py. This is not
reachability analysis or a guarantee of absence of vulnerabilities.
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

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE.parent))


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


verify = load('decoder_verify', HERE / 'verify-artifacts.py')
maintenance = load('maintenance_report', HERE.parent / 'maintenance-report.py')
CVE = r'CVE-\d{4}-\d{4,}'

import security_policy
ADVISORY_LIMIT = 8 * 1024 * 1024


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
    'CVE-2026-151019': ('f_drawgraph.o', ('DRAWGRAPH', 'ADRAWGRAPH'), '05ce3a9da55f606f00abe9efe8a589513870e4c6'),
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
    'CVE-2026-151044': ('vf_histogram.o', ('HISTOGRAM', 'THISTOGRAM'), '723ffeeaae08b03ccdf247b74741b6a2f4ea3496'),
    'CVE-2026-151045': ('src_movie.o', ('MOVIE', 'AMOVIE'), '887f4aeb04ce588bcd717e85b52f8f905878b12d'),
}
# Decision identities of the primary CVE records individually reviewed for
# FFmpeg 9.1: state, assigner, affected scope and the cited fix commits and
# source locations (see reviewed_record_identity). A change to any of them
# requires a new review.
FFMPEG_REVIEWED_RECORD_SHA256 = {
    'CVE-2026-151018': '93f882fc9a55b962e52511a779ddf031e723143c2d820ef08e523026fcb68263',
    'CVE-2026-151019': '0ede6abf4bb17dcf02680a6bb4ca60a3288f1cdba0ad24e0b9303642bd61274e',
    'CVE-2026-151020': 'fd1155074c18a1e4b5e91a6f5107f7ecab43d5495df80d18cbad82c6fd3f91f3',
    'CVE-2026-151021': 'c825a5e12446010bd848561193da3119e58509ee301995f3819d27d38d2fc85b',
    'CVE-2026-151022': '95efa9eecc3f5786a260970b73b3794beee6028c6ebeeba8fb37ff1c2b77df22',
    'CVE-2026-151023': 'e333175a761021713e7fc2eba405fca4061e9879912f5be591e5f3834411d306',
    'CVE-2026-151024': 'e535c2cbfbb002712c2bee84fa8f2b5ffb56035f3672279f32e9b3c04deaea10',
    'CVE-2026-151025': 'a6fcd5aba67972b2b7250a63d7535ea31801f80ec7bda9c85a3a741a4183c58e',
    'CVE-2026-151026': '12c4d31e8e90cf1effdc3387da59bac2f7bf3524e14e0221c66d2a1a8626f702',
    'CVE-2026-151027': 'ea50bc8f1abb061a111e70254600b0c2180958ae3f39cdef6cf24811c047e98f',
    'CVE-2026-151028': '5cdfc56d880f376a16ef5f1e6a6cbe6bb775fecbff58daa03381c239ef43a3d3',
    'CVE-2026-151029': '173d495a9ca750932bdb411393ea98eb6663972b27a1da6248bbb9b906deb49b',
    'CVE-2026-151030': 'be71c5f165996cb52a646d551bf31b8d5e82e7cad9e50781ba8d9568576f3db3',
    'CVE-2026-151031': 'fb3afb9a361fb71095ac4489822b202302d6aa8edb626258044c59b76a318920',
    'CVE-2026-151032': '133e3359a93f5bb7d8e030a74e329bdf5decf21e6769f634a751fe9a105b5c6b',
    'CVE-2026-151033': '5b35c348a5d7f244d98b28a0cf3078a201099947edd909f325d5c6a6aef48f1f',
    'CVE-2026-151034': '628c1bd9b1927fb4d75eec202cd550bf4755a1ac021578ebf3a8ac4f79c18085',
    'CVE-2026-151035': '2952ed2615d4fe0d0d4e938b5a3c4ed14092cc3e92de01407b94903ee9389475',
    'CVE-2026-151036': '1404f982a0684d784eb76589e2d1d6b03bc3bd572cbd77633749d119d2916d39',
    'CVE-2026-151037': '35021eb201ee0421ebd71b9eecb0e23c15724a458bf80168d0ded3e4c9f06f3a',
    'CVE-2026-151038': '8341daa53c8454d93543e32dad1d79ee33d7a49eb4a7e0d17ebddcc609740dcb',
    'CVE-2026-151039': 'b94d95a0403eb42157b29afe72e5ebcf734b94e6b56e17211e0015b33bf99a3d',
    'CVE-2026-151040': 'afb15c8b84aee39d1786636d0dd3b1560d22d47a62370e55fc1738f562ea3c03',
    'CVE-2026-151041': '617d5e75f0bd56cd255798ecbb25c65ca3ba7bfe053185b6d6ff3edcd62c4760',
    'CVE-2026-151042': 'a1fb3199fe136f6974f16fec53a2119cc4f76a44bc96eae939552a62ef580960',
    'CVE-2026-151043': '4b71c2edeb3c5ecd9741dfe3a1e1e7e4b6c12d02515577af96b1b0f6297c2995',
    'CVE-2026-151044': '6eb720acd9adf357e9840218795fc988736fc511cd408b434107e20eb86d4dea',
    'CVE-2026-151045': '67e0ef7426b3974384d4708327752c34aef0601a561cf5de8f0be6ce712e835d',
    'CVE-2025-25468': '30d25a7d10b297e93e102d7f951dd78f2c9b85d56470c6e96ae066f48f51173b',
    'CVE-2025-25469': '3cccf8b114e1080fb73a061d9842fb83fe5478cc19c793e6f8feb0418e08dc51',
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


def ffmpeg_review_matches(version, ids, archive):
    review = FFMPEG_REVIEW
    matches = set(ids) & set(review['advisories'])
    relevant = matches | (set(ids) & set(FFMPEG_EXCLUSIONS))
    if not relevant or version != review['version']:
        return set()
    name = 'ffmpeg-' + version + '.tar.xz'
    if (verify.SOURCE.get(name) != review['source_sha256']
            or verify.sha((HERE / 'ffmpeg.patch').read_bytes()) != review['patch_sha256']):
        return set()
    # Recheck the exact verified archive and reviewed source member. Native
    # build admission additionally verifies the release signature and recipe.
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


def reviewed_record_identity(raw, ident):
    """Hash the decision-relevant fields of a CVEProject record.

    The review decides from the record's state, assigner, affected product and
    version ranges, and the cited fix commits and affected source locations.
    Wording, titles, weakness and score metadata, credits, timestamps and
    other reference links can change without changing that decision.
    """
    record = json.loads(raw)
    metadata = record.get('cveMetadata')
    cna = record.get('containers', {}).get('cna')
    require(type(metadata) is dict and metadata.get('cveId') == ident
            and metadata.get('state') == 'PUBLISHED' and type(metadata.get('assignerShortName')) is str
            and type(cna) is dict and type(cna.get('descriptions')) is list
            and type(cna.get('affected')) is list and type(cna.get('references')) is list,
            'missing or invalid reviewed FFmpeg advisory record')
    require(cna['descriptions'] and all(type(row) is dict and type(row.get('lang')) is str
            and type(row.get('value')) is str for row in cna['descriptions']),
            'missing or malformed reviewed FFmpeg advisory description')
    material = {'id': ident, 'state': metadata['state'], 'assigner': metadata['assignerShortName']}
    affected = []
    for row in cna['affected']:
        require(type(row) is dict and type(row.get('versions')) is list and row['versions'],
                'missing reviewed FFmpeg affected scope')
        affected.append({key: row[key] for key in ('vendor', 'product', 'repo', 'modules', 'programFiles',
                                                   'versions', 'defaultStatus') if key in row})
    material['affected'] = affected
    require(all(type(row) is dict and type(row.get('url')) is str for row in cna['references']),
            'malformed reviewed FFmpeg advisory references')
    require(cna['references'], 'missing reviewed FFmpeg advisory references')
    material['code'] = sorted({row['url'] for row in cna['references']
                               if re.search(r'/(?:commit|commitdiff|blob)/|[?;]a=commit', row['url'])})

    def stable(value):
        if type(value) is list:
            values = [stable(item) for item in value]
            return sorted(values, key=lambda item: json.dumps(item, sort_keys=True, separators=(',', ':'), ensure_ascii=False))
        if type(value) is dict:
            return {key: stable(value[key]) for key in sorted(value)}
        return value

    encoded = json.dumps(stable(material), sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()
    return hashlib.sha256(encoded).hexdigest()


def cve_record_url(ident):
    """CVEProject cvelistV5 location: cves/YEAR/<sequence // 1000>xxx/ID.json."""
    match = re.fullmatch(r'CVE-(\d{4})-(\d{4,})', ident)
    require(match is not None, 'invalid CVE identifier')
    year, sequence = match.groups()
    return (f'https://raw.githubusercontent.com/CVEProject/cvelistV5/main/cves/{year}/'
            f'{int(sequence) // 1000}xxx/{ident}.json')


def reviewed_record_identities(fetch_bytes, retained=None):
    """Require the authoritative reviewed records to match their approved material pins."""
    result = {}
    for ident, expected in FFMPEG_REVIEWED_RECORD_SHA256.items():
        raw = fetch_bytes(cve_record_url(ident))
        actual = reviewed_record_identity(raw, ident)
        require(actual == expected, 'reviewed FFmpeg advisory material changed; independent reassessment required')
        result[ident] = actual
        if retained is not None:
            retained[ident] = json.loads(raw)
    return result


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


def identities():
    ffmpeg = maintenance.pinned(r'/releases/ffmpeg-(\d+\.\d+(?:\.\d+)?)\.tar\.xz', (HERE / 'fetch-source.sh').read_text())
    return {'ffmpeg': (ffmpeg, 'ffmpeg:ffmpeg', ffmpeg)}


def nvd_inventory(records):
    """Retain the complete returned advisory objects, including rejected records."""
    require(type(records) is list and len(records) <= 20000, 'invalid NVD record inventory')
    result = {}
    for record in records:
        require(type(record) is dict and type(record.get('id')) is str and
                re.fullmatch(CVE, record['id']) and record['id'] not in result and
                type(record.get('vulnStatus')) is str and
                all(type(record.get(key)) is list for key in ('descriptions', 'configurations', 'references')),
                'invalid or duplicate NVD record')
        result[record['id']] = record
    return dict(sorted(result.items()))


def observations(components, *, records=maintenance.nvd_records, fetch_bytes=maintenance.fetch_bytes):
    """Complete current scope from the existing authoritative sources."""
    observed = {'nvd': {}, 'cna': {}}
    for origin, (_, product, upstream) in components.items():
        cpe = f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*'
        observed['nvd'][origin] = nvd_inventory(records(cpe))
    if 'ffmpeg' in components and components['ffmpeg'][0] == FFMPEG_REVIEW['version']:
        reviewed_record_identities(fetch_bytes, retained=observed['cna'])
    return observed


def observation_projection(item, components):
    """Validate complete retained scope, and compare material CNA fingerprints.

    NVD records are compared conservatively in full; nonmaterial CNA metadata
    changes do not force a new candidate.
    """
    require(type(item) is dict and set(item) == {'nvd', 'cna'} and
            type(item['nvd']) is dict and set(item['nvd']) == set(components) and
            type(item['cna']) is dict, 'incomplete native raw advisory observations')
    for rows in item['nvd'].values():
        require(type(rows) is dict and rows == nvd_inventory(list(rows.values())), 'invalid NVD observation scope')
    expected = FFMPEG_REVIEWED_RECORD_SHA256 if ('ffmpeg' in components and
                components['ffmpeg'][0] == FFMPEG_REVIEW['version']) else {}
    require(set(item['cna']) == set(expected), 'incomplete reviewed CNA observations')
    cna = {ident: reviewed_record_identity(json.dumps(record), ident) for ident, record in item['cna'].items()}
    require(cna == expected, 'reviewed CNA observation changed')
    return {'nvd': item['nvd'], 'cna': cna}


def compare_observations(previous, current, now, components):
    def source_receipt(item):
        observed = item['observations']
        return {'native': {'raw_sha256': security_policy.fingerprint(observed),
                           'content_sha256': security_policy.fingerprint(observation_projection(observed, components)),
                           'retrieved_at': item['retrieved']}}
    security_policy.current_sources(source_receipt(current), {'native'}, now, release=True,
                                    previous=source_receipt(previous))


def refresh(previous, *, records=maintenance.nvd_records, fetch_bytes=maintenance.fetch_bytes, now=None):
    """Fresh read-only comparison; the caller checks exact candidate and source first."""
    components = identities()
    current = {'observations': observations(components, records=records, fetch_bytes=fetch_bytes),
               'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z')}
    compare_observations(previous, current, now or dt.datetime.now(dt.timezone.utc), components)
    return current


def query(ffmpeg_archive, nvd=None, fetch_bytes=maintenance.fetch_bytes, components=None,
          ffmpeg_review=ffmpeg_review_matches, reviewed_record_fetch=None, records=maintenance.nvd_records):
    components = identities() if components is None else components
    require(set(components) == {'ffmpeg'}, 'unexpected native advisory components')
    # Production always retains raw scoped records; the ID-only injection is
    # for offline tests and cannot produce a current admissible receipt.
    observed = observations(components, records=records, fetch_bytes=reviewed_record_fetch or fetch_bytes) if nvd is None else None
    version, product, upstream = components['ffmpeg']
    print(f'Querying pinned ffmpeg {version} advisory inputs', flush=True)
    cpe = f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*'
    ids = (sorted(ident for ident, record in observed['nvd']['ffmpeg'].items()
                  if record['vulnStatus'] != 'Rejected') if observed is not None else nvd(cpe))
    require(type(ids) is list and len(ids) == len(set(ids)) and all(re.fullmatch(CVE, ident) for ident in ids),
            'invalid native upstream advisory inventory')
    upstream_fixed = ffmpeg_review(version, ids, ffmpeg_archive)
    require(upstream_fixed <= set(ids), 'invalid reviewed advisory inventory')
    reviewed = version == FFMPEG_REVIEW['version']
    patch_matches = (verify.SOURCE.get('ffmpeg-9.1.tar.xz') == FFMPEG_REVIEW['source_sha256']
                     and verify.sha((HERE / 'ffmpeg.patch').read_bytes()) == FFMPEG_REVIEW['patch_sha256'])
    pending = set(ids) & set(FFMPEG_EXCLUSIONS) if reviewed and patch_matches else set()
    unresolved = set(ids) - upstream_fixed - pending
    row = {'version': version, 'cpe': cpe, 'upstream_matches': sorted(ids),
           'upstream_fixed_matches': sorted(upstream_fixed),
           'excluded_pending': sorted(pending), 'unresolved': sorted(unresolved)}
    if reviewed and (observed is not None or reviewed_record_fetch is not None):
        record_identities = (observation_projection(observed, components)['cna'] if observed is not None
                             else reviewed_record_identities(reviewed_record_fetch))
        require(set(record_identities) <= set(ids),
                'reviewed FFmpeg advisory applicability changed; independent reassessment required')
        row['reviewed_record_sha256'] = record_identities
    if upstream_fixed or pending:
        row['upstream_fix_evidence'] = {key: value for key, value in FFMPEG_REVIEW.items() if key != 'advisories'}
    print(f'ffmpeg {version}: upstream matches={len(ids)}, reviewed upstream fixes={len(upstream_fixed)}, build exclusions pending={len(pending)}, unresolved={", ".join(sorted(unresolved)) or "none returned"}', flush=True)
    return {'state': 'pending' if pending else 'final',
            'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
            'components': {'ffmpeg': row},
            **({'observations': observed} if observed is not None else {})}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('receipt', type=Path)
    parser.add_argument('--ffmpeg-source', type=Path, required=True,
                        help='verified pinned FFmpeg source archive used by the same-run native build')
    args = parser.parse_args()
    try:
        result = query(args.ffmpeg_source)
        encoded = (json.dumps(result, sort_keys=True, separators=(',', ':'), allow_nan=False) + '\n').encode()
        require(0 < len(encoded) <= ADVISORY_LIMIT, 'native advisory evidence exceeds limit')
        with args.receipt.open('xb') as out:
            out.write(encoded)
        require(not any(row['unresolved'] for row in result['components'].values()),
                'unresolved native advisory matches require applicability review')
        print('Native version-specific advisory queries completed without unresolved matches; not a reachability finding')
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError) as error:
        raise SystemExit('Native advisory evidence incomplete or unresolved ('
                         + type(error).__name__ + ': ' + diagnostic_detail(error) + ')') from None
