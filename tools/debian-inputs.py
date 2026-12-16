#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Resolve candidate official Debian build inputs; never admit a binary."""
import argparse
import datetime as dt
import email.utils
import hashlib
from html.parser import HTMLParser
import json
from pathlib import Path
import re
import subprocess
import tempfile
from urllib.parse import urljoin, urlsplit

ARCHES = ('amd64', 'arm64')
IMAGES = ('docker.io/library/debian:trixie-slim', 'docker.io/library/golang:1.27.5-trixie')
SUITES = {'trixie': 'debian', 'trixie-updates': 'debian', 'trixie-security': 'debian-security'}
SNAPSHOT = 'https://snapshot.debian.org/archive/'
STAMP = '%Y%m%dT%H%M%SZ'
DIGEST = re.compile(r'sha256:[0-9a-f]{64}\Z')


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


def fetch(url, dest, limit):
    # Only official, fixed HTTPS URLs. Bound individual transfers and redirects;
    # no fallback to another mirror, protocol or trust root.
    require(url.startswith(SNAPSHOT), 'unexpected snapshot origin')
    subprocess.run(['curl', '--disable', '--fail', '--silent', '--show-error', '--location',
                    '--proto', '=https', '--proto-redir', '=https', '--max-redirs', '4',
                    '--connect-timeout', '15', '--max-time', '60', '--max-filesize', str(limit),
                    '--output', str(dest), url], check=True, timeout=65)
    require(0 < dest.stat().st_size <= limit, 'snapshot response size outside limit')
    return dest.read_bytes()


def resolve_import(html, archive, cutoff):
    # A date requested in a snapshot URL is not itself an import identifier.
    # Select a listed timestamp, never a guessed time or a silent fallback.
    candidates = set()
    root = f'{SNAPSHOT}{archive}/{cutoff:%Y/%m}/'

    class Links(HTMLParser):
        def handle_starttag(self, tag, attrs):
            if tag != 'a':
                return
            for key, value in attrs:
                if key != 'href' or not value:
                    continue
                url = urlsplit(urljoin(root, value))
                match = re.fullmatch(r'/archive/' + archive + r'/([0-9]{8}T[0-9]{6}Z)/?', url.path)
                if url.scheme == 'https' and url.netloc == 'snapshot.debian.org' and match and not url.query and not url.fragment:
                    candidates.add(stamp(match[1]))

    Links().feed(html.decode('utf-8', errors='strict'))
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
            listing = fetch(f'{SNAPSHOT}{archive}/{cutoff:%Y/%m}/', work / archive, 2 * 1024 * 1024)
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


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('cutoff')
    parser.add_argument('output', type=Path)
    args = parser.parse_args()
    resolve(args.cutoff, args.output)
