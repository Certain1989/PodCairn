#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Current Debian advisory assessment for the exact linked native decoder.

The source package version, not the upstream or binary version, is compared
using dpkg. Open, undetermined, missing-suite and unknown states are never
silently suppressed. Debian's no-DSA designation is not a fix. Reports are
component-level inputs to review, not proof of affected code in a static ELF.
"""
import argparse
import datetime as dt
import hashlib
from functools import lru_cache
import json
from pathlib import Path, PurePosixPath
import tarfile
import re
import runpy
import subprocess

import security_policy

URL = 'https://security-tracker.debian.org/tracker/data/json'
SUITE = 'trixie'
LIMIT = 256 * 1024 * 1024
CLOSURE_LIMIT = 4 * 1024 * 1024
GLIBC_DISPUTE_REVIEW = Path(__file__).with_name('debian-glibc-review.json')
# The reviewed decoder launch contract (fixed path, arguments and LC_ALL=C).
LAUNCHER = 'pkg/podcairn/decoder_launch.go'
NAME = re.compile(r'[a-z0-9][a-z0-9+.-]*\Z')
VERSION = re.compile(r'[0-9][0-9A-Za-z.+:~\-]*\Z')
ISSUE = re.compile(r'(?:CVE-\d{4}-\d{4,}|TEMP-\d+-[A-Fa-f0-9]+)\Z')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def unique(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, 'duplicate JSON key')
        result[key] = value
    return result


def decode(raw):
    return json.loads(raw, object_pairs_hook=unique,
                      parse_constant=lambda _: require(False, 'invalid JSON constant'))


def read(path, limit):
    require(path.is_file() and not path.is_symlink() and path.stat().st_nlink == 1 and
            0 < path.stat().st_size <= limit, 'invalid evidence file')
    return path.read_bytes()


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def fetch(destination):
    """Use current official HTTPS data; keep exact original bytes and retrieval time."""
    require(not destination.exists(), 'security evidence destination exists')
    destination.mkdir(mode=0o700)
    raw = destination / 'debian-tracker.json'
    try:
        subprocess.run(['curl', '--disable', '--fail', '--silent', '--show-error',
                        '--proto', '=https', '--connect-timeout', '15', '--max-time', '180',
                        '--retry', '2', '--retry-delay', '5', '--retry-all-errors',
                        '--max-filesize', str(LIMIT), '--output', str(raw), URL],
                       check=True, timeout=560)
        data = read(raw, LIMIT)
        tracker = decode(data)
        # An empty/error response or a small subset must not masquerade as the
        # complete Debian tracker. Check the two known native source families.
        validate_tracker(tracker)
        record = {'url': URL, 'suite': SUITE, 'sha256': sha(data), 'bytes': len(data),
                  'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z')}
        with (destination / 'retrieval.json').open('x') as out:
            json.dump(record, out, sort_keys=True)
            out.write('\n')
    except BaseException:
        raw.unlink(missing_ok=True)
        (destination / 'retrieval.json').unlink(missing_ok=True)
        destination.rmdir()
        raise


def validate_tracker(tracker):
    require(type(tracker) is dict and 1000 <= len(tracker) <= 100000 and
            all(type(tracker.get(p)) is dict and tracker[p] for p in ('glibc', 'gcc-14')),
            'missing or incomplete Debian tracker')


def load_tracker(directory, now=None):
    require(directory.is_dir() and not directory.is_symlink() and
            {p.name for p in directory.iterdir()} == {'debian-tracker.json', 'retrieval.json'},
            'unexpected Debian tracker evidence inventory')
    raw = read(directory / 'debian-tracker.json', LIMIT)
    record = decode(read(directory / 'retrieval.json', 4096))
    require(type(record) is dict and set(record) == {'url', 'suite', 'sha256', 'bytes', 'retrieved'} and
            record['url'] == URL and record['suite'] == SUITE and record['sha256'] == sha(raw) and
            type(record['bytes']) is int and record['bytes'] == len(raw), 'Debian tracker identity mismatch')
    require(type(record['retrieved']) is str and re.fullmatch(
        r'20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z', record['retrieved']),
            'invalid retrieval timestamp')
    security_policy.current_sources({'debian-tracker': {
        'raw_sha256': record['sha256'], 'content_sha256': record['sha256'],
        'retrieved_at': record['retrieved']}}, {'debian-tracker'}, now or dt.datetime.now(dt.timezone.utc))
    tracker = decode(raw)
    validate_tracker(tracker)
    return tracker, record


@lru_cache(maxsize=16384)
def version_at_least(version, fixed):
    require(VERSION.fullmatch(version) and VERSION.fullmatch(fixed), 'invalid Debian source version')
    result = subprocess.run(['dpkg', '--compare-versions', version, 'ge', fixed], timeout=10,
                            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    require(result.returncode in (0, 1) and not result.stderr, 'Debian version comparison failed')
    return result.returncode == 0


def identities(closure, arch, role):
    require(type(closure) is dict and set(closure) == {'architecture', 'role', 'packages', 'sources'} and
            closure['architecture'] == arch and closure['role'] == role and
            type(closure['packages']) is list and 0 < len(closure['packages']) <= 2048 and
            type(closure['sources']) is list and 0 < len(closure['sources']) <= 2048,
            'invalid builder closure')
    source_keys = set()
    for row in closure['sources']:
        key = (row['name'], row['version'])
        require(NAME.fullmatch(key[0]) and VERSION.fullmatch(key[1]) and key not in source_keys,
                'invalid or duplicate source identity')
        source_keys.add(key)
    packages = {}
    for row in closure['packages']:
        key = (row['name'], row['architecture'])
        source = (row['source'], row['source_version'])
        require(NAME.fullmatch(key[0]) and key[1] in (arch, 'all') and key not in packages and
                VERSION.fullmatch(row['version']) and source in source_keys and
                re.fullmatch(r'[a-f0-9]{64}', row['sha256']) and
                type(row['bytes']) is int and row['bytes'] > 0,
                'invalid or duplicate binary identity')
        packages[key] = (row['version'], *source)
    require({value[1:] for value in packages.values()} == source_keys, 'orphan source identity')
    return packages, source_keys


def linked_identities(rows, packages):
    result = set()
    for line in rows.splitlines():
        digest, path, package, architecture, version, source, source_version = line.split('\t')
        name, sep, suffix = package.partition(':')
        require(re.fullmatch(r'[a-f0-9]{64}', digest) and path.startswith('/usr/lib/') and
                (not sep or suffix == architecture) and
                packages.get((name, architecture)) == (version, source, source_version),
                'linked package outside exact builder closure')
        result.add((source, source_version))
    require(result and {'glibc', 'gcc-14'} <= {name for name, _ in result}, 'incomplete linked source inventory')
    return result


def assess_source(tracker, source, version):
    issues = tracker.get(source, {})
    require(type(issues) is dict and len(issues) <= 100000, 'invalid Debian source advisory inventory')
    # Absence in the tracker is reported as no recorded issues, not proof of
    # security. A known linked source may not disappear from the inventory.
    if source in ('glibc', 'gcc-14'):
        require(issues, 'known native source absent from Debian tracker')
    results = []
    for ident, item in sorted(issues.items()):
        require(ISSUE.fullmatch(ident) and type(item) is dict and type(item.get('releases')) is dict,
                'invalid Debian advisory record')
        row = item['releases'].get(SUITE)
        # A missing suite for a historical pinned version is not a vendor fix.
        if row is None:
            results.append({'id': ident, 'status': 'unresolved', 'reason': 'missing-suite'})
            continue
        require(type(row) is dict and type(row.get('status')) is str and
                type(row.get('repositories')) is dict and row['repositories'] and
                all(type(v) is str and VERSION.fullmatch(v) for v in row['repositories'].values()),
                'invalid Debian suite advisory record')
        status, fixed = row['status'], row.get('fixed_version')
        if status == 'resolved' and fixed == '0':
            # "0" describes the version present in the archive, not every
            # historical version ever published. Require an exact repository
            # version match before accepting this vendor not-affected result.
            disposition = 'vendor-not-affected' if version in row['repositories'].values() else 'unresolved'
            reason = 'vendor-not-affected' if disposition != 'unresolved' else 'historical-not-affected-unproven'
        elif status == 'resolved' and type(fixed) is str and VERSION.fullmatch(fixed):
            disposition = 'vendor-fixed' if version_at_least(version, fixed) else 'unresolved'
            reason = 'vendor-fixed' if disposition != 'unresolved' else 'older-than-fix'
        else:
            disposition, reason = 'unresolved', 'vendor-' + status if status in ('open', 'undetermined') else 'unknown-status'
        result = {'id': ident, 'status': disposition, 'reason': reason, 'vendor_status': status}
        if type(fixed) is str:
            result['fixed_version'] = fixed
        # Preserve these flags as information only, never automatic waivers.
        for field in ('urgency', 'nodsa', 'nodsa_reason'):
            if field in row:
                require(type(row[field]) is str and len(row[field]) <= 4096, 'invalid Debian advisory flag')
                result[field] = row[field]
        results.append(result)
    return results


def assess(closure_raw, tracker, record, arch, role, linked=None):
    closure = decode(closure_raw)
    packages, source_keys = identities(closure, arch, role)
    selected = source_keys if linked is None else linked_identities(linked, packages)
    require(linked is None or role == 'native', 'linked runtime evidence requires native builder')
    components = [{'source': source, 'version': version, 'issues': assess_source(tracker, source, version)}
                  for source, version in sorted(selected)]
    unresolved = sum(i['status'] == 'unresolved' for row in components for i in row['issues'])
    return {'state': 'unresolved' if unresolved else 'no-unresolved-tracker-records',
            'architecture': arch, 'role': role, 'scope': 'linked-runtime' if linked is not None else 'builder',
            'closure_sha256': sha(closure_raw), 'tracker': record,
            'linked_inputs_sha256': sha(linked.encode()) if linked is not None else None,
            'components': components, 'unresolved': unresolved}


def canonical_digest(value):
    return sha(json.dumps(value, sort_keys=True, separators=(',', ':'), ensure_ascii=True).encode())


# These are distinct from source fixes and affected-code absence. Only the
# specific historical glibc records and the independently examined linked
# decoder qualify; in particular, any use of the dynamic loader is not covered.
GLIBC_DISPUTES = {
    'CVE-2019-1010022': 'upstream-hardening',
    'CVE-2019-1010023': 'constrained-loader-input',
    'CVE-2019-1010024': 'upstream-hardening',
    'CVE-2019-1010025': 'upstream-hardening',
}
GLIBC_DISPUTE_VERSION = '2.41-12+deb13u6'


def dispute_group_digest(group):
    # Every field of the grouped vendor record is identity evidence.
    return canonical_digest({**group, 'findings': sorted(
        ({k: v for k, v in row.items() if k != 'target'} for row in group['findings']),
        key=canonical_digest)})


def runtime_layout(runtime):
    """Names, types, modes and link targets of the actual runtime export.

    File contents are deliberately absent: the decoder's exact bytes are part
    of the linked evidence, and the pure-Go application, notices and data
    files do not use glibc. A changed layout (for example an added executable,
    loader or library tree) still changes this identity.
    """
    return canonical_digest({name: {key: value for key, value in row.items() if key in ('type', 'mode', 'target')}
                             for name, row in runtime['entries'].items()})


def linked_dispute_identity(evidence, runtime, root):
    if runtime is None:
        return None
    # The complete actual runtime export has already been checked against the
    # actual application and decoder. Bind the linked decoder evidence, the
    # scratch layout and the fixed launch contract. In particular, do not
    # generalize the ldd disposition to a service that inspects arbitrary ELF
    # executables or a new scratch layout.
    return {'link_sha256': canonical_digest(evidence),
            'layout_sha256': runtime_layout(runtime),
            'launcher_sha256': sha(read(root / LAUNCHER, 1024 * 1024))}


def load_glibc_review():
    # The record's own integrity comes from the reviewed commit; its scope is
    # bound to the exact evidence below.
    return decode(read(GLIBC_DISPUTE_REVIEW, 64 * 1024))


def review_glibc_disputes(review, actual, groups, tracker, arch, now=None):
    """Apply reviewed, individual non-fix dispositions only to exact evidence."""
    is_digest = lambda x: type(x) is str and re.fullmatch(r'[a-f0-9]{64}', x)
    require(type(review) is dict and set(review) == {'format', 'source', 'version', 'advisories', 'architectures', 'reviewed_at'} and
            type(review['format']) is int and review['format'] == 3 and review['source'] == 'glibc' and
            review['version'] == GLIBC_DISPUTE_VERSION and set(review['advisories']) == set(GLIBC_DISPUTES) and
            set(review['architectures']) == {'amd64', 'arm64'}, 'invalid glibc disposition schema')
    for ident, item in review['advisories'].items():
        require(type(item) is dict and set(item) == {'record_sha256', 'reason'} and is_digest(item['record_sha256']) and
                type(item['reason']) is str and 0 < len(item['reason']) <= 2048, 'invalid glibc disposition advisory')
    for value in review['architectures'].values():
        require(type(value) is dict and set(value) == {'identity', 'groups'} and
                type(value['identity']) is dict and
                set(value['identity']) == {'link_sha256', 'layout_sha256', 'launcher_sha256'} and
                all(is_digest(v) for v in value['identity'].values()) and
                type(value['groups']) is dict and set(value['groups']) == set(GLIBC_DISPUTES) and
                all(is_digest(v) for v in value['groups'].values()), 'invalid glibc disposition evidence')
    now = now or dt.datetime.now(dt.timezone.utc)
    security_policy.timestamp(review['reviewed_at'])
    require(arch in review['architectures'], 'invalid glibc disposition architecture')
    selected = review['architectures'][arch]
    if actual != selected['identity']:
        return []
    result = []
    seen = set()
    for group in groups:
        key = (group['source'], group['version'], group['id'])
        if key[:2] != ('glibc', GLIBC_DISPUTE_VERSION) or key[2] not in GLIBC_DISPUTES:
            continue
        ident = key[2]
        require(ident not in seen, 'duplicate glibc disposition group')
        seen.add(ident)
        advisory = review['advisories'][ident]
        current = tracker.get('glibc', {}).get(ident, {})
        if (group['vendor'] is not None and group['vendor'].get('status') == 'unresolved' and
                current.get('releases', {}).get(SUITE, {}).get('status') == 'open'):
            # Adapt the existing independently reviewed record, without adding
            # a second persistent decision inventory. The caller authenticates
            # its exact bytes before production use. Actual evidence is built
            # separately from the verified current closure/runtime and reports.
            observed = {'source': key[0], 'version': key[1], 'advisory': ident, 'aliases': [],
                        'architecture': arch, 'role': 'linked', 'identity': actual,
                        'record_sha256': advisory_fingerprint(current),
                        'observation_sha256': dispute_group_digest(group)}
            expected = dict(observed, identity=selected['identity'],
                            record_sha256=advisory['record_sha256'],
                            observation_sha256=selected['groups'][ident])
            kind = GLIBC_DISPUTES[ident]
            decision = {'scope': expected, 'classification': ('not-affected' if kind == 'constrained-loader-input'
                        else 'nonsecurity-hardening'), 'reviewed_at': review['reviewed_at'],
                        'rationale': advisory['reason'], 'proof_sha256': canonical_digest(advisory),
                        'impact': 'limited', 'residual': None}
            if security_policy.decision_current(decision, observed, selected['identity'], now,
                    reviewed={security_policy.fingerprint(decision)}):
                result.append({'source': key[0], 'version': key[1], 'id': ident,
                               'status': kind, 'reason': advisory['reason'],
                               'record_sha256': advisory['record_sha256'], 'evidence': actual,
                               'reviewed_at': review['reviewed_at']})
    return result


# Review inputs for the exact distributed static executable. A reviewed code
# absence is not a vendor fix and never resolves a builder finding. Refresh the
# individual review whenever source, configuration, executable, linker map or
# the relevant advisory content changes. Current tracker freshness is enforced
# independently by load_tracker, including on every admission attempt.
LINKED_MATERIAL = {
    'link_map_sha256': 'ffmpeg-link.map',
    'linked_inputs_sha256': 'debian/linked-inputs.tsv',
    'config_components_sha256': 'config_components.h',
    'config_sha256': 'config.h', 'config_mak_sha256': 'config.mak',
    'recipe_sha256': 'tools/decoder/build.sh',
    'ffmpeg_source_sha256': 'ffmpeg-9.1.tar.xz',
    'patch_sha256': 'tools/decoder/ffmpeg.patch',
    'sandbox_sha256': 'tools/decoder/sandbox.h',

}


def advisory_fingerprint(item):
    # Repository version lists, and whether a fix is planned for the next point
    # release, change independently of the affected code. The vendor-version
    # assessment still runs separately against the exact pins.
    relevant = {key: value for key, value in item['releases'][SUITE].items()
                if key not in ('repositories', 'next_point_update')}
    return sha(json.dumps({'description': item.get('description'), 'scope': item.get('scope'),
                           'release': relevant}, sort_keys=True, separators=(',', ':'),
                          ensure_ascii=True).encode())


def assess_linked_review(review, evidence, linked_report, tracker, runtime_locale=None):
    """Apply only exact, individually recorded affected-code absence reviews.

    This is deliberately not a generic allowlist or risk-acceptance interface.
    Every unmatched or changed record remains unresolved. The original vendor
    report is retained, and builder findings are assessed separately.
    """
    digest = lambda value: type(value) is str and re.fullmatch(r'[0-9a-f]{64}', value)
    require(type(review) is dict and set(review) == {'format', 'architectures', 'issues'} and
            type(review['format']) is int and review['format'] == 1 and
            type(review['architectures']) is dict and set(review['architectures']) == {'amd64', 'arm64'} and
            type(review['issues']) is list and 0 < len(review['issues']) <= 256,
            'invalid linked review schema')
    fields = {'decoder_sha256', 'source_files_sha256', *LINKED_MATERIAL}
    for value in review['architectures'].values():
        require(type(value) is dict and set(value) == fields and all(digest(x) for x in value.values()),
                'invalid reviewed native evidence identity')
    arch = linked_report['architecture']
    require(arch in review['architectures'] and linked_report['scope'] == 'linked-runtime' and
            type(evidence) is dict and set(evidence) == fields and all(digest(x) for x in evidence.values()) and
            linked_report['linked_inputs_sha256'] == evidence['linked_inputs_sha256'],
            'invalid actual native review identity')
    reviewed = {}
    for row in review['issues']:
        required = {'source', 'version', 'id', 'record_sha256', 'affected', 'reason'}
        require(type(row) is dict and required <= set(row) <= required | {'runtime_locale_launcher_sha256'} and
                NAME.fullmatch(row['source']) and VERSION.fullmatch(row['version']) and ISSUE.fullmatch(row['id']) and
                digest(row['record_sha256']) and all(type(row[key]) is str and 0 < len(row[key]) <= 2048
                for key in ('affected', 'reason')) and ('runtime_locale_launcher_sha256' not in row or
                digest(row['runtime_locale_launcher_sha256'])), 'invalid individual linked review')
        key = (row['source'], row['version'], row['id'])
        require(key not in reviewed, 'duplicate linked review')
        reviewed[key] = row
    matches = evidence == review['architectures'][arch]
    results = []
    for component in linked_report['components']:
        source, version = component['source'], component['version']
        for issue in component['issues']:
            if issue['status'] != 'unresolved':
                continue
            ident = issue['id']
            row = reviewed.get((source, version, ident))
            current = tracker.get(source, {}).get(ident, {})
            item = {'source': source, 'version': version, 'id': ident,
                    'status': 'unresolved', 'reason': 'no matching affected-code absence review'}
            extra_matches = row is not None and ('runtime_locale_launcher_sha256' not in row or
                runtime_locale == {'launcher_sha256': row['runtime_locale_launcher_sha256'],
                                   'locale_data_absent': True})
            if extra_matches and matches and type(current.get('releases', {}).get(SUITE)) is dict and \
                    current['releases'][SUITE].get('status') == 'open' and \
                    advisory_fingerprint(current) == row['record_sha256']:
                item.update(status='affected-code-absent', reason=row['reason'],
                            affected=row['affected'], record_sha256=row['record_sha256'])
            results.append(item)
    require(len(results) == linked_report['unresolved'], 'linked review inventory mismatch')
    return {'architecture': arch, 'evidence': evidence, 'tracker': linked_report['tracker'],
            'reviewed_identity_matches': matches, 'runtime_locale': runtime_locale, 'issues': results,
            'unresolved': sum(row['status'] == 'unresolved' for row in results)}


def linked_source_files_digest(closure, report):
    selected = {(row['source'], row['version']) for row in report['components']}
    files = [{'name': row['name'], 'version': row['version'], 'files': row['files']}
             for row in closure['sources'] if (row['name'], row['version']) in selected]
    require({(row['name'], row['version']) for row in files} == selected and len(files) == len(selected),
            'missing linked source file identities')
    return sha(json.dumps(sorted(files, key=lambda row: (row['name'], row['version'])),
                          sort_keys=True, separators=(',', ':'), ensure_ascii=True).encode())


def actual_linked_review(export, closure, linked, linked_report, tracker, runtime_inventory_result=None):
    """Bind the review to the actual verified binary and corresponding material."""
    root = Path(__file__).resolve().parent
    review = decode(read(root / 'debian-linked-review.json', 64 * 1024))
    material = export / 'corresponding-source'
    data = read(export / 'podcairn-ffmpeg', 32 * 1024 * 1024)
    proof = runpy.run_path(str(root / 'debian-proof.py'))
    arch = linked_report['architecture']
    proof['static_pie'](data, arch)
    decoder_digest = sha(data)
    closure = decode(closure)
    proof['verify_material'](material, closure, linked, arch, decoder_digest)
    evidence = {'decoder_sha256': decoder_digest,
                'source_files_sha256': linked_source_files_digest(closure, linked_report)}
    for key, path in LINKED_MATERIAL.items():
        # verify_material already checked the complete exact source inventory,
        # file types, authenticated source hashes and checked recipe bytes.
        with (material / path).open('rb') as stream:
            evidence[key] = hashlib.file_digest(stream, 'sha256').hexdigest()
    runtime_locale = None
    if runtime_inventory_result is not None:
        runtime_locale = runtime_locale_evidence(runtime_inventory_result,
                                                root.parent / LAUNCHER)
    result = assess_linked_review(review, evidence, linked_report, tracker, runtime_locale)
    if GLIBC_DISPUTE_REVIEW.exists():
        groups = [{'source': component['source'], 'version': component['version'], 'id': issue['id'],
                   'vendor': issue, 'findings': []} for component in linked_report['components']
                  for issue in component['issues'] if issue['status'] == 'unresolved']
        reviewed = review_glibc_disputes(load_glibc_review(),
                  linked_dispute_identity(evidence, runtime_inventory_result, root.parent),
                  groups, tracker, arch)
        matches = {(row['source'], row['version'], row['id']): row for row in reviewed}
        for item in result['issues']:
            match = matches.get((item['source'], item['version'], item['id']))
            if match is not None:
                require(item['status'] == 'unresolved', 'overlapping linked glibc dispositions')
                item.update(match)
        result['unresolved'] = sum(row['status'] == 'unresolved' for row in result['issues'])
    return result


def runtime_inventory(archive, image_id, application, decoder):
    """Inspect an actual local scratch container export without extracting it."""
    require(re.fullmatch(r'sha256:[0-9a-f]{64}', image_id) and archive.is_file() and
            not archive.is_symlink() and 0 < archive.stat().st_size <= 128 * 1024 * 1024,
            'invalid runtime filesystem export')
    entries = {}
    with tarfile.open(archive, mode='r:') as tar:
        for member in tar:
            name = member.name.removeprefix('./')
            if name in ('', '.') and member.isdir():
                continue
            require(0 < len(entries) + 1 <= 512 and name == str(PurePosixPath(name)) and
                    not name.startswith('/') and '..' not in PurePosixPath(name).parts and
                    re.fullmatch(r'[A-Za-z0-9_+./-]{1,1024}', name) and name not in entries,
                    'invalid or duplicate runtime filesystem member')
            row = {'mode': member.mode}
            if member.isdir():
                row['type'] = 'directory'
            elif member.issym():
                require(re.fullmatch(r'[A-Za-z0-9_+./-]{1,1024}', member.linkname), 'invalid runtime symlink')
                row.update(type='symlink', target=member.linkname)
            else:
                require(member.isfile() and 0 <= member.size <= 64 * 1024 * 1024,
                        'unexpected runtime filesystem member type or size')
                with tar.extractfile(member) as stream:
                    data = stream.read(member.size + 1)
                require(len(data) == member.size, 'truncated runtime filesystem member')
                row.update(type='file', bytes=member.size, sha256=sha(data))
            entries[name] = row
    for name, path in (('podcairn', application), ('podcairn-ffmpeg', decoder)):
        require(entries.get(name, {}).get('type') == 'file' and
                entries[name]['sha256'] == sha(read(path, 64 * 1024 * 1024)),
                'runtime filesystem differs from inspected executable')
    return {'image_id': image_id, 'entries': entries}


def runtime_locale_evidence(inventory, launcher):
    # The reviewed launcher fixes LC_ALL=C and does not inherit LOCPATH or
    # GCONV_PATH. Verify that the actual scratch image has no system library
    # or locale tree (including potential symlink aliases). Do not infer this
    # from a scratch Dockerfile or requested configuration alone.
    absent = not any(name.split('/', 1)[0] in ('usr', 'lib', 'lib64')
                     for name in inventory['entries'])
    return {'launcher_sha256': sha(read(launcher, 1024 * 1024)), 'locale_data_absent': absent}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='operation', required=True)
    f = commands.add_parser('fetch')
    f.add_argument('destination', type=Path)
    args = parser.parse_args()
    if args.operation == 'fetch':
        fetch(args.destination)


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        raise SystemExit('Debian advisory assessment refused: ' + str(error)) from None
