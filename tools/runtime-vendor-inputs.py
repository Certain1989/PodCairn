#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Read-only inspection of exact vendor runtime archives, not runtime admission."""
import argparse
import datetime as dt
import email.utils
import gzip
import hashlib
import json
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
require = R['require']
ORIGIN = 'https://download.docker.com/linux/ubuntu/'
KEY = '9DC858229FC7DD38854AE2D88D81803C0EBFCD88'
VERSIONS = {'docker-ce': '5:29.10.2-1~ubuntu.24.04~noble',
            'docker-ce-cli': '5:29.10.2-1~ubuntu.24.04~noble',
            'containerd.io': '2.4.3-1~ubuntu.24.04~noble'}
BINARIES = {'docker-ce': {'dockerd', 'docker-proxy', 'docker-init'},
            'docker-ce-cli': {'docker'},
            'containerd.io': {'containerd', 'containerd-shim-runc-v2', 'runc', 'ctr'}}
MAX_ARCHIVE = 100 * 2**20
MAX_TAR = 512 * 2**20
MAX_INDEX = 16 * 2**20
ENV = R['ENV']


def digest(path):
    with path.open('rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


def command(args, stage, *, timeout=60, limit=8*2**20):
    result = subprocess.run(args, env=ENV, capture_output=True, timeout=timeout)
    require(result.returncode == 0 and max(len(result.stdout), len(result.stderr)) <= limit,
            stage + ' failed')
    return result.stdout


def fetch(relative, target, maximum):
    require(re.fullmatch(r'[A-Za-z0-9._+~/\-]+', relative) and
            all(p not in ('', '.', '..') for p in relative.split('/')), 'invalid vendor path')
    command(['/usr/bin/curl', '--disable', '--fail', '--silent', '--show-error',
             '--proto', '=https', '--connect-timeout', '20', '--max-time', '180',
             '--max-filesize', str(maximum), '--output', str(target), ORIGIN + relative],
            'vendor HTTPS download', timeout=190)
    require(0 < target.stat().st_size <= maximum, 'invalid vendor response size')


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
    require(fields.get('Origin') == 'Docker' and fields.get('Codename') == 'noble' and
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
    return {'date': date.isoformat(), 'index': chosen, **hashes[chosen]}


def packages(raw, arch):
    require(len(raw) <= MAX_INDEX, 'oversize decoded vendor index')
    selected = {}
    for paragraph in raw.decode('utf-8').split('\n\n'):
        fields = {}
        for line in paragraph.splitlines():
            if line and not line.startswith((' ', '\t')):
                key, sep, value = line.partition(': ')
                require(sep and key not in fields, 'invalid package metadata field')
                fields[key] = value
        name = fields.get('Package')
        if name not in VERSIONS or fields.get('Version') != VERSIONS[name]:
            continue
        require(name not in selected and fields.get('Architecture') == arch and
                re.fullmatch(r'[0-9a-f]{64}', fields.get('SHA256', '')) and
                re.fullmatch(r'[1-9][0-9]{0,9}', fields.get('Size', '')) and
                int(fields['Size']) <= MAX_ARCHIVE and
                re.fullmatch(r'dists/noble/pool/stable/' + arch + r'/[A-Za-z0-9_.+~%-]+\.deb', fields.get('Filename', '')),
                'invalid or duplicate exact vendor package')
        selected[name] = {'package': name, 'version': VERSIONS[name], 'architecture': arch,
                          'sha256': fields['SHA256'], 'bytes': int(fields['Size']), 'filename': fields['Filename']}
    require(selected.keys() == VERSIONS.keys(), 'incomplete exact vendor package set')
    return selected


def members(tar_path, expected, work, arch):
    """Copy only fixed regular ELF files to non-executable private files."""
    found = {}
    with tarfile.open(tar_path, 'r:') as tar:
        for member in tar:
            name = member.name.removeprefix('./')
            if not name.startswith('usr/bin/') or name.removeprefix('usr/bin/') not in expected:
                continue
            name = name.removeprefix('usr/bin/')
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
            found[name] = R['hash_regular'](target)
    require(found.keys() == expected, 'missing runtime package member')
    return found


def inspect_package(path, row, work, arch, go):
    require(path.stat().st_size == row['bytes'] and digest(path) == row['sha256'], 'vendor archive digest mismatch')
    for key, field in (('package', 'Package'), ('version', 'Version'), ('architecture', 'Architecture')):
        require(command(['/usr/bin/dpkg-deb', '-f', str(path), field], 'package control identity').decode().strip() == row[key],
                'vendor archive control identity mismatch')
    # Dependency and scriptlet data are observed, never executed or used as a solver.
    control = {}
    for field in ('Source', 'Depends', 'Pre-Depends', 'Recommends', 'Conflicts', 'Breaks', 'Provides'):
        value = command(['/usr/bin/dpkg-deb', '-f', str(path), field], 'package dependency field').decode().strip()
        require(len(value) <= 8192 and re.fullmatch(r'[A-Za-z0-9_+.,:~() |<>=/\-]*', value), 'invalid package dependency field')
        control[field] = value
    tar_path = work / 'data.tar'
    def limit_file():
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
        if name != 'docker-init':
            try:
                raw = command([str(go), 'version', '-m', '-json', str(binary)], 'vendor Go metadata')
                info['go'] = R['go_metadata'](raw.decode(), arch)
            except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
                info['go'] = None
                info['go_error'] = type(exc).__name__
        require(digest(binary) == info['sha256'], 'vendor binary changed during inspection')
    return {'identity': row, 'control': control, 'binaries': found}


def scan_runtime(report, work, go, scanner):
    # The scanner is the existing pinned, synthetic-control-tested Go tool.
    # Keep every emitted advisory and finding, even if module scope is unclear.
    db = runpy.run_path(str(HERE / 'go-vulndb.py'))
    scanner_meta = json.loads(command([str(go), 'version', '-m', '-json', str(scanner)], 'scanner identity'))
    require(scanner_meta['Path'] == 'golang.org/x/vuln/cmd/govulncheck' and
            scanner_meta['Main']['Version'] == db['SCANNER'], 'unexpected scanner identity')
    report['scanner'] = {'version': db['SCANNER'], 'sha256': digest(scanner)}
    root = work / 'advisory-db'
    db['fetch'](root)
    report['go_db'] = db['verify'](root)
    records = report['go_advisory_records'] = {}
    for name, package in report['packages'].items():
        for binary, info in package['binaries'].items():
            if binary == 'docker-init':
                info['go_scan'] = 'not-scanned-native-program-scope-unverified'
                continue
            try:
                path = work / name / binary
                raw = command([str(scanner), '-json', '-mode=binary', '-db', (root/'db').as_uri(), str(path)],
                              'runtime binary advisory scan', timeout=240, limit=64*2**20)
                stream = raw.decode(); offset = 0; messages = []
                decoder = json.JSONDecoder()
                while offset < len(stream):
                    if stream[offset].isspace():
                        offset += 1
                        continue
                    message, offset = decoder.raw_decode(stream, offset)
                    messages.append(message)
                require(messages and 'config' in messages[0] and
                        all(type(m) is dict and len(m) == 1 and set(m) <=
                            {'config','progress','SBOM','sbom','osv','finding'} for m in messages),
                        'unexpected runtime scan messages')
                observations = [m['osv'] for m in messages if 'osv' in m]
                findings = [m['finding'] for m in messages if 'finding' in m]
                ids = {x['id'] for x in observations}
                require(all(db['REPORT'].fullmatch('ID/'+i+'.json') for i in ids) and
                        all(f['osv'] in ids for f in findings), 'unbound runtime scan observation')
                # Store original scanner observations and corresponding DB records.
                info['go_scan'] = {'status':'observed','findings':findings,'advisories':observations,
                                   'complete_module_scope':'unverified'}
                for ident in sorted(ids):
                    records[ident] = db['decode']((root/'db/ID'/(ident+'.json')).read_bytes())
                metadata = info.get('go')
                if metadata is not None and not any('replacement' in m for m in metadata['modules']):
                    scope = {'stdlib':metadata['go_version'], 'toolchain':metadata['go_version']}
                    scope.update({m['module']:m['version'] for m in metadata['modules']})
                    relevant = db['relevant_records'](root, scope)
                    require(ids <= relevant.keys(), 'scanner observation outside module scope')
                    records.update(relevant)
                    info['go_scan'].update(complete_module_scope=scope, relevant_ids=sorted(relevant),
                                           relevant_sha256=db['record_projection'](scope,relevant))
                require(digest(path) == info['sha256'], 'runtime binary changed during scan')
            except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
                info['go_scan_error'] = type(exc).__name__
    require(db['verify'](root) == report['go_db'] and digest(scanner) == report['scanner']['sha256'],
            'runtime inspection database or scanner changed')


def collect(arch, context, output, go, scanner):
    require(platform.machine() == R['ARCHES'][arch] and go.is_absolute(), 'wrong native inspection environment')
    require(not output.exists(), 'vendor observation output already exists')
    report = {**context, 'architecture': arch, 'kind': 'vendor-runtime-input-observation',
              'admission': 'not-qualified', 'installation': 'not-run', 'execution': 'not-run',
              'dependency_closure': 'unverified', 'packages': {}}
    with tempfile.TemporaryDirectory(prefix='runtime-vendor-') as tmp:
        work = Path(tmp)
        home = work / 'gnupg'; home.mkdir(mode=0o700)
        key = work / 'vendor-key.asc'; fetch('gpg', key, 1024*1024)
        key_identity(command(['/usr/bin/gpg', '--no-options', '--homedir', str(home), '--batch', '--with-colons',
                              '--show-keys', str(key)], 'vendor public key fingerprint'))
        ring = work / 'vendor.gpg'
        command(['/usr/bin/gpg', '--no-options', '--homedir', str(home), '--batch', '--dearmor',
                 '--output', str(ring), str(key)], 'vendor keyring conversion')
        signed = work / 'InRelease'; fetch('dists/noble/InRelease', signed, 2*2**20)
        clear = work / 'Release'
        signature_identity(command(['/usr/bin/gpgv', '--homedir', str(home), '--keyring', str(ring),
                                    '--status-fd=1', '--output', str(clear), str(signed)], 'vendor Release signature'))
        identity = release_index(clear.read_bytes(), arch, dt.datetime.now(dt.timezone.utc))
        index = work / Path(identity['index']).name
        fetch('dists/noble/' + identity['index'], index, identity['bytes'])
        require(index.stat().st_size == identity['bytes'] and digest(index) == identity['sha256'], 'vendor index digest mismatch')
        if index.suffix == '.gz':
            with gzip.open(index, 'rb') as f:
                data = f.read(MAX_INDEX+1)
        else:
            data = index.read_bytes()
        report['release'] = {**identity, 'signer': KEY, 'key_sha256': digest(key), 'release_sha256': digest(signed)}
        rows = packages(data, arch)
        for name, row in sorted(rows.items()):
            location = work / name; location.mkdir()
            archive = location / 'package.deb'
            fetch(row['filename'], archive, row['bytes'])
            report['packages'][name] = inspect_package(archive, row, location, arch, go)
        # Preserve acquisition even when advisory scanning is incomplete.
        try:
            scan_runtime(report, work, go, scanner)
        except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
            report['go_scan_error'] = type(exc).__name__
        # Only authenticated public inputs and sanitized observations leave the private workspace.
        evidence = json.dumps(report, sort_keys=True, indent=2) + '\n'
        require(len(evidence.encode()) <= 128*2**20, 'oversize vendor observation')
        output.mkdir(mode=0o700)
        try:
            for path in (key, signed, index):
                shutil.copyfile(path, output/path.name)
            (output/'receipt.json').write_text(evidence)
        except BaseException:
            shutil.rmtree(output)
            raise


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch', choices=R['ARCHES']); p.add_argument('revision'); p.add_argument('tree')
    p.add_argument('run_id'); p.add_argument('run_attempt'); p.add_argument('output', type=Path)
    p.add_argument('--go', type=Path, required=True)
    p.add_argument('--scanner', type=Path, required=True)
    a = p.parse_args()
    require(all(re.fullmatch(r'[0-9a-f]{40}', x) for x in (a.revision, a.tree)) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}', x) for x in (a.run_id, a.run_attempt)), 'invalid observation context')
    collect(a.arch, {k: getattr(a, k) for k in ('revision','tree','run_id','run_attempt')}, a.output, a.go, a.scanner)
