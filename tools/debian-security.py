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
from pathlib import Path
import re
import subprocess
from urllib.parse import parse_qsl, unquote, urlsplit

URL = 'https://security-tracker.debian.org/tracker/data/json'
SUITE = 'trixie'
LIMIT = 256 * 1024 * 1024
CLOSURE_LIMIT = 4 * 1024 * 1024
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
    age = (now or dt.datetime.now(dt.timezone.utc)) - dt.datetime.fromisoformat(record['retrieved'])
    require(dt.timedelta(0) <= age <= dt.timedelta(days=7), 'stale or future Debian tracker evidence')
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


def gate(directory, tracker_directory, arch, linked_path):
    tracker, record = load_tracker(tracker_directory)
    linked = read(linked_path, CLOSURE_LIMIT).decode('ascii')
    findings = 0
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
        grouped = summarize_findings(scan['findings'])
        print(f"Debian {arch} {role}: {len(scan['findings'])} exact scanner findings across "
              f"{len(grouped)} source/version/advisory identities (all findings retained)")
        findings += len(scan['findings'])
        if role == 'native':
            linked_result = decode(read(directory / 'linked-advisories.json', LIMIT))
            require(linked_result == assess(closure, tracker, record, arch, role, linked), 'linked runtime advisory evidence mismatch')
            unresolved = linked_result['unresolved']
    # Full source-package reports include code not installed in the builder
    # (e.g. Linux kernel code when only UAPI headers are present). They are
    # review inputs, not an assertion that all such code is installed.
    # Every actual builder scanner finding and every unresolved linked-source
    # record remains a blocker; no no-DSA or severity-based suppression.
    print(f'Debian {arch}: {findings} builder scan findings; {unresolved} unresolved linked-source records')
    require(findings == 0 and unresolved == 0, 'Debian security review required before native admission')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='operation', required=True)
    f = commands.add_parser('fetch')
    f.add_argument('destination', type=Path)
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
    if args.operation == 'gate':
        gate(args.directory, args.tracker, args.arch, args.linked)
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
