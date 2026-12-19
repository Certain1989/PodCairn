#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Current Debian advisory assessment for an exact authenticated builder closure.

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
import os
import stat
import tarfile
import re
import runpy
import subprocess
import sys
from urllib.parse import parse_qsl, unquote, urlsplit

import security_policy

URL = 'https://security-tracker.debian.org/tracker/data/json'
SUITE = 'trixie'
LIMIT = 256 * 1024 * 1024
CLOSURE_LIMIT = 4 * 1024 * 1024
VENDOR_HISTORY = Path(__file__).with_name('debian-vendor-history.json')
BUILDER_LOCALE_REVIEW = Path(__file__).with_name('debian-builder-locale-review.json')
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
                        '--max-filesize', str(LIMIT), '--output', str(raw), URL],
                       check=True, timeout=190)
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


def scanner_version(row, prefix=''):
    # Trivy's dpkg analyzer separates the upstream version, revision and epoch.
    version = row[prefix + 'Version']
    release = row.get(prefix + 'Release', '')
    epoch = row.get(prefix + 'Epoch', 0)
    require(type(version) is str and VERSION.fullmatch(version) and ':' not in version and
            type(release) is str and (not release or re.fullmatch(r'[0-9A-Za-z.+~]+', release)) and
            type(epoch) is int and epoch >= 0, 'invalid scanner Debian version')
    return (str(epoch) + ':' if epoch else '') + version + ('-' + release if release else '')


def sbom_identity(row):
    purl = urlsplit(row['purl'])
    package, sep, version = purl.path.removeprefix('deb/debian/').rpartition('@')
    name, version = unquote(package), unquote(version)
    fields = parse_qsl(purl.query, strict_parsing=True)
    qualifiers = dict(fields)
    require(purl.scheme == 'pkg' and purl.path.startswith('deb/debian/') and not purl.netloc and
            not purl.fragment and sep and NAME.fullmatch(name) and VERSION.fullmatch(version) and
            len(qualifiers) == len(fields) and row['name'] == name,
            'invalid Debian SBOM package identity')
    epoch = qualifiers.get('epoch', '0')
    require(re.fullmatch(r'0|[1-9][0-9]*', epoch) and ':' not in version and
            'arch' in qualifiers, 'invalid Debian SBOM epoch or architecture')
    full_version = (epoch + ':' if epoch != '0' else '') + version
    require(row['version'] == full_version, 'SBOM version differs from package URL')
    return (name, qualifiers['arch']), full_version


def check_builder_scan(closure_raw, report, sbom, arch, role, target, image_id):
    packages, _ = identities(decode(closure_raw), arch, role)
    require(re.fullmatch(r'sha256:[a-f0-9]{64}', image_id) and report.get('SchemaVersion') == 2 and
            report.get('ArtifactType') == 'container_image' and report.get('ArtifactName') == target and
            report.get('Metadata', {}).get('ImageID') == image_id,
            'scanner image identity mismatch')
    os_info = report['Metadata'].get('OS', {})
    require(os_info.get('Family') == 'debian' and str(os_info.get('Name', '')).split('.')[0] == '13',
            'unexpected scanner OS identity')
    results = report.get('Results')
    require(type(results) is list and results, 'missing scanner targets')
    os_results = [row for row in results if row.get('Class') == 'os-pkgs' and row.get('Type') == 'debian']
    require(len(os_results) == 1, 'missing or duplicate Debian package scan target')
    actual = [((row['Name'], row['Arch']), (scanner_version(row), row['SrcName'], scanner_version(row, 'Src')))
              for row in os_results[0]['Packages']]
    require(len(actual) == len(dict(actual)) and dict(actual) == packages,
            'scanner package inventory differs from installed closure')
    require(sbom.get('bomFormat') == 'CycloneDX' and type(sbom.get('components')) is list,
            'missing builder SBOM inventory')
    actual = [sbom_identity(row) for row in sbom['components'] if row.get('purl', '').startswith('pkg:deb/debian/')]
    require(len(actual) == len(dict(actual)) and dict(actual) == {key: value[0] for key, value in packages.items()},
            'SBOM package inventory differs from installed closure')
    findings = []
    seen = set()
    for result in results:
        require(type(result.get('Packages')) is list and
                type(result.get('Vulnerabilities', [])) is list, 'missing scanner inventory or findings')
        vulnerabilities = result.get('Vulnerabilities', [])
        if not vulnerabilities:
            continue
        # Bind every finding to the scanner's actual package row, not just
        # its display name. A report that names an unknown package or a
        # different installed version cannot be used for review/admission.
        rows = result['Packages']
        by_id = {row.get('ID'): row for row in rows}
        require(len(by_id) == len(rows) and all(type(key) is str and key for key in by_id),
                'invalid or duplicate scanner package ID')
        for finding in vulnerabilities:
            require(all(type(finding.get(key)) is str and finding[key] for key in
                        ('VulnerabilityID', 'PkgName', 'InstalledVersion', 'PkgID', 'Severity', 'Status')),
                    'malformed scanner finding')
            row = by_id.get(finding['PkgID'])
            require(row is not None and row.get('Name') == finding['PkgName'] and
                    type(row.get('Identifier')) is dict and row['Identifier'] and
                    row['Identifier'] == finding.get('PkgIdentifier'),
                    'scanner finding does not match an inventoried package')
            require(finding['Severity'] in ('UNKNOWN', 'LOW', 'MEDIUM', 'HIGH', 'CRITICAL'),
                    'unknown scanner severity')
            key = (result.get('Target'), finding['PkgID'], finding['VulnerabilityID'])
            require(key not in seen, 'duplicate scanner finding')
            seen.add(key)
            item = {key: finding[key] for key in ('VulnerabilityID', 'PkgName', 'InstalledVersion',
                                                 'PkgID', 'Severity', 'Status')}
            item['target'] = result.get('Target')
            item['class'] = result.get('Class')
            item['type'] = result.get('Type')
            item['fixed_version'] = finding.get('FixedVersion', '')
            require(type(item['target']) is str and item['target'] and
                    type(item['class']) is str and item['class'] and type(item['type']) is str and item['type'] and
                    type(item['fixed_version']) is str, 'invalid finding metadata')
            if result is os_results[0]:
                installed = packages[(row['Name'], row['Arch'])]
                require(finding['InstalledVersion'] == installed[0],
                        'scanner finding installed version differs from authenticated closure')
                item.update(architecture=row['Arch'], source=installed[1], source_version=installed[2])
            else:
                # Non-Debian findings are still blockers, and never acquire a
                # Debian source identity merely because a name matches.
                require(finding['InstalledVersion'] == row.get('Version'),
                        'scanner finding version differs from inventory')
            findings.append(item)
    return findings


def summarize_findings(findings):
    """Group review work without removing or resolving any finding."""
    groups = {}
    for finding in findings:
        key = (finding.get('source'), finding.get('source_version'), finding['VulnerabilityID'])
        if key[0] is None:
            key = (finding['type'] + ':' + finding['PkgName'], finding['InstalledVersion'], finding['VulnerabilityID'])
        groups.setdefault(key, []).append(finding)
    return [{'source': key[0], 'version': key[1], 'id': key[2], 'findings': rows}
            for key, rows in sorted(groups.items())]


def builder_advisory_union(advisory, findings):
    """Retain scanner-only, vendor-only and overlapping builder records.

    Group by exact source/version/advisory for review, not by severity or
    binary package count. Non-Debian findings stay in their own namespace.
    Neither a missing tracker entry nor a vendor disposition may silently
    remove an actual scanner finding.
    """
    groups = {(row['source'], row['version'], row['id']): dict(row, vendor=None)
              for row in summarize_findings(findings)}
    unresolved = 0
    for component in advisory['components']:
        for issue in component['issues']:
            key = (component['source'], component['version'], issue['id'])
            if issue['status'] == 'unresolved':
                unresolved += 1
                groups.setdefault(key, {'source': key[0], 'version': key[1],
                                        'id': key[2], 'findings': [], 'vendor': None})
            if key in groups:
                require(groups[key]['vendor'] is None, 'duplicate builder vendor advisory')
                groups[key]['vendor'] = issue
    require(unresolved == advisory['unresolved'], 'builder vendor advisory inventory mismatch')
    return [groups[key] for key in sorted(groups)]


# A historical vendor observation is not a fresh tracker or a scanner waiver.
# Retain a version-specific observation only while the current advisory is
# unchanged (apart from repository versions), and the actual authenticated
# source and binary package identities still match. No cross-version reuse.
def canonical_digest(value):
    return sha(json.dumps(value, sort_keys=True, separators=(',', ':'), ensure_ascii=True).encode())


def history_fingerprint(item):
    return canonical_digest({'advisory': {k: v for k, v in item.items() if k != 'releases'},
        'release': {k: v for k, v in item['releases'][SUITE].items() if k != 'repositories'}})


def source_material(closure, source, version):
    selected = [row for row in closure['sources'] if (row['name'], row['version']) == (source, version)]
    require(len(selected) == 1 and type(selected[0].get('files')) is dict and selected[0]['files'],
            'missing historical source file identity')
    for name, row in selected[0]['files'].items():
        require(type(name) is str and name == PurePosixPath(name).name and
                type(row) is dict and set(row) == {'sha256', 'bytes'} and
                re.fullmatch(r'[a-f0-9]{64}', row['sha256']) and type(row['bytes']) is int and row['bytes'] > 0,
                'invalid historical source file identity')
    return canonical_digest(selected[0]['files'])


def source_packages(closure, source, version):
    return sorted(canonical_digest({k: p[k] for k in ('name', 'architecture', 'version', 'source',
                  'source_version', 'sha256', 'bytes')}) for p in closure['packages']
                  if (p['source'], p['source_version']) == (source, version))


def historical_observations(history, record):
    """Validate durable observations, including their separate retrieval receipts."""
    digest = lambda x: type(x) is str and re.fullmatch(r'[0-9a-f]{64}', x)
    require(type(history) is dict and set(history) == {'format', 'observations'} and
            type(history['format']) is int and history['format'] == 1 and
            type(history['observations']) is list and len(history['observations']) <= 2048,
            'invalid historical vendor evidence schema')
    observations = {}
    for item in history['observations']:
        require(type(item) is dict and set(item) == {'source', 'version', 'source_files_sha256',
                'packages', 'repositories', 'records', 'tracker'} and
                NAME.fullmatch(item['source']) and VERSION.fullmatch(item['version']) and
                digest(item['source_files_sha256']) and type(item['packages']) is list and
                0 < len(item['packages']) <= 2048 and all(digest(x) for x in item['packages']) and
                len(set(item['packages'])) == len(item['packages']) and type(item['records']) is dict and
                0 < len(item['records']) <= 100000 and type(item['repositories']) is dict and
                item['repositories'] and all(type(v) is str and VERSION.fullmatch(v) for v in item['repositories'].values()) and
                item['version'] in item['repositories'].values(), 'invalid historical source observation')
        previous = item['tracker']
        require(type(previous) is dict and set(previous) == {'url', 'suite', 'sha256', 'bytes', 'retrieved'} and
                previous['url'] == URL and previous['suite'] == SUITE and digest(previous['sha256']) and
                type(previous['bytes']) is int and 0 < previous['bytes'] <= LIMIT and
                type(previous['retrieved']) is str and re.fullmatch(
                    r'20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z', previous['retrieved']) and
                dt.datetime.fromisoformat(previous['retrieved']) <= dt.datetime.fromisoformat(record['retrieved']),
                'invalid historical tracker provenance')
        key = (item['source'], item['version'])
        require(key not in observations, 'duplicate historical source observation')
        for ident, observed in item['records'].items():
            require(ISSUE.fullmatch(ident) and digest(observed), 'invalid historical advisory observation')
        observations[key] = item
    return observations


def history_source_matches(item, closure, source_keys):
    key = (item['source'], item['version'])
    if key not in source_keys or item['source_files_sha256'] != source_material(closure, *key):
        return False
    packages = source_packages(closure, *key)
    return bool(packages) and set(packages) <= set(item['packages'])


def historical_record_matches(item, ident, tracker):
    observed = item['records'].get(ident)
    current = tracker.get(item['source'], {}).get(ident, {})
    suite = current.get('releases', {}).get(SUITE, {})
    return bool(observed and suite.get('status') == 'resolved' and suite.get('fixed_version') == '0' and
                history_fingerprint(current) == observed)


def capture_vendor_history(closures, tracker, record, previous=None):
    """Produce reviewable factual observations from verified exact closures.

    Call with freshly retrieved official tracker data and the authenticated
    package/source inventory. Retain still-valid observations for unchanged
    sources when capturing other sources; prune obsolete or changed records.
    The caller retains the original tracker and closure evidence. This
    operation does not qualify a build or commit the resulting evidence.
    """
    observations = {}
    sources_by_closure = [(closure, identities(closure, closure['architecture'], closure['role'])[1])
                          for closure in closures]
    for closure, sources in sources_by_closure:
        for source, version in sorted(sources):
            rows = [row for row in assess_source(tracker, source, version) if row['status'] == 'vendor-not-affected']
            if not rows:
                continue
            key = (source, version)
            material = source_material(closure, *key)
            if key not in observations:
                observations[key] = {'source': source, 'version': version, 'source_files_sha256': material,
                    'packages': [], 'repositories': tracker[source][rows[0]['id']]['releases'][SUITE]['repositories'],
                    'records': {}, 'tracker': record}
            observation = observations[key]
            require(observation['source_files_sha256'] == material,
                    'historical source identity differs across closures')
            observation['packages'] = sorted(set(observation['packages']) | set(source_packages(closure, *key)))
            for row in rows:
                item = tracker[source][row['id']]
                require(observation['repositories'] == item['releases'][SUITE]['repositories'],
                        'inconsistent historical source repository versions')
                observation['records'][row['id']] = history_fingerprint(item)
    if previous is not None:
        for key, item in historical_observations(previous, record).items():
            if key in observations or not any(history_source_matches(item, closure, sources)
                                              for closure, sources in sources_by_closure):
                continue
            records = {ident: fingerprint for ident, fingerprint in item['records'].items()
                       if historical_record_matches(item, ident, tracker)}
            if records:
                observations[key] = dict(item, records=records)
    return {'format': 1, 'observations': [observations[k] for k in sorted(observations)]}


def review_vendor_history(history, closure, tracker, record, groups):
    """Resolve only unchanged, vendor-only observations at the exact old pin.

    Current findings, new/changed advisories and scanner contradictions stay
    unresolved. Unrelated repository version changes do not discard evidence.
    """
    _, source_keys = identities(closure, closure['architecture'], closure['role'])
    observations = {key: item for key, item in historical_observations(history, record).items()
                    if history_source_matches(item, closure, source_keys)}
    matched = []
    for group in groups:
        vendor = group['vendor']
        if group['findings'] or not vendor or vendor['reason'] != 'historical-not-affected-unproven':
            continue
        key = (group['source'], group['version'])
        item = observations.get(key)
        if item and historical_record_matches(item, group['id'], tracker):
            matched.append({'source': key[0], 'version': key[1], 'id': group['id'],
                            'status': 'historical-vendor-not-affected', 'fingerprint': item['records'][group['id']],
                            'repositories': item['repositories'], 'historical_tracker': item['tracker'],
                            'source_files_sha256': item['source_files_sha256']})
    return matched


# CVE-2026-146838 is a defect in the generated CP1255/CP1258 locale
# metadata, not a blanket defect in every gconv conversion routine. The
# builder contains the generic routines and conversion modules. Keep this
# review separate from the linked-runtime review and bind it to the actual
# installed locale data and the recipes that can generate or use it.
LOCALE_RECIPES = {
    'native': ('tools/debian-provision.sh', 'tools/decoder/Dockerfile.native',
               'tools/decoder/build.sh', 'tools/decoder/ffmpeg.patch', 'tools/decoder/sandbox.h',
               'tools/debian-link-inputs.sh', 'tools/debian-source-material.sh'),
    'go': ('tools/debian-provision.sh', 'Dockerfile', 'go.mod', 'go.sum'),
}


def locale_build_inputs(root, arch, role):
    images = decode(read(root / 'tools/debian-inputs.json', 4 * 1024 * 1024))['images']
    # The base and (for Go) SDK can carry additional programs and data not
    # represented by the glibc binary package inventory. Bind their selected
    # platform manifests, not the unrelated historical repository timestamps.
    selected = {'base': images['docker.io/library/debian:trixie-slim']['platforms'][arch]}
    if role == 'go':
        selected['sdk'] = images['docker.io/library/golang:1.27.5-trixie']['platforms'][arch]
    require(all(re.fullmatch(r'sha256:[a-f0-9]{64}', value) for value in selected.values()),
            'invalid builder locale image input')
    return canonical_digest(selected)


def builder_locale_identity(files, closure_raw, arch, role, image_id, root, version):
    closure = decode(closure_raw)
    packages, _ = identities(closure, arch, role)
    require(type(files) is dict and set(files) == {'architecture', 'role', 'image_id', 'closure_sha256',
            'package_declarations', 'locale_roots', 'locale_entries'} and files['architecture'] == arch and
            files['role'] == role and files['image_id'] == image_id and
            files['closure_sha256'] == sha(closure_raw), 'builder locale inventory identity mismatch')
    require(type(files['package_declarations']) is list and type(files['locale_entries']) is dict,
            'invalid builder locale inventory')
    declared = set()
    for row in files['package_declarations']:
        require(type(row) is dict and set(row) == {'name', 'architecture', 'paths', 'list_sha256'} and
                type(row['paths']) is list and re.fullmatch(r'[a-f0-9]{64}', row['list_sha256']),
                'invalid builder path declaration')
        key = (row['name'], row['architecture'])
        require(key in packages and key not in declared, 'unexpected builder path declaration')
        declared.add(key)
    require(declared == set(packages), 'builder paths differ from authenticated closure')
    # The affected locale data is supplied by locales/locales-all, or by
    # generating a locale using character-map inputs. Neither those packages
    # nor locale source data may be present. The C.UTF-8 data installed by
    # libc-bin is not the affected locale. Conversion .so modules alone are
    # not affected metadata and are intentionally not excluded by name.
    roots = builder_locale_roots(arch)
    entries = files['locale_entries']
    require(files['locale_roots'] == list(roots), 'unexpected builder locale roots')
    locale_absent = not any(name in ('locales', 'locales-all', 'libc-l10n') for name, _ in packages)
    for name in entries:
        if name == 'usr/lib/locale' or name == 'usr/lib/locale/C.utf8' or name.startswith('usr/lib/locale/C.utf8/'):
            if entries[name]['type'] not in ('file', 'directory'):
                locale_absent = False
        elif name.startswith(('usr/lib/locale/', 'usr/share/i18n', 'usr/local/lib/locale')):
            locale_absent = False
    if entries.get('usr/lib/locale', {}).get('type') != 'directory' or \
            entries.get('usr/lib/locale/C.utf8/LC_CTYPE', {}).get('type') != 'file':
        locale_absent = False
    if not any(row['name'] == 'glibc' and row['version'] == version for row in closure['sources']):
        return None
    return {'packages': source_packages(closure, 'glibc', version),
            'source_files_sha256': source_material(closure, 'glibc', version),
            'locale_entries_sha256': canonical_digest(entries),
            'recipes': {path: sha(read(root / path, 4 * 1024 * 1024)) for path in LOCALE_RECIPES[role]},
            'build_inputs_sha256': locale_build_inputs(root, arch, role),
            'provisioned_packages_sha256': canonical_digest(sorted(canonical_digest({
                k: p[k] for k in ('name', 'architecture', 'version', 'source', 'source_version', 'sha256', 'bytes')})
                for p in closure['packages'])),
            'affected_locale_data_absent': locale_absent}


def review_builder_locale(review, actual, groups, tracker, arch, role):
    """Apply only the individually reviewed locale metadata absence case."""
    digest = lambda x: type(x) is str and re.fullmatch(r'[a-f0-9]{64}', x)
    require(type(review) is dict and set(review) == {'format', 'source', 'version', 'id', 'record_sha256',
            'affected', 'reason', 'architectures'} and type(review['format']) is int and review['format'] == 1 and
            (review['source'], review['id']) == ('glibc', 'CVE-2026-146838') and
            VERSION.fullmatch(review['version']) and
            digest(review['record_sha256']) and all(type(review[key]) is str and 0 < len(review[key]) <= 2048
                for key in ('affected', 'reason')) and set(review['architectures']) == {'amd64', 'arm64'},
            'invalid builder locale review')
    for roles in review['architectures'].values():
        require(type(roles) is dict and set(roles) == {'native', 'go'}, 'invalid builder locale review roles')
        for r, value in roles.items():
            require(type(value) is dict and set(value) == {'packages', 'source_files_sha256', 'locale_entries_sha256',
                    'recipes', 'build_inputs_sha256', 'provisioned_packages_sha256', 'affected_locale_data_absent'} and value['affected_locale_data_absent'] is True and
                    digest(value['build_inputs_sha256']) and digest(value['provisioned_packages_sha256']) and
                    type(value['packages']) is list and 0 < len(value['packages']) <= 16 and
                    all(digest(x) for x in value['packages']) and len(set(value['packages'])) == len(value['packages']) and
                    digest(value['source_files_sha256']) and digest(value['locale_entries_sha256']) and
                    type(value['recipes']) is dict and set(value['recipes']) == set(LOCALE_RECIPES[r]) and
                    all(digest(x) for x in value['recipes'].values()), 'invalid builder locale review evidence')
    # Absence in a new source version or any changed advisory/locale material
    # is not inferred by this review. A new review must establish the scope.
    if actual != review['architectures'][arch][role]:
        return []
    key = (review['source'], review['version'], review['id'])
    current = tracker.get(key[0], {}).get(key[2], {})
    if current.get('releases', {}).get(SUITE, {}).get('status') != 'open' or \
            history_fingerprint(current) != review['record_sha256']:
        return []
    matches = [group for group in groups if (group['source'], group['version'], group['id']) == key]
    if not matches:
        return []
    require(len(matches) == 1 and matches[0]['vendor'] is not None, 'incomplete builder locale advisory union')
    return [{'source': key[0], 'version': key[1], 'id': key[2], 'status': 'affected-locale-data-absent',
             'record_sha256': review['record_sha256'], 'affected': review['affected'], 'reason': review['reason'],
             'evidence': actual}]



# These are distinct from source fixes and affected-code absence. Only the
# specific historical glibc records and independently examined scopes qualify;
# in particular, a builder's use of the dynamic loader is not covered.
GLIBC_DISPUTES = {
    'CVE-2019-1010022': 'upstream-hardening',
    'CVE-2019-1010023': 'constrained-loader-input',
    'CVE-2019-1010024': 'upstream-hardening',
    'CVE-2019-1010025': 'upstream-hardening',
}
GLIBC_DISPUTE_VERSION = '2.41-12+deb13u6'


def dispute_ids(scope):
    require(scope in ('native', 'go', 'linked'), 'invalid glibc disposition scope')
    return {ident for ident, kind in GLIBC_DISPUTES.items()
            if scope == 'linked' or kind != 'constrained-loader-input'}


def dispute_group_digest(group):
    # The scanner's ephemeral image tag is already checked against the exact
    # current scan and image. Every other finding field is identity evidence.
    return canonical_digest({**group, 'findings': sorted(
        ({k: v for k, v in row.items() if k != 'target'} for row in group['findings']),
        key=canonical_digest)})


def builder_dispute_identity(files, closure, arch, role, image_id, root):
    if files is None:
        return None
    actual = builder_locale_identity(files, closure, arch, role, image_id, root, GLIBC_DISPUTE_VERSION)
    if actual is None:
        return None
    return {'closure_sha256': sha(closure),
            'files_sha256': canonical_digest({k: v for k, v in files.items() if k != 'image_id'}),
            'construction_sha256': canonical_digest(actual),
            'inputs_sha256': sha(read(root / 'tools/debian-inputs.json', CLOSURE_LIMIT))}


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


def review_glibc_disputes(review, actual, groups, tracker, arch, scope, now=None):
    """Apply reviewed, individual non-fix dispositions only to exact evidence."""
    is_digest = lambda x: type(x) is str and re.fullmatch(r'[a-f0-9]{64}', x)
    require(type(review) is dict and set(review) == {'format', 'source', 'version', 'advisories', 'architectures', 'reviewed_at'} and
            type(review['format']) is int and review['format'] == 2 and review['source'] == 'glibc' and
            review['version'] == GLIBC_DISPUTE_VERSION and set(review['advisories']) == set(GLIBC_DISPUTES) and
            set(review['architectures']) == {'amd64', 'arm64'}, 'invalid glibc disposition schema')
    for ident, item in review['advisories'].items():
        require(type(item) is dict and set(item) == {'record_sha256', 'reason'} and is_digest(item['record_sha256']) and
                type(item['reason']) is str and 0 < len(item['reason']) <= 2048, 'invalid glibc disposition advisory')
    for scopes in review['architectures'].values():
        require(type(scopes) is dict and set(scopes) == {'native', 'go', 'linked'}, 'invalid glibc disposition roles')
        for role, value in scopes.items():
            keys = ({'link_sha256', 'layout_sha256', 'launcher_sha256'} if role == 'linked' else
                    {'closure_sha256', 'files_sha256', 'construction_sha256', 'inputs_sha256'})
            require(type(value) is dict and set(value) == {'identity', 'groups'} and
                    type(value['identity']) is dict and set(value['identity']) == keys and
                    all(is_digest(v) for v in value['identity'].values()) and
                    type(value['groups']) is dict and set(value['groups']) == dispute_ids(role) and
                    all(is_digest(v) for v in value['groups'].values()), 'invalid glibc disposition evidence')
    now = now or dt.datetime.now(dt.timezone.utc)
    security_policy.timestamp(review['reviewed_at'])
    require(arch in review['architectures'], 'invalid glibc disposition architecture')
    selected = review['architectures'][arch][scope]
    if actual != selected['identity']:
        return []
    result = []
    seen = set()
    for group in groups:
        key = (group['source'], group['version'], group['id'])
        if key[:2] != ('glibc', GLIBC_DISPUTE_VERSION) or key[2] not in dispute_ids(scope):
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
                        'architecture': arch, 'role': scope, 'identity': actual,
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
    # Repository version lists change independently of the affected code. The
    # vendor-version assessment still runs separately against the exact pins.
    relevant = {key: value for key, value in item['releases'][SUITE].items()
                if key != 'repositories'}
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
                  groups, tracker, arch, 'linked')
        matches = {(row['source'], row['version'], row['id']): row for row in reviewed}
        for item in result['issues']:
            match = matches.get((item['source'], item['version'], item['id']))
            if match is not None:
                require(item['status'] == 'unresolved', 'overlapping linked glibc dispositions')
                item.update(match)
        result['unresolved'] = sum(row['status'] == 'unresolved' for row in result['issues'])
    return result


def gate(directory, tracker_directory, arch, linked_path, native_export=None,
         runtime_filesystem=None, runtime_image=None, application=None):
    tracker, record = load_tracker(tracker_directory)
    linked = read(linked_path, CLOSURE_LIMIT).decode('ascii')
    runtime = None
    runtime_inputs = (runtime_filesystem, runtime_image, application)
    if any(value is not None for value in runtime_inputs):
        require(native_export is not None and all(value is not None for value in runtime_inputs),
                'incomplete runtime review evidence')
        runtime = runtime_inventory(runtime_filesystem, runtime_image, application, native_export / 'podcairn-ffmpeg')
        require(runtime == decode(read(directory / 'runtime-files.json', CLOSURE_LIMIT)),
                'runtime review inventory mismatch')
    history = decode(read(VENDOR_HISTORY, 8 * 1024 * 1024)) if VENDOR_HISTORY.exists() else None
    builder_unresolved = 0
    unresolved = 0
    for role in ('native', 'go'):
        closure = read(directory / f'{role}-closure.json', CLOSURE_LIMIT)
        advisory = decode(read(directory / f'{role}-advisories.json', LIMIT))
        require(advisory == assess(closure, tracker, record, arch, role), 'builder advisory evidence mismatch')
        scan = decode(read(directory / f'{role}-scan.json', CLOSURE_LIMIT))
        raw = read(directory / f'{role}-vulns.json', 64 * 1024 * 1024)
        sbom = read(directory / f'{role}.cdx.json', 64 * 1024 * 1024)
        require(type(scan) is dict and set(scan) == {'architecture', 'role', 'image_id', 'closure_sha256',
                'report_sha256', 'sbom_sha256', 'findings'} and scan['architecture'] == arch and scan['role'] == role and
                scan['closure_sha256'] == sha(closure) and scan['report_sha256'] == sha(raw) and
                scan['sbom_sha256'] == sha(sbom), 'builder scan receipt mismatch')
        report = decode(raw)
        require(scan['findings'] == check_builder_scan(closure, report, decode(sbom), arch, role,
                report['ArtifactName'], scan['image_id']), 'builder scan evidence differs from actual report')
        grouped = builder_advisory_union(advisory, scan['findings'])
        with (directory / f'{role}-advisory-union.json').open('x') as out:
            json.dump({'architecture': arch, 'role': role, 'tracker': record,
                       'closure_sha256': sha(closure), 'report_sha256': sha(raw),
                       'groups': grouped}, out, sort_keys=True)
            out.write('\n')
        vendor_only = sum(not row['findings'] for row in grouped)
        print(f"Debian {arch} {role}: {len(scan['findings'])} exact scanner findings, "
              f"{vendor_only} vendor-only records, {len(grouped)} unresolved grouped identities "
              "(all findings retained)")
        historical = review_vendor_history(history, decode(closure), tracker, record, grouped) if history is not None else []
        if history is not None:
            with (directory / f'{role}-vendor-history-review.json').open('x') as out:
                json.dump({'architecture': arch, 'role': role, 'tracker': record,
                           'history_sha256': canonical_digest(history),
                           'closure_sha256': sha(closure), 'matched': historical}, out, sort_keys=True)
                out.write('\n')
        print(f'Debian {arch} {role}: {len(historical)} unchanged exact historical vendor observations matched')
        locale = []
        if BUILDER_LOCALE_REVIEW.exists() and (directory / f'{role}-files.json').exists():
            review = decode(read(BUILDER_LOCALE_REVIEW, 64 * 1024))
            files = decode(read(directory / f'{role}-files.json', 16 * 1024 * 1024))
            actual = builder_locale_identity(files, closure, arch, role, scan['image_id'], Path(__file__).resolve().parent.parent, review['version'])
            locale = review_builder_locale(review, actual, grouped, tracker, arch, role)
            with (directory / f'{role}-builder-locale-review.json').open('x') as out:
                json.dump({'architecture': arch, 'role': role, 'tracker': record,
                           'closure_sha256': sha(closure), 'image_id': scan['image_id'],
                           'matched': locale}, out, sort_keys=True)
                out.write('\n')
        disputes = []
        if GLIBC_DISPUTE_REVIEW.exists() and (directory / f'{role}-files.json').exists():
            files = decode(read(directory / f'{role}-files.json', 16 * 1024 * 1024))
            actual = builder_dispute_identity(files, closure, arch, role, scan['image_id'], Path(__file__).resolve().parent.parent)
            disputes = review_glibc_disputes(load_glibc_review(),
                       actual, grouped, tracker, arch, role)
            with (directory / f'{role}-glibc-review.json').open('x') as out:
                json.dump({'architecture': arch, 'role': role, 'tracker': record,
                           'closure_sha256': sha(closure), 'image_id': scan['image_id'],
                           'matched': disputes}, out, sort_keys=True)
                out.write('\n')
        matched = {(row['source'], row['version'], row['id']) for row in historical + locale + disputes}
        require(len(matched) == len(historical) + len(locale) + len(disputes), 'overlapping builder dispositions')
        builder_unresolved += len(grouped) - len(matched)
        if role == 'native':
            linked_result = decode(read(directory / 'linked-advisories.json', LIMIT))
            require(linked_result == assess(closure, tracker, record, arch, role, linked), 'linked runtime advisory evidence mismatch')
            unresolved = linked_result['unresolved']
            if native_export is not None:
                reviewed = actual_linked_review(native_export, closure, linked, linked_result, tracker, runtime)
                with (directory / 'linked-review.json').open('x') as out:
                    json.dump(reviewed, out, sort_keys=True, indent=2)
                    out.write('\n')
                unresolved = reviewed['unresolved']
                print(f"Debian {arch}: {linked_result['unresolved'] - unresolved} exact linked source dispositions matched")
    # Full source-package reports include code not installed in the builder
    # (e.g. Linux kernel code when only UAPI headers are present). They are
    # review inputs, not an assertion that all such code is installed.
    # Every actual scanner finding, unresolved builder vendor record and still
    # unresolved linked-source record blocks admission. Grouping cannot waive
    # a finding, and neither no-DSA nor severity is an exclusion criterion.
    print(f'Debian {arch}: {builder_unresolved} unresolved builder advisory groups; '
          f'{unresolved} unresolved linked-source records')
    require(builder_unresolved == 0 and unresolved == 0, 'Debian security review required before native admission')


def collect_uapi(image_id):
    """Record actual installed UAPI package paths in the read-only native builder.

    This is evidence for an individual kernel-source review, not a package
    name-based vulnerability exclusion. No package bytes are exported.
    """
    require(re.fullmatch(r'sha256:[0-9a-f]{64}', image_id), 'invalid UAPI builder identity')
    package = 'linux-libc-dev'
    identity = subprocess.check_output(['dpkg-query', '-W', '-f=${db:Status-Abbrev}\t${Package}\t${Architecture}\t${Version}\t${source:Package}\t${source:Version}\n', package], timeout=15).decode('ascii').strip('\n').split('\t')
    require(len(identity) == 6 and identity[0] == 'ii ' and identity[1] == package and
            NAME.fullmatch(identity[2]) and VERSION.fullmatch(identity[3]) and identity[4] == 'linux' and
            VERSION.fullmatch(identity[5]), 'invalid installed UAPI package identity')
    paths = subprocess.check_output(['dpkg-query', '-L', package], timeout=15).decode('ascii').splitlines()
    require(0 < len(paths) <= 10000 and len(set(paths)) == len(paths), 'invalid UAPI package path inventory')
    entries = []
    size = 0
    for path in sorted(paths):
        require(path == '/.' or (path.startswith('/') and path == str(PurePosixPath(path)) and
                '..' not in PurePosixPath(path).parts and re.fullmatch(r'/[A-Za-z0-9_+./-]+', path)),
                'unexpected UAPI package path')
        try:
            metadata = os.lstat(path)
        except FileNotFoundError:
            # Slim images may intentionally omit dpkg-declared documentation.
            # Retain this observation; never treat a missing header as normal.
            require(path.startswith('/usr/share/doc/'), 'installed UAPI header path missing')
            entries.append({'path': path, 'type': 'missing'})
            continue
        entry = {'path': path, 'mode': stat.S_IMODE(metadata.st_mode)}
        if stat.S_ISDIR(metadata.st_mode):
            entry['type'] = 'directory'
        elif stat.S_ISLNK(metadata.st_mode):
            target = os.readlink(path)
            require(re.fullmatch(r'[A-Za-z0-9_+./-]{1,1024}', target), 'unexpected UAPI symlink')
            entry.update(type='symlink', target=target)
        else:
            require(stat.S_ISREG(metadata.st_mode) and metadata.st_size <= 16 * 1024 * 1024,
                    'unexpected UAPI file type or size')
            size += metadata.st_size
            require(size <= 128 * 1024 * 1024, 'UAPI file inventory exceeds size limit')
            with open(path, 'rb') as stream:
                entry.update(type='file', bytes=metadata.st_size,
                             sha256=hashlib.file_digest(stream, 'sha256').hexdigest())
        entries.append(entry)
    return {'image_id': image_id, 'package': identity[1], 'architecture': identity[2],
            'version': identity[3], 'source': identity[4], 'source_version': identity[5], 'entries': entries}


def builder_locale_roots(arch):
    triplet = {'amd64': 'x86_64-linux-gnu', 'arm64': 'aarch64-linux-gnu'}[arch]
    return ('usr/lib/locale', 'usr/share/i18n', 'usr/share/locale/locale.alias',
            f'usr/lib/{triplet}/gconv', 'usr/lib/gconv', 'usr/local/lib/locale')


def builder_files(stream, closure_raw, arch, role, image_id):
    """Inspect an exact builder export; retain no package payload bytes.

    Package declarations are distinct from the actual locale filesystem,
    including generated (not package-owned) locale data and symlinks. This
    evidence is collected for review, not itself an advisory disposition.
    """
    require(re.fullmatch(r'sha256:[a-f0-9]{64}', image_id), 'invalid builder image identity')
    packages, _ = identities(decode(closure_raw), arch, role)
    names = {}
    for key in packages:
        names.setdefault(key[0], []).append(key)
    declared, locale, seen = {}, {}, set()
    total = retained = 0
    roots = builder_locale_roots(arch)
    ancestors = {str(parent) for root in roots for parent in PurePosixPath(root).parents}
    ancestors.update(('lib', 'lib64'))

    def safe_path(name):
        return (0 < len(name) <= 4096 and not name.startswith('/') and
                name == str(PurePosixPath(name)) and '..' not in PurePosixPath(name).parts and
                all(ord(c) >= 32 and ord(c) != 127 for c in name))

    def contents(tar, member, limit):
        nonlocal retained
        require(member.isfile() and 0 <= member.size <= limit, 'invalid builder evidence member')
        retained += member.size
        require(retained <= 256 * 1024 * 1024, 'builder evidence exceeds size limit')
        with tar.extractfile(member) as payload:
            data = payload.read(member.size + 1)
        require(len(data) == member.size, 'truncated builder evidence member')
        return data

    with tarfile.open(fileobj=stream, mode='r|') as tar:
        for member in tar:
            name = member.name.removeprefix('./')
            if name in ('', '.') and member.isdir():
                continue
            require(safe_path(name) and name not in seen and len(seen) < 200000 and
                    type(member.size) is int and member.size >= 0, 'invalid or duplicate builder export member')
            seen.add(name)
            total += member.size
            require(total <= 4 * 1024 * 1024 * 1024, 'builder export exceeds size limit')
            match = re.fullmatch(r'var/lib/dpkg/info/([a-z0-9+.-]+)(?::([a-z0-9]+))?\.list', name)
            if match:
                package, suffix = match.groups()
                candidates = [key for key in names.get(package, []) if suffix is None or key[1] == suffix]
                require(len(candidates) == 1 and candidates[0] not in declared,
                        'unexpected or duplicate installed package path list')
                data = contents(tar, member, 8 * 1024 * 1024)
                paths = data.decode('utf-8').splitlines()
                require(len(paths) <= 100000 and len(set(paths)) == len(paths) and
                        all(path == '/.' or (path.startswith('/') and safe_path(path[1:])) for path in paths),
                        'invalid installed package path list')
                declared[candidates[0]] = {'paths': sorted(paths), 'list_sha256': sha(data)}
            if name in ancestors or any(name == root or name.startswith(root + '/') for root in roots):
                row = {'mode': member.mode}
                if member.isdir():
                    row['type'] = 'directory'
                elif member.issym() or member.islnk():
                    require(0 < len(member.linkname) <= 4096 and
                            all(ord(c) >= 32 and ord(c) != 127 for c in member.linkname),
                            'invalid builder locale link')
                    row.update(type='symlink' if member.issym() else 'hardlink', target=member.linkname)
                else:
                    data = contents(tar, member, 64 * 1024 * 1024)
                    row.update(type='file', bytes=len(data), sha256=sha(data))
                locale[name] = row
    require(set(declared) == set(packages), 'builder path lists differ from authenticated closure')
    return {'architecture': arch, 'role': role, 'image_id': image_id,
            'closure_sha256': sha(closure_raw),
            'package_declarations': [{'name': key[0], 'architecture': key[1], **declared[key]}
                                     for key in sorted(declared)],
            'locale_roots': list(roots), 'locale_entries': locale}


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
    p = commands.add_parser('uapi-files')
    p.add_argument('image_id')
    p = commands.add_parser('builder-files')
    p.add_argument('closure', type=Path)
    p.add_argument('arch', choices=('amd64', 'arm64'))
    p.add_argument('role', choices=('native', 'go'))
    p.add_argument('image_id')
    p = commands.add_parser('runtime-files')
    p.add_argument('archive', type=Path)
    p.add_argument('image_id')
    p.add_argument('application', type=Path)
    p.add_argument('decoder', type=Path)
    f = commands.add_parser('fetch')
    f.add_argument('destination', type=Path)
    p = commands.add_parser('capture-vendor-history')
    p.add_argument('tracker', type=Path)
    p.add_argument('output', type=Path)
    p.add_argument('closures', type=Path, nargs='+')
    p.add_argument('--retain', type=Path)
    for command in ('report', 'require-clean'):
        p = commands.add_parser(command)
        p.add_argument('tracker', type=Path)
        p.add_argument('closure', type=Path)
        p.add_argument('arch', choices=('amd64', 'arm64'))
        p.add_argument('role', choices=('native', 'go'))
        p.add_argument('output', type=Path)
        p.add_argument('--linked', type=Path)
    p = commands.add_parser('gate')
    p.add_argument('directory', type=Path)
    p.add_argument('tracker', type=Path)
    p.add_argument('arch', choices=('amd64', 'arm64'))
    p.add_argument('linked', type=Path)
    p.add_argument('--native-export', type=Path)
    p.add_argument('--runtime-filesystem', type=Path)
    p.add_argument('--runtime-image')
    p.add_argument('--application', type=Path)
    p = commands.add_parser('builder-scan')
    p.add_argument('closure', type=Path)
    p.add_argument('report', type=Path)
    p.add_argument('sbom', type=Path)
    p.add_argument('arch', choices=('amd64', 'arm64'))
    p.add_argument('role', choices=('native', 'go'))
    p.add_argument('target')
    p.add_argument('image_id')
    p.add_argument('output', type=Path)
    args = parser.parse_args()
    if args.operation == 'uapi-files':
        print(json.dumps(collect_uapi(args.image_id), sort_keys=True))
        return
    if args.operation == 'builder-files':
        print(json.dumps(builder_files(sys.stdin.buffer, read(args.closure, CLOSURE_LIMIT),
                                       args.arch, args.role, args.image_id), sort_keys=True))
        return
    if args.operation == 'runtime-files':
        print(json.dumps(runtime_inventory(args.archive, args.image_id, args.application, args.decoder), sort_keys=True))
        return
    if args.operation == 'gate':
        gate(args.directory, args.tracker, args.arch, args.linked, args.native_export,
             args.runtime_filesystem, args.runtime_image, args.application)
        return
    if args.operation == 'builder-scan':
        raw = read(args.closure, CLOSURE_LIMIT)
        report = read(args.report, 64 * 1024 * 1024)
        sbom = read(args.sbom, 64 * 1024 * 1024)
        findings = check_builder_scan(raw, decode(report), decode(sbom), args.arch, args.role, args.target, args.image_id)
        with args.output.open('x') as out:
            json.dump({'architecture': args.arch, 'role': args.role, 'image_id': args.image_id,
                       'closure_sha256': sha(raw), 'report_sha256': sha(report), 'sbom_sha256': sha(sbom),
                       'findings': findings}, out, sort_keys=True)
            out.write('\n')
        print(f"Debian {args.arch} {args.role} exact builder scan: {len(findings)} findings")
        return
    if args.operation == 'fetch':
        fetch(args.destination)
        return
    tracker, record = load_tracker(args.tracker)
    if args.operation == 'capture-vendor-history':
        require(0 < len(args.closures) <= 16, 'invalid historical closure count')
        previous = decode(read(args.retain, 8 * 1024 * 1024)) if args.retain is not None else None
        history = capture_vendor_history([decode(read(p, CLOSURE_LIMIT)) for p in args.closures], tracker, record, previous)
        with args.output.open('x') as out:
            json.dump(history, out, sort_keys=True, indent=2)
            out.write('\n')
        return
    linked = read(args.linked, CLOSURE_LIMIT).decode('ascii') if args.linked else None
    result = assess(read(args.closure, CLOSURE_LIMIT), tracker, record, args.arch, args.role, linked)
    with args.output.open('x') as out:
        json.dump(result, out, sort_keys=True, indent=2)
        out.write('\n')
    print(f"Debian {args.arch} {result['scope']}: {len(result['components'])} source identities, "
          f"{result['unresolved']} unresolved tracker records")
    unresolved_rows = [(component['source'], component['version'], issue['id'], issue['reason'])
                       for component in result['components'] for issue in component['issues']
                       if issue['status'] == 'unresolved']
    for row in unresolved_rows[:100]:
        print(*row)
    if len(unresolved_rows) > 100:
        print('Additional records retained in the complete advisory report:', len(unresolved_rows) - 100)
    if args.operation == 'require-clean':
        require(result['state'] == 'no-unresolved-tracker-records', 'unresolved Debian advisory records require review')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        raise SystemExit('Debian advisory assessment refused: ' + str(error)) from None
