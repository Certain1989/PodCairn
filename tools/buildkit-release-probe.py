#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Experimental official release acquisition; no BuildKit execution or admission."""
import base64
import datetime as dt
import hashlib
import json
from pathlib import Path, PurePosixPath
import platform
import re
import shutil
import runpy
import struct
import subprocess
import sys
import tarfile
import tempfile
import unittest

import security_policy

VERSION = 'v0.35.2'
COMMIT = '44bd8481ac316b532d5514834d7796cfcd1f4ec6'
# The signed annotated tag resolves to COMMIT. Provenance records the tag
# object, while the verified signing workflow certificate records COMMIT.
TAG_OBJECT = '17bd46fa9e1d34503234c13c66c5e1aa0aa3c5eb'
RUNC_VERSION = 'v1.6.0'
RUNC_COMMIT = '8445dfbfd07c1253fbe1264277655037e62bb1d6'
RUNC_KEY = 'C2428CD75720FACDCF76B6EA17DE5ECB75A1100E'
RUNC_KEYRING_SHA = '9bd9742cb79b215cf5f7f71ea71a51a2a95ab573412d54c2905be072d8fcab7c'
RUNC_PINS = {
    'amd64': ('84da88622bbfa6dcccf52262ef52e81847ff5831190be71fdc7db1358bd199a4',
              'a4ee904f26402b970bbb31eec3774137aa62ef4cf136044ae845a2cbeeb334ad'),
    'arm64': ('604f08e0fabd63a58853210cee48f1edd16aa79bbef15a1a7d8f07f9f4fe2f72',
              'ec79c8a5d7c990be892e2e956d0bc11fe2d8c14c65ff3eb88c03e8df3ad32a62'),
}
ISSUER = 'https://token.actions.githubusercontent.com'
SIGNER = 'https://github.com/docker/github-builder/.github/workflows/bake.yml@cbc9d42f8c89a55623392aadd03600965b80e963'
COSIGN = 'v3.1.6'
# The release KMS key is also pinned in the verified upstream cosign-installer
# action at 881c63bd87e38389154debd8331404ce7ca8a3ab. Do not bootstrap with its
# affected v3.1.5 verifier; use OpenSSL with the independently pinned key.
KEY_SHA = 'f4cea466e5e887a45da5031757fa1d32655d83420639dc1758749b744179f126'
PINS = {
    'amd64': {
        'tar.gz': '4c4f173e211d644cc02b04f6af5701d570888edcc28509e2b2835fa1cff49b67',
        'provenance.json': 'c30f1bf7d1ee1b73ca4097800d89645f3767a1801be9de72b7e6a54e6fba7b01',
        'sbom.json': '0bae043fbf37a53b0e9ccc30bde14f44c22b7afc838632dd770577ad65bd4afe',
        'sigstore.json': '0182fc6735af0767ea91dbddf59b570854b59dd21e41308aada8658e2d1d0fa6',
        'cosign': '318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6',
        'cosign-kms': '08a51657fa371fa91b518c13ba3491402762b31f97e00dd1b4054a8222630faf',
        'cosign-keyless': '018f5d1e338d5f360a805fa55d8a18a90243ea8f766f01d21ba0d154c99f7fc6',
    },
    'arm64': {
        'tar.gz': '57def7822b3159b49843bcce41adde80f5622d0f28352acd5779a082b6ab9eb1',
        'provenance.json': 'e260236b746d0caacdf64dd68e5522e0087261011c5826cb6b6824f84f273046',
        'sbom.json': '344b517dc2b336c977500d84f5f0fd3a878aca36326ab795f0628dd6036a57df',
        'sigstore.json': '0aab25d784fdd0c6841f5e6b5abd82a3fe8d331536b460d3d4224e6fa068dfa0',
        'cosign': 'bbb2ebc765f483cf9fac42da8763dddc2b55b350ee12ea0c44a520a6d6d52334',
        'cosign-kms': '5f635740aa77add2eb55d955483133ae07fa18a71bf98475e95759e5b4f03b75',
        'cosign-keyless': '9d9a2d28b11413b894d9accd111f1f0707487e039f0360222b399f98fca1bf7c',
    },
}
REQUIRED = {'buildctl', 'buildkitd', 'buildkit-runc', 'buildkit-cni-bridge',
            'buildkit-cni-loopback', 'buildkit-cni-host-local', 'buildkit-cni-firewall'}
OPTIONAL = {'buildkit-qemu-' + a for a in ('aarch64', 'arm', 'i386', 'ppc64le', 'riscv64', 's390x', 'x86_64')}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def digest(path):
    with path.open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def unique(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, 'duplicate JSON key')
        result[key] = value
    return result


def decode(data):
    return json.loads(data, object_pairs_hook=unique)


def checked(path, expected, limit):
    require(path.is_file() and not path.is_symlink() and 0 < path.stat().st_size <= limit,
            'missing or oversized input')
    require(digest(path) == expected, 'input digest mismatch')


def command(args, stage, env=None, negative=False, timeout=180):
    # Never echo third-party diagnostic text or inherited runner secrets.
    result = subprocess.run(args, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
    if negative:
        require(result.returncode != 0, stage + ' accepted invalid input')
    elif result.returncode:
        # Categorize rather than disclose arbitrary subprocess output.
        message = (result.stdout + result.stderr).lower()
        categories = ((b'certificate identity', 'certificate identity'), (b'certificate issuer', 'certificate issuer'),
                      (b'workflow', 'workflow identity'), (b'tuf', 'trusted root'), (b'rekor', 'transparency'),
                      (b'certificate', 'certificate'), (b'signature', 'signature'), (b'subject', 'subject'),
                      (b'could not resolve', 'DNS'), (b'404', 'not found'), (b'429', 'rate limit'))
        category = next((label for marker, label in categories if marker in message), 'unclassified')
        raise ValueError(f'{stage} failed ({category})')
    return result.stdout


def fetch(url, path, expected, limit, env):
    command(['curl', '--disable', '--fail', '--silent', '--show-error', '--location',
             '--proto', '=https', '--proto-redir', '=https', '--max-redirs', '4',
             '--connect-timeout', '20', '--max-time', '180', '--max-filesize', str(limit),
             '--output', str(path), url], 'official asset download ' + path.name, env, timeout=190)
    checked(path, expected, limit)


def elf(header, arch):
    require(len(header) >= 64 and header[:6] == b'\x7fELF\x02\x01'
            and struct.unpack_from('<H', header, 18)[0] == {'amd64': 62, 'arm64': 183}[arch],
            'wrong native ELF architecture')


def kms_verify(binary, bundle, key, work, env=None):
    # Standard Sigstore message signature, not DSSE or an arbitrary payload.
    document = decode(bundle.read_bytes())
    require(document['mediaType'] in ('application/vnd.dev.sigstore.bundle.v0.3+json',
                                     'application/vnd.dev.sigstore.bundle+json;version=0.3'),
            'unexpected KMS bundle format')
    require('dsseEnvelope' not in document and 'messageSignature' in document, 'not a blob signature')
    signed = document['messageSignature']
    claimed = signed['messageDigest']
    require(claimed['algorithm'] == 'SHA2_256' and
            base64.b64decode(claimed['digest'], validate=True).hex() == digest(binary),
            'KMS subject digest mismatch')
    signature = work / 'signature.der'
    signature.write_bytes(base64.b64decode(signed['signature'], validate=True))
    command(['openssl', 'dgst', '-sha256', '-verify', str(key), '-signature', str(signature), str(binary)],
            'independent KMS signature verification', env)


def provenance(bundle, separate, archive_name, archive_digest, evidence=None):
    envelope = decode(bundle.read_bytes())['dsseEnvelope']
    require(envelope['payloadType'] == 'application/vnd.in-toto+json' and len(envelope['signatures']) == 1,
            'unexpected provenance envelope')
    statement = decode(base64.b64decode(envelope['payload'], validate=True))
    require(statement == decode(separate.read_bytes()), 'published provenance differs from signed statement')
    require(statement['_type'] in ('https://in-toto.io/Statement/v1', 'https://in-toto.io/Statement/v0.1')
            and statement['predicateType'] == 'https://slsa.dev/provenance/v1', 'unexpected provenance type')
    require(statement['subject'] == [{'name': archive_name, 'digest': {'sha256': archive_digest}}],
            'unexpected provenance subject')
    build = statement['predicate']['buildDefinition']
    require(build['buildType'] == 'https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md',
            'unexpected build type')
    source = build['externalParameters']['configSource']
    # Preserve bounded public source fields from the authenticated statement.
    if evidence is not None:
        observed = {'configSource': source, 'resolvedDependencies': [
            x for x in build['resolvedDependencies'] if 'moby/buildkit' in x.get('uri', '')]}
        serialized = json.dumps(observed, sort_keys=True, indent=2) + '\n'
        require(len(serialized) <= 16384, 'oversize source evidence')
        evidence.write_text(serialized)
    uri = 'https://github.com/moby/buildkit.git#refs/tags/' + VERSION
    require(source['uri'] == uri and source['digest'] == {'sha1': TAG_OBJECT} and source['path'] == 'Dockerfile',
            'unexpected provenance source')
    require(any(x.get('uri') == uri and x.get('digest') == {'sha1': TAG_OBJECT}
                for x in build['resolvedDependencies']), 'source missing from resolved dependencies')


def sbom_inventory(document, archive_name, archive_digest):
    # The upstream release workflow renames the local-export SPDX attestation.
    require(document.get('_type') in ('https://in-toto.io/Statement/v1', 'https://in-toto.io/Statement/v0.1')
            and document.get('predicateType') == 'https://spdx.dev/Document', 'unexpected SBOM statement type')
    require(document.get('subject') == [{'name': archive_name, 'digest': {'sha256': archive_digest}}],
            'unexpected SBOM subject')
    sbom = document['predicate']
    require(sbom.get('spdxVersion', '').startswith('SPDX-2.') and isinstance(sbom.get('packages'), list)
            and sbom['packages'], 'missing SPDX package inventory')
    return len(sbom['packages'])


def valid_pgp_signature(status, key):
    lines = status.decode('ascii').splitlines()
    rejected = {'BADSIG', 'ERRSIG', 'EXPSIG', 'EXPKEYSIG', 'REVKEYSIG', 'KEYEXPIRED', 'SIGEXPIRED', 'KEYREVOKED'}
    require(not any(line.split()[1] in rejected for line in lines if line.startswith('[GNUPG:] ') and len(line.split()) >= 2),
            'unacceptable runtime signature status')
    records = [line.split() for line in lines if line.startswith('[GNUPG:] VALIDSIG ')]
    require(len(records) == 1 and len(records[0]) == 12 and records[0][-1] == key,
            'unexpected runtime signature identity')


def runtime_probe(arch, work, out, env):
    # The native release bundles an older OCI runtime. Qualify acquisition of
    # the supported upstream alternative independently; do not execute either.
    binary = work / 'runtime'
    signature = work / 'runtime.asc'
    keys = work / 'runc.keyring'
    ring = work / 'runc.gpg'
    home = work / 'gnupg'
    home.mkdir(mode=0o700)
    expected, signature_digest = RUNC_PINS[arch]
    url = f'https://github.com/opencontainers/runc/releases/download/{RUNC_VERSION}/runc.{arch}'
    fetch(url, binary, expected, 32 * 2**20, env)
    fetch(url + '.asc', signature, signature_digest, 4096, env)
    fetch(f'https://raw.githubusercontent.com/opencontainers/runc/{RUNC_COMMIT}/runc.keyring',
          keys, RUNC_KEYRING_SHA, 65536, env)
    gpg = ['gpg', '--no-options', '--batch', '--no-auto-key-retrieve', '--homedir', str(home)]
    command(gpg + ['--import', str(keys)], 'runtime key import', env)
    command(gpg + ['--output', str(ring), '--export', RUNC_KEY], 'runtime key export', env)
    require(ring.is_file() and ring.stat().st_size > 0, 'missing pinned runtime key')
    verify = ['gpgv', '--homedir', str(home), '--keyring', str(ring), '--status-fd', '1', str(signature)]
    status = command(verify + [str(binary)], 'runtime release signature', env)
    valid_pgp_signature(status, RUNC_KEY)
    with binary.open('rb') as stream:
        elf(stream.read(64), arch)
    bad = work / 'runtime-bad'
    data = bytearray(binary.read_bytes())
    data[-1] ^= 1
    bad.write_bytes(data)
    command(verify + [str(bad)], 'runtime negative signature control', env, negative=True)
    fetch(url, work / 'runtime-refetch', expected, 32 * 2**20, env)
    fetch(url + '.asc', work / 'runtime-refetch.asc', signature_digest, 4096, env)
    (out / 'runtime-acquisition.json').write_text(json.dumps({'version': RUNC_VERSION, 'commit': RUNC_COMMIT,
        'arch': arch, 'binary_sha256': expected, 'signature_sha256': signature_digest, 'key': RUNC_KEY,
        'keyring_sha256': RUNC_KEYRING_SHA, 'signature_controls': 'passed', 'refetch': True,
        'execution': 'not_run', 'admission': 'not_qualified'}, indent=2) + '\n')


def inventory(archive, arch):
    found = {}
    total = 0
    with tarfile.open(archive, 'r|gz') as tar:
        for item in tar:
            name = PurePosixPath(item.name)
            if item.isdir() and str(name) == 'bin':
                continue
            require(len(name.parts) == 2 and name.parts[0] == 'bin' and name.name in REQUIRED | OPTIONAL
                    and item.isfile() and item.mode & 0o111 and not item.mode & 0o7000
                    and name.name not in found and 64 <= item.size <= 256 * 2**20,
                    'unexpected archive member')
            total += item.size
            require(total <= 768 * 2**20, 'expanded archive too large')
            stream = tar.extractfile(item)
            header = stream.read(64)
            elf(header, arch)
            h = hashlib.sha256(header)
            while chunk := stream.read(2**20):
                h.update(chunk)
            found[name.name] = {'sha256': h.hexdigest(), 'size': item.size}
    require(REQUIRED <= found.keys(), 'incomplete BuildKit release')
    return found


# Inspect only the proposed native executor set. None of these inputs may
# execute in this experiment, even if the Go advisory scan is clean.
EXECUTOR_MEMBERS = {'buildctl', 'buildkitd'}


def stage_executor(archive, members, runtime, work, arch):
    selected = work / 'executor'
    selected.mkdir(mode=0o700)
    with tarfile.open(archive, 'r:gz') as package:
        for name in sorted(EXECUTOR_MEMBERS):
            member = package.getmember('bin/' + name)
            require(member.isfile() and member.size == members[name]['size'], 'executor member mismatch')
            target = selected / name
            with target.open('xb') as output:
                shutil.copyfileobj(package.extractfile(member), output)
            checked(target, members[name]['sha256'], 256 * 2**20)
    shutil.copyfile(runtime, selected / 'runc')
    checked(selected / 'runc', RUNC_PINS[arch][0], 32 * 2**20)
    require({p.name for p in selected.iterdir()} == EXECUTOR_MEMBERS | {'runc'}, 'unexpected executor set')
    for binary in selected.iterdir():
        binary.chmod(0o400)
    return selected


# Positive exclusion of the legacy OpenPGP implementation in the exact
# signed vendor-mode build. The published advisory snapshot and original
# module-only observation are bound separately; this is not a module waiver.
OPENPGP_SOURCE = {'commit': '44bd8481ac316b532d5514834d7796cfcd1f4ec6',
                  'tag': '17bd46fa9e1d34503234c13c66c5e1aa0aa3c5eb',
                  'recipe': '3af2da11a81f81401da1ccb3483f892c7fb6da8a',
                  'modules': 'b6e918aaf54a536a390af4f0b611fd7a07a863cd',
                  'advisory': 'e2e83a0a07bd73f17fea1dd445edd64e57a6aa03'}
OPENPGP_DB = '2a891a181d0cb0ea969c1c53e0f463eff366aafff51e0fad5972f3f2abab6b53'
OPENPGP_OBSERVATION = '661ccab7954f718b30cc50c173fd09e9fd1ce309bf7d266f1fca5a36ae31bff6'
OPENPGP_BINARIES = {
    'amd64': {'buildctl':'cec14d8e690e209fe6f3c7187b1e9e0a6baef67b77883a75815a44ea0c55c165',
              'buildkitd':'797425a1756096baf3b443b7f20d955a81c32baa9dec6d044f1dd6ff41147732',
              'scanner':'be197c48a1d73160743d8ab475a89b70f8c46cc89ace82f59b4577adc47a0bf0',
              'archive':'4c4f173e211d644cc02b04f6af5701d570888edcc28509e2b2835fa1cff49b67',
              'provenance':'c30f1bf7d1ee1b73ca4097800d89645f3767a1801be9de72b7e6a54e6fba7b01'},
    'arm64': {'buildctl':'85baee0a6b7cb49815a565ff3eab5278c91506c395a44864112a9e8dde84e0c9',
              'buildkitd':'06f6723f3bdb52888d35d50cff9bc5ca1a7306d25accad7d86d789efce2ae541',
              'scanner':'f707c5e92db91fd3714601fde4006ad753e4a8c332cfcf0abcdb83a3d9bd682f',
              'archive':'57def7822b3159b49843bcce41adde80f5622d0f28352acd5779a082b6ab9eb1',
              'provenance':'e260236b746d0caacdf64dd68e5522e0087261011c5826cb6b6824f84f273046'}}


def reviewed_executor_findings(report, receipt, now):
    """Apply reviewed scope only after the caller authenticates actual inputs.

    Historical scan receipt stores no raw individual OSV record, so require
    the entire exact published database snapshot, not an inferred per-record
    equivalence. Future changed snapshots remain unresolved until reconciled.
    Raw findings remain intact, and no executor or application is admitted.
    """
    arch=report['architecture']; db=report['go_db']
    if (arch not in OPENPGP_BINARIES or receipt['arch']!=arch or receipt['version']!='v0.35.2' or
            receipt['commit']!=OPENPGP_SOURCE['commit'] or receipt['tag_object']!=OPENPGP_SOURCE['tag'] or
            receipt['assets']!=PINS[arch] or receipt['signature_controls']!='passed' or
            receipt['archive_refetch'] is not True or report.get('failures') or
            report['scanner']!='v1.10.0' or db['source']!='https://vuln.go.dev/vulndb.zip' or
            db['modified']!='2026-12-16T21:59:06Z' or
            not security_policy.age_at_most(db['retrieved'],now,7)):
        return []
    result=[]
    proof=security_policy.fingerprint(OPENPGP_SOURCE)
    for name in sorted(EXECUTOR_MEMBERS):
        entry=report['binaries'].get(name)
        if not entry or entry['replacements'] or entry['go_version']!='go1.27.5' or \
                ('golang.org/x/crypto','v0.58.0') not in {tuple(x) for x in entry['modules']}:
            continue
        actual_binary=entry['sha256']
        if receipt['members'][name]['sha256']!=actual_binary:continue
        observations=[x for x in entry['go_findings'] if x['osv']=='GO-2026-5932']
        if not observations:continue
        scope={'advisory':'GO-2026-5932','aliases':[], 'source':entry['package'], 'version':receipt['version'],
               'role':'executor','architecture':arch,'record_sha256':db['sha256'],
               'observation_sha256':security_policy.fingerprint(observations),
               'identity':{'binary_sha256':actual_binary,'archive_sha256':receipt['assets']['tar.gz'],
                           'provenance_sha256':receipt['assets']['provenance.json'],
                           'scanner_sha256':report['scanner_sha256'],'source_proof_sha256':proof}}
        expected=dict(scope,source='github.com/moby/buildkit/cmd/'+name,record_sha256=OPENPGP_DB,
                      observation_sha256=OPENPGP_OBSERVATION,
                      identity={**scope['identity'],'binary_sha256':OPENPGP_BINARIES[arch][name],
                                'scanner_sha256':OPENPGP_BINARIES[arch]['scanner'],
                                'archive_sha256':OPENPGP_BINARIES[arch]['archive'],
                                'provenance_sha256':OPENPGP_BINARIES[arch]['provenance']})
        decision={'scope':expected,'classification':'not-affected','reviewed_at':'2026-12-17T00:00:00Z',
                  'rationale':'The signed vendor-mode build source excludes the affected legacy golang.org/x/crypto/openpgp packages.',
                  'proof_sha256':proof,'impact':'none','residual':None}
        if security_policy.decision_current(decision,scope,scope['identity'],now,
                reviewed={security_policy.fingerprint(decision)}):
            result.append(decision)
    return result


def executor_module_scope(entry, db):
    """Bind every declared module and the Go standard library/toolchain."""
    require(not entry['replacements'], 'executor module replacement requires separate verification')
    scope = {'stdlib': entry['go_version'], 'toolchain': entry['go_version']}
    for module, version in entry['modules']:
        require(module not in scope, 'duplicate executor Go module identity')
        scope[module] = version
    return db['validate_module_scope'](scope)


def executor_advisory_evidence(entry, messages, db, root):
    """Retain full current source scope and original scanner observations.

    A missing finding is not an independent applicability disposition. The
    authoritative module projection also covers records the scanner did not
    emit. This is diagnostic evidence, never executor admission.
    """
    require(messages and 'config' in messages[0] and
            sum('config' in m for m in messages) == 1 and
            all(type(m) is dict and len(m) == 1 and
                set(m) <= {'config', 'progress', 'SBOM', 'sbom', 'osv', 'finding'} for m in messages),
            'unexpected scanner report message')
    scope = executor_module_scope(entry, db)
    records = db['relevant_records'](root, scope)
    emitted = sorted({m['osv']['id'] for m in messages if 'osv' in m})
    findings = [m['finding'] for m in messages if 'finding' in m]
    require(set(emitted) <= set(records), 'scanner advisory outside authenticated Go scope')
    for finding in findings:
        ident = finding['osv']
        require(ident in emitted and type(finding['trace']) is list and len(finding['trace']) == 1,
                'unbound binary advisory finding')
        frame = finding['trace'][0]
        module, version = frame['module'], frame['version']
        # OSV uses the semver representation of the Go toolchain version.
        expected = scope.get(module)
        require(expected is not None and (version == expected or
                (module in {'stdlib', 'toolchain'} and version == 'v' + expected.removeprefix('go'))) and
                any(row['package']['name'] == module for row in records[ident]['affected']),
                'binary advisory finding module identity mismatch')
    require(len(json.dumps(records)) <= 32 * 2**20, 'oversize executor advisory evidence')
    return {'go_module_scope': scope, 'go_relevant_sha256': db['record_projection'](scope, records),
            'go_findings': findings, 'go_advisories': emitted, 'go_advisory_records': records}


def inspect_executor(archive, members, sbom, work, out, env, arch, go, scanner, context):
    selected = stage_executor(archive, members, work / 'runtime', work, arch)
    db = runpy.run_path(str(Path(__file__).with_name('go-vulndb.py')))
    # The scanner is built using the existing authenticated Go module route.
    scanner_info = decode(command([str(go), 'version', '-m', '-json', str(scanner)], 'scanner identity', env))
    require(scanner_info['Path'] == 'golang.org/x/vuln/cmd/govulncheck' and
            scanner_info['Main']['Version'] == db['SCANNER'], 'unexpected Go scanner')
    env = {**env, 'PATH': str(go.parent) + ':' + env['PATH'], 'GOTOOLCHAIN': 'local',
           'GOPROXY': 'off', 'GOSUMDB': 'sum.golang.org'}
    db_root = work / 'go-db'
    db['fetch'](db_root)
    db_receipt = db['verify'](db_root)
    report = {**context, 'architecture': arch, 'go_db': db_receipt, 'scanner': db['SCANNER'],
              'acquisition_sha256': digest(out / 'receipt.json'),
              'runtime_acquisition_sha256': digest(out / 'runtime-acquisition.json'),
              'scanner_sha256': digest(scanner), 'execution': 'not_run', 'admission': 'not_qualified',
              'excluded_archive_members': sorted(set(members) - EXECUTOR_MEMBERS), 'binaries': {}}
    spdx = sbom['predicate']
    failures = []
    for binary in sorted(selected.iterdir()):
        name = binary.name
        expected = RUNC_PINS[arch][0] if name == 'runc' else members[name]['sha256']
        try:
            info = decode(command([str(go), 'version', '-m', '-json', str(binary)], 'binary Go metadata', env))
            settings = {row['Key']: row['Value'] for row in info.get('Settings', [])}
            require(settings.get('GOARCH') == arch and settings.get('GOOS') == 'linux', 'unexpected Go build target')
            declared = [info['Main'], *info.get('Deps', [])]
            require(all(x.get('Path') and x.get('Version') for x in declared),
                    'incomplete executor Go module identity')
            modules = sorted((x['Path'], x['Version']) for x in declared)
            # Keep replacement identities, not arbitrary build flags or paths.
            replacements = [{'module': x['Path'], 'version': x['Version'],
                             'replacement': x['Replace']} for x in declared if x.get('Replace')]
            require(not any(not x['replacement'].get('Version') for x in replacements), 'unversioned module replacement')
            headers = command(['readelf', '-W', '-l', '-d', '-S', str(binary)], 'ELF inspection', env).decode('utf-8')
            elf_summary = [line.strip() for line in headers.splitlines() if any(token in line for token in
                           ('INTERP', 'Requesting program interpreter', 'NEEDED', 'RPATH', 'RUNPATH', '.dep-v0'))]
            entry = {'sha256': expected, 'go_version': info['GoVersion'], 'package': info['Path'],
                     'modules': modules, 'replacements': replacements, 'elf_dependencies': elf_summary}
            if name in EXECUTOR_MEMBERS:
                files = [f for f in spdx['files'] if f['fileName'] == name]
                require(len(files) == 1 and {'algorithm': 'SHA256', 'checksumValue': expected} in files[0]['checksums'],
                        'executor SPDX file identity mismatch')
                reported = {(p['name'], p['versionInfo']) for p in spdx['packages']
                            if p.get('sourceInfo') == 'acquired package info from go module information: /' + name
                            and p.get('versionInfo')}
                entry['spdx_module_difference'] = {'binary_only': sorted(set(modules) - reported),
                                                   'spdx_only': sorted(reported - set(modules))}
            report['binaries'][name] = entry
            raw = command([str(scanner), '-json', '-mode=binary', '-db', (db_root / 'db').as_uri(), str(binary)],
                          'binary Go advisory scan', env, timeout=360)
            require(0 < len(raw) <= 64 * 2**20, 'empty or oversized Go advisory report')
            # govulncheck emits a stream of JSON values, not a JSON array.
            decoder = json.JSONDecoder(object_pairs_hook=unique)
            stream = raw.decode('utf-8')
            messages, offset = [], 0
            while offset < len(stream):
                while offset < len(stream) and stream[offset].isspace():
                    offset += 1
                if offset == len(stream):
                    break
                message, offset = decoder.raw_decode(stream, offset)
                messages.append(message)
            entry.update(executor_advisory_evidence(entry, messages, db, db_root))
            checked(binary, expected, 256 * 2**20)
        except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
            failures.append({'binary': name, 'error': type(exc).__name__})
        finally:
            (out / 'executor-inspection.json').write_text(json.dumps({**report, 'failures': failures}, indent=2) + '\n')
    require(db['verify'](db_root) == db_receipt and digest(scanner) == report['scanner_sha256'],
            'scanner or database changed')
    require(not failures, 'incomplete static executor inspection')
    report['failures']=failures
    report['reviewed_findings']=reviewed_executor_findings(report,decode((out/'receipt.json').read_bytes()),
                                                           dt.datetime.now(dt.timezone.utc))
    (out/'executor-inspection.json').write_text(json.dumps(report,indent=2)+'\n')


def inspection_context(revision, tree, run, attempt):
    require(all(re.fullmatch(r'[0-9a-f]{40}', value) for value in (revision, tree)) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}', value) for value in (run, attempt)),
            'invalid executor inspection context')
    return {'revision': revision, 'tree': tree, 'run_id': run, 'run_attempt': attempt}


def probe(arch, out, go=None, scanner=None, context=None):
    require(platform.machine() == {'amd64': 'x86_64', 'arm64': 'aarch64'}[arch], 'non-native runner')
    require((go is None and scanner is None and context is None) or
            (go is not None and scanner is not None and context is not None), 'missing executor inspection context')
    out.mkdir()
    pins = PINS[arch]
    with tempfile.TemporaryDirectory(prefix='buildkit-release-') as name:
        work = Path(name)
        home = work / 'home'
        home.mkdir(mode=0o700)
        env = {'PATH': '/usr/bin:/bin:/usr/local/bin', 'HOME': str(home), 'LC_ALL': 'C'}
        runtime_error = None
        try:
            runtime_probe(arch, work, out, env)
        except (ValueError, OSError, subprocess.SubprocessError) as exc:
            runtime_error = exc
            (out / 'runtime-failure.txt').write_text('Runtime acquisition failed; no admission\n')
        cosign = work / 'cosign'
        kms, keyless, key = (work / f for f in ('kms.json', 'keyless.json', 'release.pub'))
        prefix = f'https://github.com/sigstore/cosign/releases/download/{COSIGN}/cosign-linux-{arch}'
        fetch(prefix, cosign, pins['cosign'], 256 * 2**20, env)
        fetch(prefix + '-kms.sigstore.json', kms, pins['cosign-kms'], 2**20, env)
        fetch(prefix + '.sigstore.json', keyless, pins['cosign-keyless'], 2**20, env)
        fetch('https://raw.githubusercontent.com/sigstore/cosign/252f10a80ba871152a12e5ee324ad1e02c85d079/release/release-cosign.pub',
              key, KEY_SHA, 4096, env)
        kms_verify(cosign, kms, key, work, env)
        (out / 'verifier-key-signature.txt').write_text('Independent release KMS signature verified\n')
        with cosign.open('rb') as stream:
            elf(stream.read(64), arch)
        # Only after the independent cryptographic verification can the fixed
        # verifier execute. Additionally check its official keyless bundle.
        cosign.chmod(0o500)
        command([str(cosign), 'verify-blob', '--certificate-identity=keyless@projectsigstore.iam.gserviceaccount.com',
                 '--certificate-oidc-issuer=https://accounts.google.com', '--bundle', str(keyless), str(cosign)],
                'verifier keyless signature', env)
        command([str(cosign), 'verify-blob', '--key', str(key), '--bundle', str(kms), str(cosign)],
                'verifier KMS bundle', env)
        (out / 'verifier-bundles.txt').write_text('Release KMS and keyless bundles verified\n')
        basename = f'buildkit-{VERSION}.linux-{arch}'
        prefix = f'https://github.com/moby/buildkit/releases/download/{VERSION}/{basename}.'
        assets = {}
        for ext in ('tar.gz', 'sigstore.json', 'provenance.json', 'sbom.json'):
            assets[ext] = work / (basename + '.' + ext)
            fetch(prefix + ext, assets[ext], pins[ext], 256 * 2**20 if ext == 'tar.gz' else 4 * 2**20, env)
        archive = assets['tar.gz']
        bundle = assets['sigstore.json']
        base = [str(cosign), 'verify-blob-attestation', '--type', 'slsaprovenance1']
        policies = {'certificate-identity': SIGNER, 'certificate-oidc-issuer': ISSUER,
                    'certificate-github-workflow-repository': 'moby/buildkit',
                    'certificate-github-workflow-ref': 'refs/tags/' + VERSION,
                    'certificate-github-workflow-sha': COMMIT}
        def verify(policies, bundle=bundle, negative=False, subject=archive):
            command(base + [f'--{k}={v}' for k, v in policies.items()] + ['--bundle', str(bundle), str(subject)],
                    'BuildKit attestation' + (' negative control' if negative else ''), env, negative)
        verify(policies)
        (out / 'buildkit-attestation.txt').write_text('Pinned publisher, issuer, source workflow and subject verified\n')
        for field in ('certificate-identity', 'certificate-oidc-issuer', 'certificate-github-workflow-repository',
                      'certificate-github-workflow-ref', 'certificate-github-workflow-sha'):
            verify({**policies, field: 'https://example.invalid' if field.endswith(('identity', 'issuer')) else 'wrong'}, negative=True)
        mutated = decode(bundle.read_bytes())
        signature = mutated['dsseEnvelope']['signatures'][0]
        raw = bytearray(base64.b64decode(signature['sig'], validate=True))
        raw[-1] ^= 1
        signature['sig'] = base64.b64encode(raw).decode('ascii')
        bad = work / 'bad.json'
        bad.write_text(json.dumps(mutated))
        verify(policies, bad, negative=True)
        verify(policies, negative=True, subject=cosign)
        verify(policies)
        # Inspect authenticated archive bytes without execution even if the
        # stricter provenance schema check rejects admission.
        provenance_error = None
        try:
            provenance(bundle, assets['provenance.json'], archive.name, pins['tar.gz'], out / 'source-observed.json')
        except ValueError as exc:
            provenance_error = exc
        members = inventory(archive, arch)
        (out / 'members.json').write_text(json.dumps(members, indent=2) + '\n')
        # Retain exact, size-bounded official public release metadata, not
        # local runner inputs; its pinned digest is not a separate signature.
        sbom_bytes = assets['sbom.json'].read_bytes()
        (out / 'release-sbom.json').write_bytes(sbom_bytes)
        sbom_packages = sbom_inventory(decode(sbom_bytes), archive.name, pins['tar.gz'])
        for ext in assets:
            fetch(prefix + ext, work / ('refetch.' + ext), pins[ext],
                  256 * 2**20 if ext == 'tar.gz' else 4 * 2**20, env)
        (out / 'archive-refetch.txt').write_text('All pinned release assets re-fetched and matched\n')
        if provenance_error is not None:
            raise provenance_error
        (out / 'provenance.txt').write_text('Signed provenance and source commit verified\n')
        # No executable is exported, installed or invoked here. The SBOM
        # completeness and advisory reconciliation, then execution, are
        # separate mandatory qualification steps.
        (out / 'receipt.json').write_text(json.dumps({'version': VERSION, 'commit': COMMIT, 'arch': arch,
            'assets': pins, 'key_sha256': KEY_SHA, 'verifier': COSIGN, 'signature_controls': 'passed',
            'archive_refetch': True, 'members': members, 'sbom_packages': sbom_packages, 'tag_object': TAG_OBJECT,
            'execution': 'not_run', 'admission': 'not_qualified'}, indent=2) + '\n')
        if runtime_error is not None:
            raise runtime_error
        if go is not None:
            inspect_executor(archive, members, decode(sbom_bytes), work, out, env, arch, go, scanner, context)


class Tests(unittest.TestCase):
    def test_exact_inspection_context(self):
        expected = inspection_context('a'*40, 'b'*40, '123', '1')
        self.assertEqual(expected, {'revision': 'a'*40, 'tree': 'b'*40, 'run_id': '123', 'run_attempt': '1'})
        for args in (('main', 'b'*40, '123', '1'), ('a'*40, 'x'*40, '123', '1'),
                     ('a'*40, 'b'*40, '0', '1'), ('a'*40, 'b'*40, '123', '01')):
            with self.assertRaises(ValueError):
                inspection_context(*args)

    def test_complete_executor_advisory_projection(self):
        from copy import deepcopy
        db = runpy.run_path(str(Path(__file__).with_name('go-vulndb.py')))
        module = 'example.invalid/fixture'
        entry = {'go_version': 'go1.27.5', 'modules': [(module, 'v1.0.0')], 'replacements': []}
        ids = ('GO-2000-0001', 'GO-2000-0002', 'GO-2000-0003')
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            (root/'db/ID').mkdir(parents=True)
            (root/'db/index').mkdir()
            rows = {ident: {'id': ident, 'aliases': [], 'modified': '2020-01-01T00:00:00Z',
                           'affected': [{'package': {'ecosystem': 'Go', 'name': path}}]}
                    for ident, path in zip(ids, (module, 'stdlib', module), strict=True)}
            for ident, row in rows.items():
                (root/'db/ID'/f'{ident}.json').write_text(json.dumps(row))
            (root/'db/index/modules.json').write_text(json.dumps([
                {'path': module, 'vulns': [{'id': ids[0]}, {'id': ids[2]}]},
                {'path': 'stdlib', 'vulns': [{'id': ids[1]}]}]))
            messages = [{'config': {}}, {'osv': rows[ids[0]]}, {'osv': rows[ids[1]]},
                        {'finding': {'osv': ids[0], 'trace': [{'module': module, 'version': 'v1.0.0'}]}},
                        {'finding': {'osv': ids[1], 'trace': [{'module': 'stdlib', 'version': 'v1.27.5'}]}}]
            evidence = executor_advisory_evidence(entry, messages, db, root)
            self.assertEqual(evidence['go_advisory_records'], rows)
            self.assertEqual(evidence['go_advisories'], list(ids[:2]))
            self.assertEqual(evidence['go_findings'], [m['finding'] for m in messages if 'finding' in m])
            self.assertEqual(evidence['go_relevant_sha256'], db['relevant_projection'](root, evidence['go_module_scope']))
            # Even an advisory with no reported finding or emitted OSV record
            # changes the qualified projection when its raw content changes.
            changed = deepcopy(rows[ids[2]]); changed['summary'] = 'Synthetic changed advisory'
            (root/'db/ID'/f'{ids[2]}.json').write_text(json.dumps(changed))
            self.assertNotEqual(executor_advisory_evidence(entry, messages, db, root)['go_relevant_sha256'],
                                evidence['go_relevant_sha256'])
            self.assertEqual(executor_advisory_evidence(entry, messages[:1], db, root)['go_advisory_records'][ids[2]], changed)
            for bad in (messages[1:], messages+[{'config': {}}],
                        messages+[{'osv': {'id': 'GO-2000-0009'}}],
                        messages+[{'finding': {'osv': ids[2], 'trace': [{'module': module, 'version': 'v1.0.0'}]}}]):
                with self.assertRaises(ValueError):
                    executor_advisory_evidence(entry, bad, db, root)
            for field, value in (('module', 'example.invalid/other'), ('version', 'v1.0.1')):
                bad = deepcopy(messages); bad[3]['finding']['trace'][0][field] = value
                with self.assertRaises(ValueError):
                    executor_advisory_evidence(entry, bad, db, root)
            bad = deepcopy(messages); bad[3]['finding']['trace'][0].update(module='stdlib', version='v1.27.5')
            with self.assertRaises(ValueError):
                executor_advisory_evidence(entry, bad, db, root)
            for bad in (dict(entry, replacements=[{'module': module}]),
                        dict(entry, modules=entry['modules']*2),
                        dict(entry, modules=[(module, '')])):
                with self.assertRaises(ValueError): executor_module_scope(bad, db)
            (root/'db/ID'/f'{ids[2]}.json').unlink()
            with self.assertRaises(FileNotFoundError):
                executor_advisory_evidence(entry, messages, db, root)

    def test_reviewed_openpgp_exact_scope(self):
        from copy import deepcopy
        now=dt.datetime(2026,12,17,12,tzinfo=dt.timezone.utc)
        finding={'osv':'GO-2026-5932','fixed_version':'v0.58.1-0.20261009181718-2f1f834330b2',
                 'trace':[{'module':'golang.org/x/crypto','version':'v0.58.0'}]}
        for arch in PINS:
            receipt={'arch':arch,'version':'v0.35.2','commit':COMMIT,'tag_object':TAG_OBJECT,
                     'assets':PINS[arch].copy(),'signature_controls':'passed','archive_refetch':True,
                     'members':{n:{'sha256':OPENPGP_BINARIES[arch][n]} for n in EXECUTOR_MEMBERS}}
            report={'architecture':arch,'go_db':{'source':'https://vuln.go.dev/vulndb.zip','sha256':OPENPGP_DB,
                     'modified':'2026-12-16T21:59:06Z','retrieved':'2026-12-17T01:00:00Z'},
                     'scanner':'v1.10.0','scanner_sha256':OPENPGP_BINARIES[arch]['scanner'],'failures':[],
                     'binaries':{n:{'sha256':OPENPGP_BINARIES[arch][n],'package':'github.com/moby/buildkit/cmd/'+n,
                       'go_version':'go1.27.5','modules':[['golang.org/x/crypto','v0.58.0']], 'replacements':[],
                       'go_findings':[deepcopy(finding),{'osv':'GO-2026-6253','trace':[]}]} for n in EXECUTOR_MEMBERS}}
            raw=deepcopy(report);self.assertEqual(len(reviewed_executor_findings(report,receipt,now)),2);self.assertEqual(raw,report)
            for k,v in (('scanner_sha256','a'*64),('architecture','wrong')):
                other=deepcopy(report);other[k]=v;self.assertEqual(reviewed_executor_findings(other,receipt,now),[])
            other=deepcopy(report);other['go_db']['sha256']='a'*64;self.assertEqual(reviewed_executor_findings(other,receipt,now),[])
            other=deepcopy(report);other['go_db']['retrieved']='2026-12-18T00:00:00Z';self.assertEqual(reviewed_executor_findings(other,receipt,now),[])
            other=deepcopy(report);other['binaries']['buildkitd']['go_findings'][0]['trace'][0]['package']='golang.org/x/crypto/openpgp'
            self.assertEqual(len(reviewed_executor_findings(other,receipt,now)),1)
            other=deepcopy(receipt);other['signature_controls']='failed';self.assertEqual(reviewed_executor_findings(report,other,now),[])
            other=deepcopy(receipt);other['assets']['tar.gz']='a'*64;self.assertEqual(reviewed_executor_findings(report,other,now),[])
            other=deepcopy(report);other['binaries']['buildctl']['sha256']='a'*64;self.assertEqual(len(reviewed_executor_findings(other,receipt,now)),1)
            future=now+dt.timedelta(days=91);other=deepcopy(report);other['go_db']['retrieved']=future.isoformat().replace('+00:00','Z')
            self.assertEqual(reviewed_executor_findings(other,receipt,future),[])

    def test_digest_and_duplicate_json(self):
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / 'data'
            path.write_bytes(b'example')
            checked(path, digest(path), 7)
            for expected, limit in [('0' * 64, 7), (digest(path), 6)]:
                with self.assertRaises(ValueError):
                    checked(path, expected, limit)
            with self.assertRaises(ValueError):
                decode(b'{"a":1,"a":2}')

    def test_independent_kms(self):
        with tempfile.TemporaryDirectory() as name:
            work = Path(name)
            key, private, data, sig, bundle = (work / s for s in ('key', 'private', 'data', 'sig', 'bundle'))
            command(['openssl', 'genpkey', '-algorithm', 'EC', '-pkeyopt', 'ec_paramgen_curve:P-256', '-out', str(private)], 'synthetic key')
            command(['openssl', 'pkey', '-in', str(private), '-pubout', '-out', str(key)], 'synthetic public key')
            data.write_bytes(b'example')
            command(['openssl', 'dgst', '-sha256', '-sign', str(private), '-out', str(sig), str(data)], 'synthetic signature')
            statement = {'mediaType': 'application/vnd.dev.sigstore.bundle.v0.3+json', 'messageSignature': {
                'messageDigest': {'algorithm': 'SHA2_256', 'digest': base64.b64encode(bytes.fromhex(digest(data))).decode()},
                'signature': base64.b64encode(sig.read_bytes()).decode()}}
            bundle.write_text(json.dumps(statement))
            kms_verify(data, bundle, key, work)
            data.write_bytes(b'altered')
            with self.assertRaisesRegex(ValueError, 'subject digest mismatch'):
                kms_verify(data, bundle, key, work)
            statement['messageSignature']['messageDigest']['digest'] = base64.b64encode(bytes.fromhex(digest(data))).decode()
            bundle.write_text(json.dumps(statement))
            with self.assertRaisesRegex(ValueError, 'signature verification failed'):
                kms_verify(data, bundle, key, work)

    def test_provenance(self):
        with tempfile.TemporaryDirectory() as name:
            work = Path(name)
            bundle, separate = work / 'bundle', work / 'provenance'
            uri = 'https://github.com/moby/buildkit.git#refs/tags/' + VERSION
            subject = 'buildkit-' + VERSION + '.linux-amd64.tar.gz'
            h = 'a' * 64
            source = {'uri': uri, 'digest': {'sha1': TAG_OBJECT}}
            doc = {'_type': 'https://in-toto.io/Statement/v1', 'predicateType': 'https://slsa.dev/provenance/v1',
                   'subject': [{'name': subject, 'digest': {'sha256': h}}],
                   'predicate': {'buildDefinition': {'buildType': 'https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md',
                   'externalParameters': {'configSource': {**source, 'path': 'Dockerfile'}}, 'resolvedDependencies': [source]}}}
            separate.write_text(json.dumps(doc))
            bundle.write_text(json.dumps({'dsseEnvelope': {'payloadType': 'application/vnd.in-toto+json',
                'signatures': [{'sig': 'synthetic'}], 'payload': base64.b64encode(separate.read_bytes()).decode()}}))
            provenance(bundle, separate, subject, h)
            with self.assertRaisesRegex(ValueError, 'subject'):
                provenance(bundle, separate, subject, 'b' * 64)
            # Evidence may be captured for a mismatch, never admitted.
            doc['predicate']['buildDefinition']['externalParameters']['configSource']['path'] = 'other'
            separate.write_text(json.dumps(doc))
            bundle.write_text(json.dumps({'dsseEnvelope': {'payloadType': 'application/vnd.in-toto+json',
                'signatures': [{'sig': 'synthetic'}], 'payload': base64.b64encode(separate.read_bytes()).decode()}}))
            with self.assertRaisesRegex(ValueError, 'unexpected provenance source'):
                provenance(bundle, separate, subject, h, work / 'observed.json')
            self.assertEqual(decode((work / 'observed.json').read_bytes())['configSource']['path'], 'other')
            separate.write_text('{}')
            with self.assertRaisesRegex(ValueError, 'differs'):
                provenance(bundle, separate, subject, h)

    def test_sbom_subject_and_runtime_signature(self):
        subject = 'release.tar.gz'
        h = 'a' * 64
        document = {'_type': 'https://in-toto.io/Statement/v1', 'predicateType': 'https://spdx.dev/Document',
                    'subject': [{'name': subject, 'digest': {'sha256': h}}],
                    'predicate': {'spdxVersion': 'SPDX-2.3', 'packages': [{'name': 'synthetic'}]}}
        self.assertEqual(sbom_inventory(document, subject, h), 1)
        with self.assertRaisesRegex(ValueError, 'SBOM subject'):
            sbom_inventory(document, subject, 'b' * 64)
        status = ('[GNUPG:] VALIDSIG ' + RUNC_KEY + ' 2026-01-01 1 0 4 0 1 10 00 ' + RUNC_KEY).encode()
        valid_pgp_signature(status, RUNC_KEY)
        with self.assertRaisesRegex(ValueError, 'unacceptable runtime signature status'):
            valid_pgp_signature(status + b'\n[GNUPG:] EXPKEYSIG synthetic', RUNC_KEY)
        for bad in (b'', status.replace(RUNC_KEY.encode(), b'A' * 40), status + b'\n' + status):
            with self.assertRaisesRegex(ValueError, 'runtime signature identity'):
                valid_pgp_signature(bad, RUNC_KEY)

    def test_archive_members_and_arch(self):
        import io
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / 'archive'
            header = bytearray(64)
            header[:6] = b'\x7fELF\x02\x01'
            struct.pack_into('<H', header, 18, 62)
            def write(names):
                with tarfile.open(path, 'w:gz') as tar:
                    for n in names:
                        item = tarfile.TarInfo(n)
                        item.size, item.mode = len(header), 0o755
                        tar.addfile(item, io.BytesIO(header))
            names = ['bin/' + n for n in REQUIRED]
            write(names)
            self.assertEqual(set(inventory(path, 'amd64')), REQUIRED)
            from unittest.mock import patch
            runtime = Path(name) / 'runtime'
            runtime.write_bytes(header)
            with patch.dict(RUNC_PINS, {'amd64': (digest(runtime), 'unused')}):
                selected = stage_executor(path, inventory(path, 'amd64'), runtime, Path(name), 'amd64')
                self.assertEqual({p.name for p in selected.iterdir()}, EXECUTOR_MEMBERS | {'runc'})
                self.assertTrue(all(not p.stat().st_mode & 0o111 for p in selected.iterdir()))
            with self.assertRaisesRegex(ValueError, 'architecture'):
                inventory(path, 'arm64')
            for bad in (names[:-1], names + ['../bad'], names + names[:1], names + ['bin/unexpected']):
                write(bad)
                with self.assertRaises(ValueError):
                    inventory(path, 'amd64')


if __name__ == '__main__':
    if sys.argv[1:] == ['--self-test']:
        unittest.main(argv=[sys.argv[0]])
    else:
        try:
            require(len(sys.argv) in (3, 9) and sys.argv[1] in PINS,
                    'usage: buildkit-release-probe.py ARCH EVIDENCE [GO SCANNER REVISION TREE RUN ATTEMPT]')
            if len(sys.argv) == 9:
                probe(sys.argv[1], Path(sys.argv[2]), *[Path(x).resolve(strict=True) for x in sys.argv[3:5]],
                      context=inspection_context(*sys.argv[5:]))
            else:
                probe(sys.argv[1], Path(sys.argv[2]))
        except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError, tarfile.TarError) as exc:
            print('Release acquisition failed:', str(exc) if type(exc) is ValueError and not isinstance(exc, json.JSONDecodeError) else type(exc).__name__, file=sys.stderr)
            sys.exit(1)
