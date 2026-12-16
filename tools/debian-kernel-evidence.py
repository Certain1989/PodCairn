#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Collect authoritative affected-file evidence for unresolved kernel advisories.

This is diagnostic only. A candidate is not an admission disposition, and a
missing or ambiguous CNA record is not proof of affected-code absence.
"""
import argparse
import datetime as dt
import gzip
import json
from pathlib import Path, PurePosixPath
import os
import re
import resource
import runpy
import subprocess

security = runpy.run_path(str(Path(__file__).with_name('debian-security.py')))
require, decode, read, sha = (security[k] for k in ('require', 'decode', 'read', 'sha'))
URL = 'https://kernel.googlesource.com/pub/scm/linux/security/vulns'
CNA = 'f4215fc3-5b6b-47ff-a258-f7189bd81038'
REPO = 'https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git'
CVE = re.compile(r'CVE-(20\d\d)-\d{4,}\Z')
KERNEL_DIRS = {'arch', 'block', 'certs', 'crypto', 'drivers', 'fs', 'init', 'ipc',
               'kernel', 'lib', 'mm', 'net', 'security', 'sound', 'virt'}


def affected_files(record, ident):
    meta = record.get('cveMetadata', {})
    cna = record.get('containers', {}).get('cna', {})
    if (record.get('dataType') != 'CVE_RECORD' or meta.get('cveId') != ident or
            meta.get('state') != 'PUBLISHED' or meta.get('assignerOrgId') != CNA or
            cna.get('providerMetadata', {}).get('orgId') != CNA):
        return []
    affected = cna.get('affected')
    if type(affected) is not list or not 0 < len(affected) <= 64:
        return []
    files = set()
    for component in affected:
        paths = component.get('programFiles')
        if (component.get('vendor') != 'Linux' or component.get('product') != 'Linux' or
                component.get('repo') != REPO or type(paths) is not list or not 0 < len(paths) <= 256):
            return []
        for path in paths:
            if (type(path) is not str or not re.fullmatch(r'[A-Za-z0-9_+./-]{1,512}', path) or
                    path.startswith('/') or path != str(PurePosixPath(path)) or '..' in PurePosixPath(path).parts):
                return []
            files.add(path)
    return sorted(files)


def classify(paths, description):
    if not paths:
        return 'missing-or-ambiguous-affected-files'
    # A C/assembly implementation in a kernel-only directory is a review
    # candidate. Header files, generated interfaces, tools, mixed paths and
    # vendor descriptions suggesting UAPI impact need individual assessment.
    if re.search(r'\buapi\b|user[ -]?space header|linux-libc-dev', description, re.I):
        return 'requires-individual-review'
    for path in paths:
        p = PurePosixPath(path)
        if p.parts[0] not in KERNEL_DIRS or p.suffix not in ('.c', '.S') or 'include' in p.parts:
            return 'requires-individual-review'
    return 'kernel-implementation-candidate'


def collect_records(git, commit, groups, tracker):
    """List and read exact candidate blobs in batches, without checkout."""
    paths = {}
    for group in groups:
        ident = group['id']
        match = CVE.fullmatch(ident)
        if match:
            paths[f'cve/published/{match[1]}/{ident}.json'] = ident
    listing = git('ls-tree', '-r', '-z', '-l', commit, '--', 'cve/published')
    require(len(listing) <= 64 * 1024 * 1024, 'kernel advisory tree inventory exceeds limit')
    blobs = {}
    total = 0
    for entry in listing.split(b'\0'):
        if not entry:
            continue
        header, path = entry.split(b'\t', 1)
        path = path.decode('utf-8')
        if path not in paths:
            continue
        mode, kind, oid, size = header.decode('ascii').split()
        require(mode == '100644' and kind == 'blob' and re.fullmatch(r'[0-9a-f]{40}', oid) and
                size.isdecimal() and path not in blobs, 'unexpected kernel record object')
        size = int(size)
        total += size
        require(0 < size <= 2 * 1024 * 1024 and total <= 128 * 1024 * 1024,
                'kernel advisory records exceed size limit')
        blobs[path] = (oid, size)
    raw_records = {}
    results = []
    by_id = {}
    # The tree listing bounds sizes before requesting payloads. Validate every
    # batch response against the expected object and length, including EOF.
    if blobs:
        ordered = sorted(blobs)
        payload = git('cat-file', '--batch', input=''.join(blobs[p][0] + '\n' for p in ordered).encode('ascii'))
        cursor = 0
        for path in ordered:
            oid, size = blobs[path]
            end = payload.find(b'\n', cursor, cursor + 128)
            require(end >= 0 and payload[cursor:end] == f'{oid} blob {size}'.encode('ascii'),
                    'kernel advisory object identity mismatch')
            raw = payload[end + 1:end + 1 + size]
            cursor = end + 1 + size
            require(len(raw) == size and payload[cursor:cursor + 1] == b'\n',
                    'kernel advisory record truncated')
            cursor += 1
            ident = paths[path]
            record = decode(raw)
            affected = affected_files(record, ident)
            description = tracker['linux'].get(ident, {}).get('description', '')
            by_id[ident] = {'candidate': classify(affected, description), 'affected_files': affected,
                            'record_path': path, 'record_sha256': sha(raw), 'record_blob': oid}
            raw_records[ident] = raw.decode('utf-8')
        require(cursor == len(payload), 'unexpected trailing kernel record data')
    for group in groups:
        row = {'source': group['source'], 'version': group['version'], 'id': group['id'],
               'candidate': 'missing-or-ambiguous-affected-files', 'affected_files': []}
        row.update(by_id.get(group['id'], {}))
        results.append(row)
    return results, raw_records


def collect(directory, tracker_directory, repository):
    tracker, receipt = security['load_tracker'](tracker_directory)
    union = decode(read(directory / 'native-advisory-union.json', 64 * 1024 * 1024))
    closure_raw = read(directory / 'native-closure.json', security['CLOSURE_LIMIT'])
    closure = decode(closure_raw)
    require(union['tracker'] == receipt and union['closure_sha256'] == sha(closure_raw) and
            union['architecture'] == 'amd64' and union['role'] == 'native', 'kernel review input identity mismatch')
    history = decode(read(security['VENDOR_HISTORY'], 8 * 1024 * 1024))
    matched = security['review_vendor_history'](history, closure, tracker, receipt, union['groups'])
    resolved = {(x['source'], x['version'], x['id']) for x in matched}
    groups = [g for g in union['groups'] if g['source'] == 'linux' and
              (g['source'], g['version'], g['id']) not in resolved]
    require(0 < len(groups) <= 10000, 'unexpected unresolved kernel advisory count')
    files = decode(read(directory / 'native-files.json', 16 * 1024 * 1024))
    uapi_raw = read(directory / 'native-uapi-files.json', 4 * 1024 * 1024)
    uapi = decode(uapi_raw)
    packages = [p for p in closure['packages'] if p['source'] == 'linux']
    require(len(packages) == 1 and packages[0]['name'] == 'linux-libc-dev' and
            packages[0]['version'] == uapi['version'] and packages[0]['source_version'] == uapi['source_version'] and
            uapi['package'] == 'linux-libc-dev' and uapi['source'] == 'linux' and
            uapi['architecture'] == packages[0]['architecture'] and
            uapi['image_id'] == files['image_id'] and files['closure_sha256'] == sha(closure_raw),
            'kernel source and UAPI package boundary not established')
    declared = [p for p in files['package_declarations'] if p['name'] == 'linux-libc-dev' and
                p['architecture'] == uapi['architecture']]
    require(len(declared) == 1 and sorted(e['path'] for e in uapi['entries']) == declared[0]['paths'],
            'actual UAPI inventory differs from package declarations')
    for entry in uapi['entries']:
        path = entry['path']
        require(entry['type'] == 'directory' or (path.startswith(('/usr/include/', '/usr/lib/linux/uapi/')) and
                path.endswith('.h') and entry['type'] in ('file', 'symlink')) or
                (path.startswith('/usr/share/doc/') and entry['type'] in ('file', 'missing', 'symlink')),
                'unexpected non-header UAPI package entry')
    provenance, results, raw_records = fetch_records(repository, groups, tracker)
    output = {**provenance, 'tracker': receipt, 'closure_sha256': sha(closure_raw),
              'uapi_sha256': sha(uapi_raw), 'uapi_entries_sha256': security['canonical_digest'](uapi['entries']),
              'records': results, 'admission': 'diagnostic-only'}
    write_evidence(directory, output, raw_records)


def fetch_records(repository, groups, tracker):
    # Fetch once, without checking out or executing any upstream files. TLS and
    # Git object verification stay enabled; limit transfer, disk and duration.
    require(not repository.exists(), 'kernel evidence repository already exists')
    env = dict(os.environ, GIT_TERMINAL_PROMPT='0', GIT_CONFIG_GLOBAL='/dev/null',
               GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_COUNT='0')
    def limit_file():
        resource.setrlimit(resource.RLIMIT_FSIZE, (512 * 1024 * 1024, 512 * 1024 * 1024))
    subprocess.run(['git', '-c', 'http.sslVerify=true', '-c', 'fetch.fsckObjects=true',
                    '-c', 'transfer.fsckObjects=true', 'clone', '--depth=1', '--single-branch',
                    '--no-tags', '--no-checkout', '--branch', 'master', URL, str(repository)],
                   env=env, check=True, timeout=180, preexec_fn=limit_file)
    require(sum(p.stat().st_size for p in repository.rglob('*') if p.is_file()) <= 768 * 1024 * 1024,
            'kernel advisory repository exceeds size limit')
    def git(*args, input=None):
        return subprocess.check_output(['git', '-C', str(repository), *args], input=input, timeout=30, env=env)
    commit = git('rev-parse', 'HEAD').decode('ascii').strip()
    tree = git('rev-parse', 'HEAD^{tree}').decode('ascii').strip()
    require(re.fullmatch(r'[0-9a-f]{40}', commit) and re.fullmatch(r'[0-9a-f]{40}', tree),
            'invalid kernel advisory repository identity')
    now = dt.datetime.now(dt.timezone.utc)
    updated = dt.datetime.fromtimestamp(int(git('show', '-s', '--format=%ct', commit)), dt.timezone.utc)
    require(dt.timedelta(0) <= now - updated <= dt.timedelta(days=7), 'stale kernel advisory repository')
    results, raw_records = collect_records(git, commit, groups, tracker)
    return {'origin': URL, 'commit': commit, 'tree': tree, 'retrieved': now.isoformat(),
            'commit_time': updated.isoformat()}, results, raw_records


def source_groups(tracker, version):
    require(security['VERSION'].fullmatch(version) and tracker.get('linux'), 'missing kernel source identity')
    groups = [{'source': 'linux', 'version': version, 'id': row['id']} for row in
              security['assess_source'](tracker, 'linux', version) if row['status'] == 'unresolved']
    require(0 < len(groups) <= 10000, 'unexpected unresolved kernel advisory count')
    return groups


def collect_source(directory, tracker_directory, repository, version):
    # Diagnostic collection of public upstream records is independent of
    # registry access. This is a source-level selection only; it is not an
    # installed package inventory or a scanner/vendor union. Reconcile it
    # against actual builder evidence separately before considering a review.
    tracker, receipt = security['load_tracker'](tracker_directory)
    groups = source_groups(tracker, version)
    provenance, results, raw_records = fetch_records(repository, groups, tracker)
    output = {**provenance, 'tracker': receipt, 'requested_source_version': version,
              'scope': 'source-selection-only', 'records': results, 'admission': 'diagnostic-only'}
    write_evidence(directory, output, raw_records)


def write_evidence(directory, output, raw_records):
    results = output['records']
    with (directory / 'kernel-cna-evidence.json').open('x') as out:
        json.dump(output, out, sort_keys=True, indent=2); out.write('\n')
    with (directory / 'kernel-cna-records.json.gz').open('xb') as out:
        # Public upstream advisory records, not package or application payloads.
        with gzip.GzipFile(fileobj=out, mode='wb', mtime=0) as compressed:
            compressed.write(json.dumps(raw_records, sort_keys=True, separators=(',', ':')).encode())
    print(f'Kernel CNA diagnostic: {len(results)} records, '
          f'{sum(r["candidate"] == "kernel-implementation-candidate" for r in results)} implementation-only review candidates')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('evidence', type=Path)
    parser.add_argument('tracker', type=Path)
    parser.add_argument('repository', type=Path)
    parser.add_argument('--source-version', help='diagnostic source-only selection, without builder evidence')
    args = parser.parse_args()
    try:
        if args.source_version is None:
            collect(args.evidence, args.tracker, args.repository)
        else:
            collect_source(args.evidence, args.tracker, args.repository, args.source_version)
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        raise SystemExit('Kernel CNA evidence unavailable: ' + str(error)) from None
