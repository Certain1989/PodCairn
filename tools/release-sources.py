#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind corresponding source to a qualified release and check public availability."""
import datetime as dt
import hashlib
import importlib.util
import os
from pathlib import Path
import re
import runpy
import sys
import subprocess
import time
import urllib.request
import tarfile
import zlib

HERE = Path(__file__).resolve().parent
_spec = importlib.util.spec_from_file_location('native_evidence', HERE / 'decoder/native-evidence.py')
native = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(native)
REPO = 'Certain1989/PodCairn'
BINDING = 'native-source-binding.json'
DEBIAN_SOURCE = runpy.run_path(str(HERE/'debian-proof.py'))
LIMITS = {'native-advisories.json': native.security.ADVISORY_LIMIT, 'native-source-record.json': native.JSON_LIMIT,
          **{f'ffmpeg-{arch}-source.tar.gz': DEBIAN_SOURCE['SOURCE_LIMIT'] for arch in native.handoff.ARCHES}}


class SourceVerificationError(ValueError):
    """Fixed, nonsecret diagnostic authored by this verification script."""


def require(ok, message):
    if not ok:
        raise SourceVerificationError(message)


def digest(path, cap):
    require(path.is_file() and not path.is_symlink() and 0 < path.stat().st_size <= cap,
            'invalid release source asset')
    with path.open('rb') as raw:
        return {'size': path.stat().st_size, 'sha256': hashlib.file_digest(raw, 'sha256').hexdigest()}


def decoder_source_evidence(evidence, common, path, arch, revision, run, attempt):
    require(evidence['ffmpeg_advisory_record'] == common, 'release advisory evidence does not match native platform evidence')
    require(evidence.get('format') == 'fixed-native-v1' and evidence['architecture'] == arch
            and evidence['revision'] == revision and evidence['run_id'] == run and evidence['run_attempt'] == attempt
            and re.fullmatch(r'sha256:[a-f0-9]{64}', evidence['decoder_sha256'])
            and re.fullmatch(r'sha256:[a-f0-9]{64}', evidence['source_sha256']),
            'native source evidence belongs to a different candidate')
    decoder = evidence['decoder_sha256'][7:]
    DEBIAN_SOURCE['verify_detached_source'](path, decoder, arch, evidence['source_sha256'][7:])
    return decoder


def bind(work, revision, run, attempt, index, archive):
    native.handoff.context(revision, run, attempt)
    require(re.fullmatch(r'sha256:[a-f0-9]{64}', index) and re.fullmatch(r'[a-f0-9]{64}', archive),
            'invalid release source candidate identity')
    sources = work / 'sources'
    common = native.check_source(sources / 'runtime', revision, run, attempt)
    assets = {name: digest(sources / 'runtime' / name, LIMITS[name]) for name in native.SOURCE_FILES}
    decoders = {}
    for arch in native.handoff.ARCHES:
        record = native.read_json(work / 'sboms' / f'{arch}-native-evidence.json')
        name = f'ffmpeg-{arch}-source.tar.gz'
        path = sources / name
        decoders[arch] = decoder_source_evidence(record, common, path, arch, revision, run, attempt)
        assets[name] = digest(path, LIMITS[name])
    result = dict(revision=revision, run=run, attempt=attempt, index=index, archive_sha256=archive,
                  decoder_sha256=decoders, assets=assets)
    native.write_json(sources / BINDING, result)
    print('Both decoder digests bound to exact corresponding-source release assets')


def verify_binding(work, revision, run, attempt, index, archive):
    """Revalidate the same source and candidate identities before each release phase."""
    work = Path(work)
    sources = work / 'sources'
    raw = native.handoff.file_bytes(sources / BINDING, native.JSON_LIMIT)
    value = native.handoff.oci.decode(raw)
    native.handoff.context(revision, run, attempt)
    require(native.handoff.canonical(value) + b'\n' == raw
            and value.get('revision') == revision and value.get('run') == run
            and value.get('attempt') == attempt and value.get('index') == index
            and value.get('archive_sha256') == archive,
            'release source binding identity changed')
    common = native.check_source(sources / 'runtime', revision, run, attempt)
    expected_decoders = {}
    expected_assets = {name: digest(sources / 'runtime' / name, LIMITS[name]) for name in native.SOURCE_FILES}
    for arch in native.handoff.ARCHES:
        evidence = native.read_json(work / 'sboms' / f'{arch}-native-evidence.json')
        name = f'ffmpeg-{arch}-source.tar.gz'
        path = sources / name
        expected_decoders[arch] = decoder_source_evidence(evidence, common, path, arch, revision, run, attempt)
        expected_assets[name] = digest(path, LIMITS[name])
    require(value.get('assets') == expected_assets and value.get('decoder_sha256') == expected_decoders,
            'release source assets or decoder identities changed')
    print('Exact advisory and FFmpeg source binding revalidated')


class SourceArtifactPending(SourceVerificationError):
    """An expected upload is not yet visible in the service inventory."""


BINARY_RETENTION = dt.timedelta(days=7)
PULL_REQUEST_RETENTION = dt.timedelta(days=1)
SOURCE_MARGIN = dt.timedelta(hours=1)


def check_ci_retention(payload, revision, run, attempt, arches, now, artifact_id=None, recipient=None,
                       retention=BINARY_RETENTION):
    native.handoff.context(revision, run, attempt)
    require(arches and len(arches) == len(set(arches)) and set(arches) <= set(native.handoff.ARCHES),
            'invalid native source architecture')
    require(artifact_id is None or len(arches) == 1 and re.fullmatch(r'[1-9][0-9]*', artifact_id),
            'invalid source upload ID')
    records = payload['artifacts']
    total = payload['total_count']
    require(type(records) is list and type(total) is int and 0 <= total <= 100
            and len(records) <= 100, 'invalid CI artifact inventory')
    require(all(type(row.get('id')) is int and row['id'] > 0 for row in records)
            and len({row['id'] for row in records}) == len(records), 'invalid or duplicate CI artifact ID')
    names = {f'native-source-{revision}-{attempt}': None,
             **{f'native-ffmpeg-source-{arch}-{revision}-{attempt}': artifact_id for arch in arches}}
    recipient_name = None
    if recipient is not None:
        kind, upload_id = recipient
        require(re.fullmatch(r'[1-9][0-9]*', upload_id), 'invalid binary upload ID')
        if kind == 'candidate-oci' and set(arches) == set(native.handoff.ARCHES):
            recipient_name = f'{kind}-{revision}-{attempt}'
        elif len(arches) == 1 and (kind in ('native-oci', 'native-producer') or kind == 'test-decoder' and arches == ('amd64',)):
            recipient_name = f'{kind}-{arches[0]}-{revision}-{attempt}'
        else:
            raise SourceVerificationError('invalid binary recipient')
        names[recipient_name] = upload_id
    expiries = {}
    for name, upload_id in names.items():
        matches = [a for a in records if a['name'] == name]
        if not matches:
            continue
        require(len(matches) == 1, 'ambiguous CI corresponding source or recipient')
        item = matches[0]
        if upload_id is not None:
            require(item['id'] == int(upload_id), 'incorrect CI upload ID')
        origin = item['workflow_run']
        require(origin['id'] == int(run) and origin['repository_id'] == 1476064868
                and origin['head_sha'] == revision and item['expired'] is False
                and isinstance(item['digest'], str)
                and re.fullmatch(r'sha256:[a-f0-9]{64}', item['digest']), 'incorrect CI artifact identity')
        expires = dt.datetime.fromisoformat(item['expires_at'])
        require(expires.tzinfo is not None and expires > now, 'CI artifact expired or invalid expiry')
        expiries[name] = expires
    # Reject known unsafe source lifetimes even during inventory convergence.
    deadline = (now + retention if recipient_name is None else expiries.get(recipient_name, now)) + SOURCE_MARGIN
    require(all(expiry >= deadline for name, expiry in expiries.items() if name != recipient_name),
            'CI source expires before binary retention plus margin')
    if total != len(records):
        raise SourceArtifactPending('incomplete CI artifact inventory')
    if expiries.keys() != names.keys():
        raise SourceArtifactPending('missing CI corresponding source or recipient')
    print('Exact CI corresponding source outlives ' + ('actual binary recipient' if recipient_name else 'planned binary retention'))


def await_ci_retention(fetch, revision, run, attempt, arches, artifact_id=None, sleep=time.sleep, *, recipient=None,
                       retention=BINARY_RETENTION):
    # Immediately after a successful upload, the artifact inventory may lag.
    # Retry only absence or a bounded inconsistent inventory, never an
    # identity, expiry, digest or API failure.
    for i in range(6):
        try:
            check_ci_retention(fetch(), revision, run, attempt, arches,
                               dt.datetime.now(dt.timezone.utc), artifact_id, recipient, retention)
            return
        except SourceArtifactPending:
            if i == 5:
                raise
            sleep(5)


def ci_retention(arch, artifact_id=None, *, recipient=None):
    require(os.environ['GITHUB_REPOSITORY'] == REPO and os.environ['GITHUB_REPOSITORY_ID'] == '1476064868',
            'incorrect CI repository')
    revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
    run, attempt = os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT']
    native.handoff.context(revision, run, attempt)
    read_api = runpy.run_path(str(HERE/'prepare-release.py'))['read_api']

    def fetch():
        return read_api([f'repos/{REPO}/actions/runs/{run}/artifacts?per_page=100'], timeout=30)

    await_ci_retention(fetch, revision, run, attempt, native.handoff.ARCHES if arch == 'both' else (arch,),
                       artifact_id, recipient=recipient,
                       retention=PULL_REQUEST_RETENTION if os.environ['GITHUB_EVENT_NAME'] == 'pull_request' else BINARY_RETENTION)


class HTTPSOnly(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        require(newurl.startswith('https://'), 'non-HTTPS source redirect')
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def anonymous_open(url):
    # No gh credentials, cookies, Authorization header or signed URL logging.
    require(url.startswith('https://'), 'invalid source URL')
    return urllib.request.build_opener(HTTPSOnly()).open(
        urllib.request.Request(url, headers={'User-Agent': 'PodCairn-source-verifier/1'}), timeout=60)


def public_sources(tag, work, open_url=anonymous_open):
    require(re.fullmatch(r'v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:alpha|beta|rc)\.[1-9][0-9]{0,3})?', tag),
            'invalid release tag')
    # A pre-release version is public only as a GitHub pre-release; a final
    # version only as an ordinary release.
    prerelease = '-' in tag
    sources = work / 'sources'
    manifest = native.read_json(sources / BINDING)
    require(set(manifest['assets']) == set(LIMITS), 'invalid source binding inventory')
    expected = dict(manifest['assets'], **{BINDING: digest(sources / BINDING, native.JSON_LIMIT)})
    with open_url(f'https://api.github.com/repos/{REPO}/releases/tags/{tag}') as response:
        raw = response.read(2 * 1024 * 1024 + 1)
    require(len(raw) <= 2 * 1024 * 1024, 'oversize release metadata')
    release = native.handoff.oci.decode(raw)
    require(release['tag_name'] == tag and release['draft'] is False and release['prerelease'] is prerelease
            and release['published_at'], 'source release is not public with the expected stability')
    assets = release['assets']
    require(type(assets) is list and len(assets) <= 100 and len({a['name'] for a in assets}) == len(assets),
            'invalid public release asset inventory')
    for name, item in expected.items():
        cap = LIMITS.get(name, native.JSON_LIMIT)
        require(set(item) == {'size', 'sha256'} and type(item['size']) is int and 0 < item['size'] <= cap
                and re.fullmatch(r'[a-f0-9]{64}', item['sha256']), 'invalid bound source digest')
        path = sources / ('runtime' if name in native.SOURCE_FILES else '') / name
        require(digest(path, cap) == item, 'local bound source asset changed')
        matches = [a for a in assets if a['name'] == name]
        url = f'https://github.com/{REPO}/releases/download/{tag}/{name}'
        require(len(matches) == 1 and matches[0]['state'] == 'uploaded' and matches[0]['size'] == item['size']
                and matches[0]['browser_download_url'] == url, 'missing or incorrect public source asset')
        h = hashlib.sha256()
        size = 0
        with open_url(url) as response:
            while block := response.read(256 * 1024):
                size += len(block)
                require(size <= item['size'], 'oversize public source asset')
                h.update(block)
        require(size == item['size'] and h.hexdigest() == item['sha256'], 'public source asset checksum mismatch')
    print('All exact corresponding-source assets are anonymously retrievable before binary publication')


if __name__ == '__main__':
    try:
        mode, *args = sys.argv[1:]
        if mode == 'bind':
            bind(Path(args[0]), *args[1:])
        elif mode == 'verify-binding':
            verify_binding(Path(args[0]), *args[1:])
        elif mode == 'ci-retention':
            ci_retention(*args)
        elif mode == 'ci-recipient':
            arch, kind, upload_id = args
            ci_retention(arch, recipient=(kind, upload_id))
        elif mode == 'public':
            tag, directory = args
            public_sources(tag, Path(directory))
        else:
            raise ValueError('invalid source release operation')
    except SourceVerificationError as error:
        # Only messages authored by our own require()/pending checks. Do not
        # echo third-party exceptions, HTTP bodies, environment or locators.
        raise SystemExit('Release source verification failed: ' + str(error)) from None
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError, zlib.error, subprocess.SubprocessError) as error:
        raise SystemExit('Release source verification failed (' + type(error).__name__ + ')') from None
