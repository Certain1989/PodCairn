#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Read-only inspection of exact vendor runtime archives, not runtime admission."""
import argparse
import datetime as dt
import email.utils
import gzip
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import resource
import runpy
import shutil
import struct
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).parent
R = runpy.run_path(str(HERE / 'runtime-role-inventory.py'))


class ObservationError(ValueError):
    pass


def require(ok, message):
    if not ok:
        raise ObservationError(message)


def failure_record(stage, exc):
    result = {'stage': stage, 'category': type(exc).__name__}
    if type(exc) is ObservationError:
        result['reason'] = str(exc)  # fixed messages from this module only
    return result


ORIGIN = 'https://download.docker.com/linux/ubuntu/'
KEY = '9DC858229FC7DD38854AE2D88D81803C0EBFCD88'
VERSIONS = {'docker-ce': '5:29.10.2-1~ubuntu.24.04~noble',
            'docker-ce-cli': '5:29.10.2-1~ubuntu.24.04~noble',
            'containerd.io': '2.4.3-1~ubuntu.24.04~noble'}
# These are the installation paths in the vendor DEB packaging recipes.
# In particular, docker-init is a daemon helper, not a PATH executable.
BINARIES = {'docker-ce': {'dockerd': 'usr/bin/dockerd', 'docker-proxy': 'usr/bin/docker-proxy',
                          'docker-init': 'usr/libexec/docker/docker-init'},
            'docker-ce-cli': {'docker': 'usr/bin/docker'},
            'containerd.io': {name: 'usr/bin/' + name for name in
                              ('containerd', 'containerd-shim-runc-v2', 'runc', 'ctr')}}
MAX_ARCHIVE = 100 * 2**20
MAX_TAR = 512 * 2**20
MAX_INDEX = 16 * 2**20
ENV = R['ENV']


def digest(path):
    with path.open('rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


def command(args, stage, *, timeout=60, limit=8*2**20):
    # Enforce the capture bound while the subprocess runs, not after buffering
    # arbitrarily large parser/scanner output in memory.
    def limit_file():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (limit, limit))
    with tempfile.TemporaryFile() as stdout, tempfile.TemporaryFile() as stderr:
        result = subprocess.run(args, env=ENV, stdout=stdout, stderr=stderr,
                                timeout=timeout, preexec_fn=limit_file)
        require(result.returncode == 0 and max(stdout.tell(), stderr.tell()) < limit,
                stage + ' failed')
        stdout.seek(0)
        return stdout.read(limit)


def fetch(relative, target, maximum):
    require(re.fullmatch(r'[A-Za-z0-9._+~/\-]+', relative) and
            all(p not in ('', '.', '..') for p in relative.split('/')), 'invalid vendor path')
    status = command(['/usr/bin/curl', '--disable', '--fail', '--silent', '--show-error',
             '--proto', '=https', '--connect-timeout', '20', '--max-time', '120',
             '--retry', '2', '--retry-max-time', '60',
             '--max-filesize', str(maximum), '--output', str(target),
             '--write-out', '%{http_code}', ORIGIN + relative],
            'vendor HTTPS download', timeout=190, limit=max(8192, maximum+1))
    require(status == b'200' and 0 < target.stat().st_size <= maximum, 'invalid vendor response')


def key_identity(raw):
    keys, primary = [], False
    for line in raw.decode('utf-8').splitlines():
        fields = line.split(':')
        if fields[0] == 'pub':
            primary = True
        elif fields[0] == 'sub':
            primary = False
        elif fields[0] == 'fpr' and primary:
            require(len(fields) >= 10, 'invalid key fingerprint record')
            keys.append(fields[9])
            primary = False
    require(keys == [KEY], 'unexpected vendor primary signing key')


def signature_identity(raw):
    lines = [line.split() for line in raw.decode('utf-8').splitlines() if line.startswith('[GNUPG:] ')]
    require(not any(row[1] in {'BADSIG', 'ERRSIG', 'EXPKEYSIG', 'REVKEYSIG', 'EXPSIG', 'NO_PUBKEY'}
                    for row in lines), 'invalid vendor archive signature')
    require({row[-1] for row in lines if row[1] == 'VALIDSIG' and len(row) >= 12} == {KEY},
            'unexpected vendor archive signer')


def release_index(raw, arch, now):
    fields, hashes, section = {}, {}, None
    for line in raw.decode('utf-8').splitlines():
        if line.startswith(' '):
            if section == 'SHA256':
                parts = line.split()
                require(len(parts) == 3 and re.fullmatch(r'[0-9a-f]{64}', parts[0]) and
                        parts[1].isdigit() and parts[2] not in hashes, 'invalid signed index digest')
                hashes[parts[2]] = {'sha256': parts[0], 'bytes': int(parts[1])}
        elif line:
            section, sep, value = line.partition(':')
            require(sep and section not in fields, 'duplicate or invalid Release field')
            fields[section] = value.strip()
    # Docker's repository metadata has historically supplied Suite without
    # Codename. The signed Suite is mandatory; a contradictory optional
    # Codename is never accepted. Do not infer the suite from the URL alone.
    require(fields.get('Origin') == 'Docker' and fields.get('Codename', 'noble') == 'noble' and
            fields.get('Suite') == 'noble' and arch in fields.get('Architectures', '').split() and
            'stable' in fields.get('Components', '').split(), 'unexpected signed release scope')
    date = email.utils.parsedate_to_datetime(fields['Date'])
    require(date.tzinfo and date <= now + dt.timedelta(hours=1), 'invalid signed release date')
    if 'Valid-Until' in fields:
        expiry = email.utils.parsedate_to_datetime(fields['Valid-Until'])
        require(expiry.tzinfo and now <= expiry, 'expired signed release')
    name = f'stable/binary-{arch}/Packages'
    chosen = name + '.gz' if name + '.gz' in hashes else name
    require(chosen in hashes and 0 < hashes[chosen]['bytes'] <= MAX_INDEX, 'missing bounded signed index')
    return {'date': date.isoformat(), 'suite': fields['Suite'], 'codename': fields.get('Codename'),
            'index': chosen, **hashes[chosen]}


def packages(raw, arch):
    require(len(raw) <= MAX_INDEX, 'oversize decoded vendor index')
    selected = {}
    for paragraph in raw.decode('utf-8').replace('\r\n', '\n').split('\n\n'):
        fields = {}
        for line in paragraph.splitlines():
            if line and not line.startswith((' ', '\t')):
                key, sep, value = line.partition(':')
                # Deb822 permits empty values and tabs after the colon.
                # Continuations are ignored only for fields not used as identity.
                require(sep and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9-]*', key) and
                        key.lower() not in fields, 'invalid package metadata field')
                fields[key.lower()] = value.strip()
            elif line:
                require(fields and next(reversed(fields)) not in
                        {'package','version','architecture','filename','size','sha256'},
                        'folded package identity field')
        name = fields.get('package')
        if name not in VERSIONS or fields.get('version') != VERSIONS[name]:
            continue
        require(name not in selected and fields.get('architecture') == arch and
                re.fullmatch(r'[0-9a-f]{64}', fields.get('sha256', '')) and
                re.fullmatch(r'[1-9][0-9]{0,9}', fields.get('size', '')) and
                int(fields['size']) <= MAX_ARCHIVE and
                re.fullmatch(r'dists/noble/pool/stable/' + arch + r'/[A-Za-z0-9_.+~-]+\.deb', fields.get('filename', '')),
                'invalid or duplicate exact vendor package')
        selected[name] = {'package': name, 'version': VERSIONS[name], 'architecture': arch,
                          'sha256': fields['sha256'], 'bytes': int(fields['size']), 'filename': fields['filename']}
    require(selected.keys() == VERSIONS.keys(), 'incomplete exact vendor package set')
    return selected


def members(tar_path, expected, work, arch):
    """Copy only fixed regular ELF files to non-executable private files."""
    found = {}
    paths = {path: name for name, path in expected.items()}
    with tarfile.open(tar_path, 'r:') as tar:
        for member in tar:
            path = member.name.removeprefix('./')
            if path not in paths:
                continue
            name = paths[path]
            require(name not in found and member.isfile() and 64 <= member.size <= R['MAX_BINARY'],
                    'invalid or duplicate runtime member')
            target = work / name
            with tar.extractfile(member) as source, target.open('xb') as out:
                header = source.read(64)
                require(header[:6] == b'\x7fELF\x02\x01' and len(header) == 64 and
                        struct.unpack_from('<H', header, 18)[0] == {'amd64': 62, 'arm64': 183}[arch],
                        'incorrect vendor binary architecture')
                out.write(header)
                shutil.copyfileobj(source, out)
            target.chmod(0o400)
            require(target.stat().st_size == member.size, 'runtime member size mismatch')
            found[name] = {**R['hash_regular'](target), 'archive_path': path}
    require(found.keys() == expected.keys(), 'missing runtime package member')
    return found


def inspect_package(path, row, work, arch, go):
    require(path.stat().st_size == row['bytes'] and digest(path) == row['sha256'], 'vendor archive digest mismatch')
    for key, field in (('package', 'Package'), ('version', 'Version'), ('architecture', 'Architecture')):
        require(command(['/usr/bin/dpkg-deb', '-f', str(path), field], 'package control identity').decode().strip() == row[key],
                'vendor archive control identity mismatch')
    # Dependency data are observed, never used as a solver or to run scriptlets.
    control = {}
    for field in ('Source', 'Depends', 'Pre-Depends', 'Recommends', 'Suggests', 'Conflicts', 'Breaks', 'Provides', 'Replaces'):
        raw = command(['/usr/bin/dpkg-deb', '-f', str(path), field], 'package dependency field').decode()
        require(len(raw) <= 8192, 'oversize package dependency field')
        value = ' '.join(raw.split())
        require(len(value) <= 8192 and re.fullmatch(r'[A-Za-z0-9_+.,:~() |<>=/\-]*', value), 'invalid package dependency field')
        control[field] = value
    tar_path = work / 'data.tar'
    def limit_file():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (MAX_TAR, MAX_TAR))
    with tar_path.open('xb') as out:
        subprocess.run(['/usr/bin/dpkg-deb', '--fsys-tarfile', str(path)], env=ENV,
                       stdout=out, stderr=subprocess.DEVNULL, check=True, timeout=60, preexec_fn=limit_file)
    found = members(tar_path, BINARIES[row['package']], work, arch)
    tar_path.unlink()
    for name, info in found.items():
        binary = work / name
        headers = command(['/usr/bin/readelf', '-W', '-l', '-d', str(binary)], 'vendor ELF inspection').decode()
        info['elf'] = R['elf_metadata'](headers)
        info['interpreter'] = R['elf_interpreter'](headers, arch)
        if name != 'docker-init':
            try:
                raw = command([str(go), 'version', '-m', '-json', str(binary)], 'vendor Go metadata')
                info['go'], info['go_metadata'] = R['observe_go_metadata'](raw, arch)
                info['go_source_observations'] = R['go_source_observations'](raw)
                if info['go'] is None:
                    info['go_error'] = 'GoMetadataError'
            except (ValueError, KeyError, TypeError, AttributeError, OSError, EOFError, tarfile.TarError, subprocess.SubprocessError) as exc:
                info['go'] = None
                info['go_error'] = type(exc).__name__
        require(digest(binary) == info['sha256'], 'vendor binary changed during inspection')
    return {'identity': row, 'control': control, 'binaries': found}


def scan_messages(raw, advisory_path):
    stream = raw.decode(); offset = 0; messages = []
    def unique(pairs):
        value = dict(pairs)
        require(len(value) == len(pairs), 'duplicate scanner JSON field')
        return value
    decoder = json.JSONDecoder(object_pairs_hook=unique)
    while offset < len(stream):
        if stream[offset].isspace():
            offset += 1
            continue
        message, offset = decoder.raw_decode(stream, offset)
        messages.append(message)
    require(messages and type(messages[0]) is dict and 'config' in messages[0] and
            all(type(m) is dict and len(m) == 1 and set(m) <=
                {'config','progress','SBOM','sbom','osv','finding'} for m in messages) and
            sum('config' in m for m in messages) == 1, 'unexpected runtime scan messages')
    observations = [m['osv'] for m in messages if 'osv' in m]
    findings = [m['finding'] for m in messages if 'finding' in m]
    require(all(type(x) is dict and type(x.get('id')) is str and
                advisory_path.fullmatch('ID/'+x['id']+'.json') for x in observations),
            'invalid runtime advisory observation')
    ids = {x['id'] for x in observations}
    require(all(type(f) is dict and
            type(f.get('osv')) is str and f['osv'] in ids for f in findings),
            'unbound runtime advisory observation')
    return observations, findings


def scan_runtime(report, work, go, scanner, checkpoint):
    # The scanner is the existing pinned, synthetic-control-tested Go tool.
    # Keep every emitted advisory and finding, even if module scope is unclear.
    db = runpy.run_path(str(HERE / 'go-vulndb.py'))
    scanner_meta = json.loads(command([str(go), 'version', '-m', '-json', str(scanner)], 'scanner identity'))
    require(scanner_meta['Path'] == 'golang.org/x/vuln/cmd/govulncheck' and
            scanner_meta['Main']['Version'] == db['SCANNER'], 'unexpected scanner identity')
    report['scanner'] = {'version': db['SCANNER'], 'sha256': digest(scanner)}
    report['go_scan_state'] = 'incomplete'
    root = work / 'advisory-db'
    db['fetch'](root)
    report['go_db'] = db['verify'](root)
    records = report['go_advisory_records'] = {}
    checkpoint()
    for name, package in report['packages'].items():
        for binary, info in package.get('binaries', {}).items():
            if binary == 'docker-init':
                info['go_scan'] = 'not-scanned-native-program-scope-unverified'
                checkpoint()
                continue
            phase = 'binary-advisory'
            try:
                path = work / name / binary
                raw = command([str(scanner), '-json', '-mode=binary', '-db', (root/'db').as_uri(), str(path)],
                              'runtime binary advisory scan', timeout=240, limit=64*2**20)
                observations, findings = scan_messages(raw, db['REPORT'])
                ids = {x['id'] for x in observations}
                # Store original scanner observations and corresponding DB records.
                info['go_scan'] = {'status':'observed','findings':findings,'advisories':observations,
                                   'complete_module_scope':'unverified'}
                for ident in sorted(ids):
                    records[ident] = db['decode']((root/'db/ID'/(ident+'.json')).read_bytes())
                metadata = info.get('go')
                if metadata is not None and not any('replacement' in m for m in metadata['modules']):
                    phase = 'module-scope'
                    scope = {'stdlib':metadata['go_version'], 'toolchain':metadata['go_version']}
                    for m in metadata['modules']:
                        require(m['module'] not in scope, 'duplicate runtime Go module identity')
                        scope[m['module']] = m['version']
                    phase = 'authoritative-projection'
                    relevant = db['relevant_records'](root, scope)
                    records.update(relevant)
                    projection = db['record_projection'](scope,relevant)
                    info['go_scan']['module_projection'] = {'scope': scope, 'relevant_ids': sorted(relevant),
                                                            'relevant_sha256': projection}
                    phase = 'scanner-scope-consistency'
                    require(ids <= relevant.keys(), 'scanner observation outside module scope')
                    for finding in findings:
                        trace = finding.get('trace')
                        require(type(trace) is list and len(trace) == 1 and type(trace[0]) is dict,
                                'invalid binary finding trace')
                        module, version = trace[0].get('module'), trace[0].get('version')
                        require(type(module) is str and module in scope and
                                (version == scope[module] or (module in {'stdlib', 'toolchain'} and
                                  version == 'v' + scope[module].removeprefix('go'))) and
                                any(row['package']['name'] == module for row in relevant[finding['osv']]['affected']),
                                'binary finding module identity mismatch')
                    info['go_scan'].update(complete_module_scope=scope, relevant_ids=sorted(relevant),
                                           relevant_sha256=projection)
                phase = 'binary-recheck'
                require(digest(path) == info['sha256'], 'runtime binary changed during scan')
            except (ValueError, KeyError, TypeError, AttributeError, OSError, EOFError, tarfile.TarError, subprocess.SubprocessError) as exc:
                info['go_scan_error'] = failure_record(phase, exc)
            checkpoint()
    require(db['verify'](root) == report['go_db'] and digest(scanner) == report['scanner']['sha256'],
            'runtime inspection database or scanner changed')
    report['go_scan_state'] = 'observed'


def preserve_report(report, output):
    # Atomic replacement in a newly created private directory. Only the exact
    # receipt and authenticated public metadata files are uploaded by CI.
    evidence = json.dumps(report, sort_keys=True, indent=2) + '\n'
    require(len(evidence.encode()) <= 128*2**20, 'oversize vendor observation')
    pending = output / 'receipt.pending'
    with pending.open('x') as out:
        out.write(evidence)
    os.replace(pending, output / 'receipt.json')


def collect(arch, context, output, go, scanner):
    require(platform.machine() == R['ARCHES'][arch] and go.is_absolute(), 'wrong native inspection environment')
    output.mkdir(mode=0o700)
    report = {**context, 'architecture': arch, 'kind': 'vendor-runtime-input-observation',
              'admission': 'not-qualified', 'installation': 'not-run', 'execution': 'not-run',
              'dependency_closure': 'unverified', 'status': 'incomplete', 'packages': {}}
    stage = 'public-key'
    preserve_report(report, output)
    try:
        with tempfile.TemporaryDirectory(prefix='runtime-vendor-') as tmp:
            work = Path(tmp)
            home = work / 'gnupg'; home.mkdir(mode=0o700)
            key = work / 'vendor-key.asc'; fetch('gpg', key, 1024*1024)
            key_identity(command(['/usr/bin/gpg', '--no-options', '--homedir', str(home), '--batch', '--with-colons',
                                  '--show-keys', str(key)], 'vendor public key fingerprint'))
            ring = work / 'vendor.gpg'
            command(['/usr/bin/gpg', '--no-options', '--homedir', str(home), '--batch', '--dearmor',
                     '--output', str(ring), str(key)], 'vendor keyring conversion')
            shutil.copyfile(key, output/key.name)
            report['signing_key'] = {'fingerprint': KEY, 'sha256': digest(key)}
            stage = 'release-signature'
            signed = work / 'InRelease'; fetch('dists/noble/InRelease', signed, 2*2**20)
            clear = work / 'Release'
            signature_identity(command(['/usr/bin/gpgv', '--homedir', str(home), '--keyring', str(ring),
                                        '--status-fd=1', '--output', str(clear), str(signed)], 'vendor Release signature'))
            # Preserve the signature-verified file even if its suite/index
            # cannot be accepted, so a failed run can be diagnosed offline.
            shutil.copyfile(signed, output/signed.name)
            report['signed_release_sha256'] = digest(signed)
            stage = 'release-scope'
            identity = release_index(clear.read_bytes(), arch, dt.datetime.now(dt.timezone.utc))
            report['release'] = {**identity, 'signer': KEY, 'key_sha256': digest(key), 'release_sha256': digest(signed)}
            stage = 'package-index'
            index = work / Path(identity['index']).name
            fetch('dists/noble/' + identity['index'], index, identity['bytes'])
            require(index.stat().st_size == identity['bytes'] and digest(index) == identity['sha256'], 'vendor index digest mismatch')
            shutil.copyfile(index, output/index.name)
            if index.suffix == '.gz':
                with gzip.open(index, 'rb') as f:
                    data = f.read(MAX_INDEX+1)
            else:
                data = index.read_bytes()
            rows = packages(data, arch)
            preserve_report(report, output)
            # All three packages have independent signed identities. A failed
            # inspection must not prevent obtaining evidence about the others.
            stage = 'package-observations'
            for name, row in sorted(rows.items()):
                location = work / name; location.mkdir()
                archive = location / 'package.deb'
                entry = report['packages'][name] = {'identity': row, 'archive_verified': False}
                phase = 'archive'
                try:
                    fetch(row['filename'], archive, row['bytes'])
                    require(archive.stat().st_size == row['bytes'] and digest(archive) == row['sha256'],
                            'vendor archive digest mismatch')
                    entry['archive_verified'] = True
                    phase = 'inspection'
                    entry.update(inspect_package(archive, row, location, arch, go))
                except (ValueError, KeyError, TypeError, AttributeError, OSError, EOFError, tarfile.TarError, subprocess.SubprocessError) as exc:
                    entry['failure'] = failure_record(phase, exc)
                preserve_report(report, output)
            if (report['packages'].keys() == VERSIONS.keys() and
                    all(p['archive_verified'] and 'failure' not in p and
                        p.get('binaries', {}).keys() == BINARIES[name].keys() for name, p in report['packages'].items())):
                report['package_observation'] = 'complete'
            else:
                report['package_observation'] = 'incomplete'
            preserve_report(report, output)
            # Inspect fixed system-library candidates for the actual vendor
            # ELF references without installing packages or invoking a loader.
            # This does not authenticate the host package archive or establish
            # the runtime loader's binding, environment or dlopen closure.
            programs = {name: info for package in report['packages'].values()
                        for name, info in package.get('binaries', {}).items()}
            report['static_dependencies'] = R['static_dependencies'](programs, arch)
            preserve_report(report, output)
            stage = 'advisory-observations'
            if scanner is None:
                report['go_scan_error'] = 'scanner-preparation-unavailable'
            else:
                try:
                    scan_runtime(report, work, go, scanner, lambda: preserve_report(report, output))
                except (ValueError, KeyError, TypeError, AttributeError, OSError, EOFError, tarfile.TarError, subprocess.SubprocessError) as exc:
                    report['go_scan_error'] = failure_record(stage, exc)
            # A complete observation is still never security admission. Missing
            # Go metadata/coverage remains explicit; docker-init is native code.
            if (report['package_observation'] == 'complete' and report.get('go_scan_state') == 'observed' and
                    'go_scan_error' not in report and
                    all(info.get('go_scan', {}).get('status') == 'observed' and
                        type(info['go_scan'].get('complete_module_scope')) is dict and
                        'go_scan_error' not in info
                        for p in report['packages'].values() for name, info in p['binaries'].items()
                        if name != 'docker-init')):
                report['status'] = 'observed'
    except (ValueError, KeyError, TypeError, AttributeError, OSError, EOFError, tarfile.TarError, subprocess.SubprocessError) as exc:
        # Never publish exception text, URLs, local paths or subprocess output.
        report['status'] = 'incomplete'
        report['failure'] = failure_record(stage, exc)
    finally:
        preserve_report(report, output)
    return report['status'] == 'observed'


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch', choices=R['ARCHES']); p.add_argument('revision'); p.add_argument('tree')
    p.add_argument('run_id'); p.add_argument('run_attempt'); p.add_argument('output', type=Path)
    p.add_argument('--go', type=Path, required=True)
    p.add_argument('--scanner', type=Path)
    a = p.parse_args()
    require(all(re.fullmatch(r'[0-9a-f]{40}', x) for x in (a.revision, a.tree)) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}', x) for x in (a.run_id, a.run_attempt)), 'invalid observation context')
    raise SystemExit(0 if collect(a.arch, {k: getattr(a, k) for k in ('revision','tree','run_id','run_attempt')},
                                  a.output, a.go, a.scanner) else 1)
