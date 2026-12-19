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
# Canonical identities of the primary CVE records individually reviewed for
# FFmpeg 9.1. The identity covers status, title/descriptions, affected scope,
# weaknesses, references and metrics; publication/update timestamps and credits
# are intentionally excluded. A changed record requires a new review.
FFMPEG_REVIEWED_RECORD_SHA256 = {
    'CVE-2026-151018': 'fe734bdb27167300de869ba7a57f6624d28ac1dcc0df39d886c69279fb47a508',
    'CVE-2026-151019': '1c3ca769619748b1c8818a9f487899a759042173a3afe2a0cb2816f8583c43b6',
    'CVE-2026-151020': '08b3aa2e5a522c113e9813fd840b693ed08cca13136b5fa0a1d52783e8691c98',
    'CVE-2026-151021': 'f1af07a1513e314b16d93bc3d1d2b09f36c69114a3463bd73f2ecab4436e87e2',
    'CVE-2026-151022': '4f73f85a935dfa01f821946f78a6239a7b607bf97bf62a0c4b4ecda34a00d7b9',
    'CVE-2026-151023': '379eac72b0e16c761e1ed2563a3b10f342b2dcb67c434f645d5bdbbfb7f26462',
    'CVE-2026-151024': '13ed2adac0a49e3c9100274a4e900965886b799675537f3bca01cf8b0c49856b',
    'CVE-2026-151025': 'c8539e8fe4959939f5276f96d4fd396ad4ef75968282a84c80aa884e417a1e26',
    'CVE-2026-151026': 'b194d5fc00571082ee2af6ebdffe6f55ccfed456ece1c039f818c7a5fce2ce12',
    'CVE-2026-151027': '985fa29bc45f4ce12eb7a792de1087728cb6d5faaadc16ce14ce79b6889eab08',
    'CVE-2026-151028': 'b134461effa70744347fbd1752437f2aa5285bc600c283393991f3ba860f5c13',
    'CVE-2026-151029': '4922f3c96757eb5b3d9a28d423b20c48df5a3483177735fe9f1265397f9c76cf',
    'CVE-2026-151030': '25fbeaca009b1eefaf62aff1859b5be6c31c1664e3a8473f461287c5f4f07920',
    'CVE-2026-151031': 'b21be658cf7e1f3a86a372e270597cca087bd915e6dcaab15030a4bbe0c0e215',
    'CVE-2026-151032': 'e3de6e45894172a21ee70251c3ee1ebd1f2881dd378b2e15d4f56055567f1062',
    'CVE-2026-151033': '50e4d528d35746f0baa99a46dd76c6e9ce00b5931acadbf1676c735f0247bb78',
    'CVE-2026-151034': '639ffa5cb7f6dbfeb33212f150a65123e26f4f9d19e5cc1fb57636f863e6b255',
    'CVE-2026-151035': '3469cd27981f2a5f5bf8d21d6006e76817f21ba0fcdd829d100570b3eefc286d',
    'CVE-2026-151036': '231558493f7571d3664be9530bafb71140288d49e4b78f3301af0bd236085519',
    'CVE-2026-151037': '4c89951fb6cd46b670ac0607c3e9eb822149a314b98f2a5f7f26b71b7f453c5e',
    'CVE-2026-151038': '42f7d010d243cafcbc12fc6a0dc54453110a0fd7b089cf1e29e09084b3590a6f',
    'CVE-2026-151039': 'f519f279f51193cd1fe731d299a57b0bb35889df8d915f7d2d16bc90a63e16c8',
    'CVE-2026-151040': '5c5c398303763b420511cf0b16f2348fb58a47e4f992efe544c075dd24e1c4da',
    'CVE-2026-151041': '1a5f6f9709dc0359a936083795cc3dfc6299ac55ae8460e13e953aa15d4bdd8b',
    'CVE-2026-151042': '83ac2585012898fbb29e7dac5ac1a9cda079b129b855e2c1eb48ac103af3488d',
    'CVE-2026-151043': '766d6f68825bf2b5a9b68f584ff65991359fc05f8a6198de67532c9953c492c4',
    'CVE-2026-151044': '4fd12ae10a899b9094dafd81291c7e0beaaf50a5d8cbd18692022d2828dfac0a',
    'CVE-2026-151045': '4eda68ff006bf2e40bfb7fa49dd79f92591b2e9e2dbb10275534263b6bd117c7',
    'CVE-2025-25468': 'abb6fcbfec901f4a545873a6b2adee25aeb913a752fa00998ceca1a9b4648a06',
    'CVE-2025-25469': '7e21247d4f543ee58f41a43acbdb2f2fbfbe9f1c033431feff0b15d0f8edca27',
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


def ffmpeg_review_matches(version, ids, download=source.fetch, archive=None):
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
    temporary = None
    if archive is None:
        temporary = tempfile.TemporaryDirectory(prefix='ffmpeg-advisory-')
        archive = Path(temporary.name) / name
        download('https://ffmpeg.org/releases/' + name, archive, 'sha256',
                 review['source_sha256'], verify.MAX_FILE)
    try:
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
    finally:
        if temporary is not None:
            temporary.cleanup()
    return matches


def reviewed_record_identity(raw, ident):
    """Hash the material fields of a CVEProject record, excluding metadata churn."""
    record = json.loads(raw)
    metadata = record.get('cveMetadata')
    cna = record.get('containers', {}).get('cna')
    require(type(metadata) is dict and metadata.get('cveId') == ident
            and metadata.get('state') == 'PUBLISHED' and type(metadata.get('assignerShortName')) is str
            and type(cna) is dict and type(cna.get('descriptions')) is list
            and type(cna.get('affected')) is list and type(cna.get('references')) is list,
            'missing or invalid reviewed FFmpeg advisory record')
    material = {'id': ident, 'state': metadata['state'], 'assigner': metadata['assignerShortName']}
    if 'title' in cna:
        require(type(cna['title']) is str, 'invalid reviewed FFmpeg advisory title')
        material['title'] = cna['title']
    require(cna['descriptions'] and all(type(row) is dict and type(row.get('lang')) is str
            and type(row.get('value')) is str for row in cna['descriptions']),
            'missing or malformed reviewed FFmpeg advisory description')
    material['descriptions'] = [{'lang': row['lang'], 'value': row['value']} for row in cna['descriptions']]
    affected = []
    for row in cna['affected']:
        require(type(row) is dict and type(row.get('versions')) is list and row['versions'],
                'missing reviewed FFmpeg affected scope')
        affected.append({key: row[key] for key in ('vendor', 'product', 'repo', 'modules', 'programFiles',
                                                   'versions', 'defaultStatus') if key in row})
    material['affected'] = affected
    material['problemTypes'] = cna.get('problemTypes', [])
    require(all(type(row) is dict and type(row.get('url')) is str
                and type(row.get('tags', [])) is list
                and all(type(tag) is str for tag in row.get('tags', [])) for row in cna['references']),
            'malformed reviewed FFmpeg advisory references')
    material['references'] = [{'url': row['url'], 'tags': row.get('tags', [])} for row in cna['references']]
    require(material['references'], 'missing reviewed FFmpeg advisory references')
    material['metrics'] = cna.get('metrics', [])

    def stable(value):
        if type(value) is list:
            values = [stable(item) for item in value]
            return sorted(values, key=lambda item: json.dumps(item, sort_keys=True, separators=(',', ':'), ensure_ascii=False))
        if type(value) is dict:
            return {key: stable(value[key]) for key in sorted(value)}
        return value

    encoded = json.dumps(stable(material), sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()
    return hashlib.sha256(encoded).hexdigest()


def reviewed_record_identities(fetch_bytes, retained=None):
    """Require the authoritative reviewed records to match their approved material pins."""
    result = {}
    for ident, expected in FFMPEG_REVIEWED_RECORD_SHA256.items():
        year = ident[4:8]
        shard = '151xxx' if year == '2026' else '25xxx'
        raw = fetch_bytes(f'https://raw.githubusercontent.com/CVEProject/cvelistV5/main/cves/{year}/{shard}/{ident}.json')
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


def vendor_scope(payload, origins):
    """Keep every original vendor entry for each actual component, not other packages."""
    for origin in origins:
        alpine_fixes(payload, origin)
    return {'distroversion': payload['distroversion'], 'reponame': payload['reponame'],
            'packages': sorted((row for row in payload['packages'] if row['pkg']['name'] in origins),
                               key=lambda row: row['pkg']['name'])}


def observations(components, raw, *, records=maintenance.nvd_records, fetch_bytes=maintenance.fetch_bytes):
    """Complete current scope from the existing authoritative sources."""
    payload = json.loads(raw)
    observed = {'alpine': vendor_scope(payload, set(components) - {'ffmpeg'}), 'nvd': {}, 'cna': {}}
    for origin, (_, product, upstream) in components.items():
        cpe = f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*'
        observed['nvd'][origin] = nvd_inventory(records(cpe))
    if 'ffmpeg' in components and components['ffmpeg'][0] == FFMPEG_REVIEW['version']:
        reviewed_record_identities(fetch_bytes, retained=observed['cna'])
    return observed


def observation_projection(item, components):
    """Validate complete retained scope, and compare material CNA fingerprints.

    NVD records are compared conservatively in full; unrelated Alpine packages
    and nonmaterial CNA metadata changes do not force a new candidate.
    """
    require(type(item) is dict and set(item) == {'alpine', 'nvd', 'cna'} and
            type(item['nvd']) is dict and set(item['nvd']) == set(components) and
            type(item['cna']) is dict, 'incomplete native raw advisory observations')
    origins = set(components) - {'ffmpeg'}
    require(item['alpine'] == vendor_scope(item['alpine'], origins), 'invalid vendor observation scope')
    for rows in item['nvd'].values():
        require(type(rows) is dict and rows == nvd_inventory(list(rows.values())), 'invalid NVD observation scope')
    expected = FFMPEG_REVIEWED_RECORD_SHA256 if ('ffmpeg' in components and
                components['ffmpeg'][0] == FFMPEG_REVIEW['version']) else {}
    require(set(item['cna']) == set(expected), 'incomplete reviewed CNA observations')
    cna = {ident: reviewed_record_identity(json.dumps(record), ident) for ident, record in item['cna'].items()}
    require(cna == expected, 'reviewed CNA observation changed')
    return {'alpine': item['alpine'], 'nvd': item['nvd'], 'cna': cna}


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
    raw = fetch_bytes(SECDB)
    current = {'observations': observations(components, raw, records=records, fetch_bytes=fetch_bytes),
               'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z')}
    compare_observations(previous, current, now or dt.datetime.now(dt.timezone.utc), components)
    return current


def query(directory, nvd=None, fetch_bytes=maintenance.fetch_bytes, components=None,
          ffmpeg_review=ffmpeg_review_matches, reviewed_record_fetch=None, ffmpeg_archive=None,
          records=maintenance.nvd_records):
    components = identities() if components is None else components
    print('Retrieving pinned Alpine v3.24 security inventory', flush=True)
    raw = fetch_bytes(SECDB)
    payload = json.loads(raw)
    # Production always retains raw scoped records; the ID-only injection is
    # for offline tests and cannot produce a current admissible receipt.
    observed = observations(components, raw, records=records, fetch_bytes=reviewed_record_fetch or fetch_bytes) if nvd is None else None
    results = {}
    for origin, (version, product, upstream) in components.items():
        print(f'Querying pinned {origin} {version} advisory inputs', flush=True)
        cpe = f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*'
        ids = (sorted(ident for ident, record in observed['nvd'][origin].items()
                      if record['vulnStatus'] != 'Rejected') if observed is not None else nvd(cpe))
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
        upstream_fixed = (ffmpeg_review(version, ids, archive=ffmpeg_archive)
                          if origin == 'ffmpeg' and ffmpeg_archive is not None
                          else ffmpeg_review(version, ids) if origin == 'ffmpeg' else set())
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
        if origin == 'ffmpeg' and version == FFMPEG_REVIEW['version'] and (
                observed is not None or reviewed_record_fetch is not None):
            record_identities = (observation_projection(observed, components)['cna'] if observed is not None
                                 else reviewed_record_identities(reviewed_record_fetch or fetch_bytes))
            require(set(record_identities) <= set(ids),
                    'reviewed FFmpeg advisory applicability changed; independent reassessment required')
            results[origin]['reviewed_record_sha256'] = record_identities
        if upstream_fixed or pending:
            results[origin]['upstream_fix_evidence'] = {key: value for key, value in FFMPEG_REVIEW.items() if key != 'advisories'}
        print(f'{origin} {version}: upstream matches={len(ids)}, vendor-confirmed fixes={len(set(ids) & fixed)}, reviewed upstream fixes={len(upstream_fixed)}, build exclusions pending={len(pending)}, unresolved={", ".join(sorted(unresolved)) or "none returned"}', flush=True)
    pending = any(row['excluded_pending'] for row in results.values())
    return {'state': 'pending' if pending else 'final',
            'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z'),
            'alpine_source': SECDB, 'alpine_sha256': hashlib.sha256(raw).hexdigest(), 'components': results,
            **({'observations': observed} if observed is not None else {})}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('source', type=Path)
    parser.add_argument('receipt', type=Path)
    parser.add_argument('--ffmpeg-source', type=Path,
                        help='verified pinned FFmpeg source archive used by the same-run native build')
    args = parser.parse_args()
    try:
        result = query(args.source, ffmpeg_archive=args.ffmpeg_source)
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
