#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Resolve candidate official Debian build inputs; never admit a binary."""
import argparse
import datetime as dt
import email.utils
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile

ARCHES = ('amd64', 'arm64')
IMAGES = ('docker.io/library/debian:trixie-slim', 'docker.io/library/golang:1.27.5-trixie')
SUITES = {'trixie': 'debian', 'trixie-updates': 'debian', 'trixie-security': 'debian-security'}
SNAPSHOT = 'https://snapshot.debian.org/archive/'
TIMESTAMP_API = 'https://snapshot.debian.org/mr/timestamp/'
STAMP = '%Y%m%dT%H%M%SZ'
DIGEST = re.compile(r'sha256:[0-9a-f]{64}\Z')
TRANSPORT_CA = Path('/etc/ssl/certs/ca-certificates.crt')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def stamp(value):
    require(re.fullmatch(r'[0-9]{8}T[0-9]{6}Z', value), 'invalid snapshot timestamp')
    return dt.datetime.strptime(value, STAMP).replace(tzinfo=dt.timezone.utc)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def run(*args, timeout=120):
    return subprocess.check_output(args, timeout=timeout)


def fetch(url, dest, limit, *, ca=None):
    # Only official, fixed HTTPS URLs. Bound individual transfers and redirects;
    # no fallback to another mirror, protocol or trust root. A failed transfer is
    # repeated from the start; the caller checks the content.
    require(url.startswith(SNAPSHOT) or url in {timestamp_url(a) for a in SUITES.values()},
            'unexpected snapshot origin')
    args = ['curl', '--disable', '--fail', '--silent', '--show-error', '--location',
            '--proto', '=https', '--proto-redir', '=https', '--max-redirs', '4',
            '--connect-timeout', '15', '--max-time', '60', '--max-filesize', str(limit),
            '--retry', '2', '--retry-delay', '5', '--retry-all-errors']
    if ca is not None:
        args += ['--cacert', str(ca)]
    subprocess.run([*args, '--output', str(dest), url], check=True, timeout=200)
    require(0 < dest.stat().st_size <= limit, 'snapshot response size outside limit')
    return dest.read_bytes()


def timestamp_url(archive):
    require(archive in SUITES.values(), 'unexpected archive')
    return TIMESTAMP_API + '?archive=' + archive


def resolve_import(payload, archive, cutoff):
    # The timestamp API lists actual imports. A requested date in an archive
    # URL is not itself an import identifier and can silently resolve earlier.
    listing = json.loads(payload)
    require(isinstance(listing, dict) and isinstance(listing.get('result'), dict),
            'invalid timestamp API response')
    result = listing['result']
    require(set(result) == {archive} and isinstance(result[archive], list),
            'unexpected timestamp archive')
    candidates = set()
    for value in result[archive]:
        require(isinstance(value, str), 'invalid timestamp entry')
        candidates.add(stamp(value))
    eligible = [x for x in candidates if x <= cutoff]
    require(eligible, 'no listed snapshot import before cutoff')
    selected = max(eligible)
    require(cutoff - selected <= dt.timedelta(days=2), 'snapshot import too old for refresh')
    return selected.strftime(STAMP)


def platform_digests(index):
    require(index.get('schemaVersion') == 2 and index.get('mediaType') in
            ('application/vnd.oci.image.index.v1+json', 'application/vnd.docker.distribution.manifest.list.v2+json'),
            'official image is not a multi-platform index')
    require(isinstance(index.get('manifests'), list), 'missing platform descriptors')
    result = {}
    for arch in ARCHES:
        selected = [m for m in index['manifests'] if m.get('platform', {}).get('os') == 'linux'
                    and m['platform'].get('architecture') == arch
                    and m['platform'].get('variant', '') in (('', 'v8') if arch == 'arm64' else ('',))]
        require(len(selected) == 1, 'missing or ambiguous native platform: ' + arch)
        digest = selected[0].get('digest', '')
        require(DIGEST.fullmatch(digest), 'invalid platform digest')
        result[arch] = digest
    return result


def image(ref):
    # Resolve the official tag once. All subsequent requests use immutable
    # descriptors; Docker's registry transport verifies the pulled digest.
    digest = run('docker', 'buildx', 'imagetools', 'inspect', '--format', '{{.Manifest.Digest}}', ref).decode().strip()
    require(DIGEST.fullmatch(digest), 'invalid image index digest')
    raw = run('docker', 'buildx', 'imagetools', 'inspect', '--raw', ref + '@' + digest)
    # The CLI may append one newline to the registry bytes. Never canonicalize
    # JSON or accept a digest computed from a rewritten manifest.
    require('sha256:' + sha(raw) == digest or
            (raw.endswith(b'\n') and 'sha256:' + sha(raw[:-1]) == digest), 'image index digest mismatch')
    return {'index': digest, 'platforms': platform_digests(json.loads(raw))}


def release_indexes(cleartext, suite, imported):
    text = cleartext.decode('utf-8', errors='strict')
    fields = {}
    hashes = {}
    section = None
    for line in text.splitlines():
        if line.startswith(' '):
            if section == 'SHA256':
                parts = line.split()
                require(len(parts) == 3 and re.fullmatch(r'[0-9a-f]{64}', parts[0]) and parts[1].isdigit(),
                        'malformed signed index digest')
                digest, size, name = parts
                require(name not in hashes, 'duplicate signed index path')
                hashes[name] = {'sha256': digest, 'bytes': int(size)}
        elif line:
            section, sep, value = line.partition(':')
            require(sep and section not in fields, 'malformed or duplicate signed Release field')
            fields[section] = value.strip()
    require(fields.get('Origin') == 'Debian' and fields.get('Codename') == suite,
            'signed Release origin or suite mismatch')
    signed_at = email.utils.parsedate_to_datetime(fields['Date'])
    require(signed_at.tzinfo and signed_at <= stamp(imported), 'signed Release newer than import')
    indexes = {}
    for path in [f'main/binary-{arch}/Packages' for arch in ARCHES] + ['main/source/Sources']:
        names = [path + suffix for suffix in ('.xz', '.gz', '') if path + suffix in hashes]
        require(names and hashes[names[0]]['bytes'] > 0, 'missing signed binary or source index')
        indexes[names[0]] = hashes[names[0]]
    return {'date': signed_at.isoformat(), 'indexes': indexes}


def verify_release(signed, keyring, home, suite, imported):
    clear = signed.with_suffix('.Release')
    run('gpgv', '--homedir', str(home), '--keyring', str(keyring), '--output', str(clear), str(signed), timeout=30)
    return release_indexes(clear.read_bytes(), suite, imported)



def resolve(cutoff, output):
    require(not output.exists(), 'output already exists')
    cutoff = stamp(cutoff)
    now = dt.datetime.now(dt.timezone.utc)
    require(dt.timedelta(0) <= now - cutoff <= dt.timedelta(days=3), 'refresh cutoff is not recent')
    version = run('curl', '--disable', '--version').decode().splitlines()[0].split()[1]
    match = re.match(r'([0-9]+)\.([0-9]+)\.', version)
    require(match and tuple(map(int, match.groups())) >= (8, 4), 'curl 8.4 or newer is required')
    with tempfile.TemporaryDirectory() as temp:
        work = Path(temp)
        imports = {}
        for archive in sorted(set(SUITES.values())):
            listing = fetch(timestamp_url(archive), work / archive, 4 * 1024 * 1024)
            imports[archive] = resolve_import(listing, archive, cutoff)
        images = {ref: image(ref) for ref in IMAGES}
        # Keyring provenance: the pinned native platform of the official
        # Debian base, not an arbitrary downloaded key or the runner's keys.
        base = IMAGES[0] + '@' + images[IMAGES[0]]['platforms']['amd64']
        run('docker', 'pull', '--platform', 'linux/amd64', base, timeout=180)
        version = run('docker', 'run', '--rm', '--network=none', '--platform', 'linux/amd64',
                      '--entrypoint', 'dpkg-query', base, '-W', '-f=${Version}', 'debian-archive-keyring').decode().strip()
        require(re.fullmatch(r'[0-9A-Za-z.+:~\-]+', version), 'invalid archive-keyring version')
        keyring = work / 'archive-keyring.gpg'
        keyring.write_bytes(run('docker', 'run', '--rm', '--network=none', '--platform', 'linux/amd64',
                                '--entrypoint', 'cat', base, '/usr/share/keyrings/debian-archive-keyring.gpg'))
        require(0 < keyring.stat().st_size <= 1024 * 1024, 'invalid archive keyring size')
        releases = {}
        home = work / 'gnupg'
        home.mkdir(mode=0o700)
        for suite, archive in SUITES.items():
            url = f'{SNAPSHOT}{archive}/{imports[archive]}/dists/{suite}/InRelease'
            signed = work / (suite + '.InRelease')
            data = fetch(url, signed, 2 * 1024 * 1024)
            releases[suite] = {'url': url, 'sha256': sha(data),
                               **verify_release(signed, keyring, home, suite, imports[archive])}
        evidence = {'kind': 'candidate-input-resolution', 'cutoff': cutoff.strftime(STAMP),
                    'imports': imports, 'images': images,
                    'keyring': {'image': base, 'version': version, 'sha256': sha(keyring.read_bytes())},
                    'releases': releases}
        # This is refresh input only. Actual authenticated APT acquisition,
        # source/package closure, current advisory review and both native
        # builds remain mandatory before an input specification is admitted.
        with output.open('x') as out:
            json.dump(evidence, out, sort_keys=True, indent=2)
            out.write('\n')


def verify_transport(releases):
    """Check the runner trust bundle against the exact frozen signed bytes.

    The bundle is acquisition-only: never copy it into a build context,
    installed certificate store, exported evidence or image.
    """
    require(TRANSPORT_CA.is_file() and 0 < TRANSPORT_CA.stat().st_size <= 4 * 1024 * 1024,
            'missing or invalid runner CA bundle')
    with tempfile.TemporaryDirectory() as temp:
        for suite, release in releases.items():
            data = fetch(release['url'], Path(temp) / suite, 2 * 1024 * 1024, ca=TRANSPORT_CA)
            require(sha(data) == release['sha256'], 'frozen InRelease digest mismatch: ' + suite)


def frozen_context(lock, arch):
    """Validate the frozen specification without acquiring or executing a base."""
    require(arch in ARCHES, 'invalid snapshot architecture')
    require(lock.stat().st_size <= 64 * 1024, 'oversize input specification')
    spec = json.loads(lock.read_bytes())
    require(set(spec) == {'kind', 'cutoff', 'imports', 'images', 'keyring', 'releases'} and
            spec['kind'] == 'candidate-input-resolution', 'unexpected input specification')
    cutoff = stamp(spec['cutoff'])
    require(set(spec['imports']) == set(SUITES.values()), 'snapshot archive inventory mismatch')
    for value in spec['imports'].values():
        require(dt.timedelta(0) <= cutoff - stamp(value) <= dt.timedelta(days=2), 'invalid frozen import')
    require(set(spec['images']) == set(IMAGES), 'base image inventory mismatch')
    bases = {}
    for ref, role in zip(IMAGES, ('native', 'go')):
        image = spec['images'][ref]
        require(set(image) == {'index', 'platforms'} and DIGEST.fullmatch(image['index']) and
                set(image['platforms']) == set(ARCHES) and
                all(DIGEST.fullmatch(d) for d in image['platforms'].values()), 'invalid pinned image')
        bases[role] = ref + '@' + image['platforms'][arch]
    keyring = spec['keyring']
    require(set(keyring) == {'image', 'version', 'sha256'} and
            keyring['image'] == IMAGES[0] + '@' + spec['images'][IMAGES[0]]['platforms']['amd64'] and
            re.fullmatch(r'[0-9A-Za-z.+:~\-]+', keyring['version']) and
            re.fullmatch(r'[0-9a-f]{64}', keyring['sha256']), 'invalid frozen keyring')
    require(set(spec['releases']) == set(SUITES), 'snapshot suite inventory mismatch')
    sources, hashes = [], []
    for suite, archive in SUITES.items():
        release = spec['releases'][suite]
        base = f'{SNAPSHOT}{archive}/{spec["imports"][archive]}/'
        require(set(release) == {'date', 'indexes', 'sha256', 'url'} and
                release['url'] == base + f'dists/{suite}/InRelease' and
                re.fullmatch(r'[0-9a-f]{64}', release['sha256']), 'invalid frozen Release')
        date = dt.datetime.fromisoformat(release['date'])
        require(date.tzinfo and date <= stamp(spec['imports'][archive]), 'invalid signed date')
        expected = [f'main/binary-{a}/Packages' for a in ARCHES] + ['main/source/Sources']
        indexes = release['indexes']
        require(len(indexes) == len(expected), 'invalid index inventory')
        for path in expected:
            entries = [v for k, v in indexes.items() if k in (path, path + '.xz', path + '.gz')]
            require(len(entries) == 1 and set(entries[0]) == {'bytes', 'sha256'} and
                    type(entries[0]['bytes']) is int and 0 < entries[0]['bytes'] <= 256 * 1024 * 1024 and
                    re.fullmatch(r'[0-9a-f]{64}', entries[0]['sha256']), 'invalid pinned index')
        sources.append(f'Types: deb deb-src\nURIs: {base}\nSuites: {suite}\nComponents: main\n'
                       f'Architectures: {arch}\nSigned-By: /usr/share/keyrings/podcairn-debian-archive-keyring.gpg\n'
                       'Check-Valid-Until: no\n')
        hashes.append(f'{release["sha256"]}  snapshot.debian.org_archive_{archive}_{spec["imports"][archive]}_dists_{suite}_InRelease\n')
    return spec, bases, sources, hashes


def materialize(lock, arch, output, *, verify_https=False):
    """Render exact historical APT sources and immutable base references."""
    require(not output.exists(), 'invalid snapshot build context')
    spec, bases, sources, hashes = frozen_context(lock, arch)
    keyring = spec['keyring']
    if verify_https:
        verify_transport(spec['releases'])
    output.mkdir()
    (output / 'snapshot.sources').write_text('\n'.join(sources), encoding='ascii')
    (output / 'inrelease.sha256').write_text(''.join(hashes), encoding='ascii')
    (output / 'keyring.sha256').write_text(keyring['sha256'] + '  /usr/share/keyrings/podcairn-debian-archive-keyring.gpg\n', encoding='ascii')
    for role, base in bases.items():
        (output / (role + '-base')).write_text(base + '\n', encoding='ascii')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='operation', required=True)
    refresh = commands.add_parser('resolve')
    refresh.add_argument('cutoff')
    refresh.add_argument('output', type=Path)
    frozen = commands.add_parser('materialize')
    frozen.add_argument('lock', type=Path)
    frozen.add_argument('arch', choices=ARCHES)
    frozen.add_argument('output', type=Path)
    frozen.add_argument('--verify-https', action='store_true')
    args = parser.parse_args()
    if args.operation == 'resolve':
        resolve(args.cutoff, args.output)
    else:
        materialize(args.lock, args.arch, args.output, verify_https=args.verify_https)
