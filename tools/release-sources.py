#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bind corresponding source to a qualified release and check public availability."""
import datetime as dt
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import sys
import subprocess
import time
import urllib.request
import shutil
import stat
import tarfile
import zlib

HERE = Path(__file__).resolve().parent
_spec = importlib.util.spec_from_file_location('native_evidence', HERE / 'decoder/native-evidence.py')
native = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(native)
REPO = 'Certain1989/PodCairn'
BINDING = 'native-source-binding.json'
LIMITS = {'native-runtime-source.tar': native.source.TOTAL_LIMIT + 1024 * 1024,
          'native-advisories.json': native.JSON_LIMIT, 'native-source-record.json': native.JSON_LIMIT,
          **{f'ffmpeg-{arch}-source.tar.gz': native.handoff.MAX_SOURCE for arch in native.handoff.ARCHES}}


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


def stage_component_source(source, destination, cap):
    """Install the verified package source once, or verify an existing copy."""
    source_identity = digest(source, cap)
    try:
        info = destination.lstat()
    except FileNotFoundError:
        info = None
    if info is not None:
        require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1,
                'existing component source destination is not a regular file')
        require(digest(destination, cap) == source_identity,
                'existing component source destination differs from admitted package')
        return

    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, 'O_NOFOLLOW', 0)
    try:
        fd = os.open(destination, flags, 0o666)
    except FileExistsError:
        # Another legitimate producer may have completed the same no-clobber
        # handoff. Re-read it through the same strict existing-file path.
        return stage_component_source(source, destination, cap)
    try:
        with os.fdopen(fd, 'wb') as output, source.open('rb') as input_file:
            shutil.copyfileobj(input_file, output, 1024 * 1024)
            output.flush()
        require(digest(destination, cap) == source_identity,
                'staged component source differs from admitted package')
    except BaseException:
        try:
            if destination.is_file() and not destination.is_symlink():
                destination.unlink()
        except OSError:
            pass
        raise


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
        item = native.handoff.check_receipt(record['producer'], arch, revision, run, attempt)
        require(record['runtime_source'] == common, 'release source does not match native platform evidence')
        name = f'ffmpeg-{arch}-source.tar.gz'
        path = sources / name
        require(native.handoff.check_source(path, item['decoder_sha256'], arch) == item['source_sha256'],
                'FFmpeg release source differs from native producer receipt')
        assets[name] = digest(path, LIMITS[name])
        decoders[arch] = item['decoder_sha256']
    result = dict(revision=revision, run=run, attempt=attempt, index=index, archive_sha256=archive,
                  decoder_sha256=decoders, assets=assets)
    native.write_json(sources / BINDING, result)
    print('Both decoder digests bound to exact corresponding-source release assets')


def require_current_reconstruction(stamp, now=None):
    # The receipt is generated in the same native qualification attempt.
    # Current advisory checks are separate; require monthly reconstruction evidence.
    require(type(stamp) is str and re.fullmatch(r'20[0-9]{2}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z', stamp),
            'invalid component reconstruction timestamp')
    age = (now or dt.datetime.now(dt.timezone.utc)) - dt.datetime.fromisoformat(stamp)
    require(dt.timedelta(0) <= age <= dt.timedelta(days=31), 'stale component reconstruction evidence')


def relevant_advisory_identity(item):
    require(type(item) is dict and set(item) == {'state', 'retrieved', 'alpine_source', 'alpine_sha256', 'components'}
            and item['state'] in {'pending', 'final'} and type(item['components']) is dict
            and type(item['alpine_source']) is str
            and re.fullmatch(r'[a-f0-9]{64}', item['alpine_sha256']),
            'invalid current native advisory evidence')
    components = {name: dict(row) for name, row in item['components'].items()}
    ffmpeg = components.get('ffmpeg')
    require(type(ffmpeg) is dict and type(ffmpeg.get('upstream_matches')) is list,
            'incomplete FFmpeg advisory identity')
    # Older immutable packages predate the material hashes. Their exact prior
    # applicability is recoverable only when the current record matches every
    # reviewed identity and the package carries the complete reviewed ID set.
    identities = ffmpeg.get('reviewed_record_sha256')
    if identities is None:
        require(ffmpeg['upstream_matches'] == sorted(native.security.FFMPEG_REVIEWED_RECORD_SHA256),
                'historical FFmpeg advisory inventory cannot be bound to reviewed records')
        ffmpeg['reviewed_record_sha256'] = native.security.FFMPEG_REVIEWED_RECORD_SHA256.copy()
    else:
        require(identities == native.security.FFMPEG_REVIEWED_RECORD_SHA256,
                'FFmpeg reviewed advisory material differs from approved records')
    # Retrieval time and whole Alpine snapshot hash establish provenance but
    # are not component-applicability identity.
    return {'state': item['state'], 'alpine_source': item['alpine_source'], 'components': components}


def bind_admitted(work, components, revision, run, attempt, index, archive, *, release=False):
    """Bind an app-only candidate to fresh runtime sources and admitted components."""
    native.handoff.context(revision, run, attempt)
    require(re.fullmatch(r'sha256:[a-f0-9]{64}', index) and re.fullmatch(r'[a-f0-9]{64}', archive),
            'invalid release source candidate identity')
    consumer = native.handoff.consumer
    component = importlib.util.spec_from_file_location('decoder_component', HERE / 'decoder/component.py')
    component_module = importlib.util.module_from_spec(component)
    component.loader.exec_module(component_module)
    sources = work / 'sources'
    common = native.check_source(sources / 'runtime', revision, run, attempt)
    assets = {name: digest(sources / 'runtime' / name, LIMITS[name]) for name in native.SOURCE_FILES}
    decoders = {}
    qualifications = {}
    for arch in native.handoff.ARCHES:
        package = components / arch
        manifest = component_module.verify_package(package, arch, require_fresh=False)
        pin = consumer.pin_for(consumer.DEFAULT_LOCK, arch)
        manifest_raw = (package / 'component.json').read_bytes()
        require(hashlib.sha256(manifest_raw).hexdigest() == pin['manifest_sha256'],
                'component package differs from admitted manifest pin')
        require(component_module.identity_digests(manifest['recipe'], manifest['qualification_policy'])
                == {key: pin[key] for key in ('recipe_sha256', 'qualification_policy_sha256')},
                'component recipe or qualification policy differs from its admitted pin')
        producer = native.read_json(package / 'qualification/native.json')
        decoder = manifest['executable']['sha256']
        source_hash = native.handoff.check_source(package / 'ffmpeg-source.tar.gz', decoder, arch)
        require(source_hash == manifest['source']['source_package_sha256'],
                'component corresponding source differs from its manifest')
        # Current native source/security qualification must cover the runtime
        # inputs bound into the admitted component package.
        embedded_sources = package / 'corresponding-source/runtime'
        embedded_record = native.check_source(
            embedded_sources, manifest['qualification']['revision'],
            manifest['qualification']['run'], manifest['qualification']['attempt'], require_fresh=False)
        current_advisories = native.read_json(sources / 'runtime/native-advisories.json')
        component_advisories = native.read_json(embedded_sources / 'native-advisories.json')
        # A current app run has a different attempt and retrieval timestamp.
        # Compare stable source identity and advisory findings while preserving
        # each independently verified receipt and its original provenance.
        require(embedded_record['runtime_source_sha256']
                == manifest['qualification']['runtime_source_sha256']
                == common['runtime_source_sha256']
                and relevant_advisory_identity(component_advisories) == relevant_advisory_identity(current_advisories),
                'current runtime source or advisory findings differ from admitted component evidence')
        name = f'ffmpeg-{arch}-source.tar.gz'
        path = sources / name
        stage_component_source(package / 'ffmpeg-source.tar.gz', path, LIMITS[name])
        assets[name] = digest(path, LIMITS[name])
        decoders[arch] = 'sha256:' + decoder
        qualifications[arch] = {key: producer[key] for key in ('revision', 'run', 'attempt', 'builder_fingerprint', 'index')}
    result = dict(revision=revision, run=run, attempt=attempt, index=index, archive_sha256=archive,
                  decoder_sha256=decoders, component_qualification=qualifications, assets=assets)
    native.write_json(sources / BINDING, result)
    print('Admitted component source and runtime source bound to exact app candidate')


class SourceArtifactPending(SourceVerificationError):
    """An expected upload is not yet visible in the service inventory."""


def check_ci_retention(payload, revision, run, attempt, arches, now, artifact_id=None):
    native.handoff.context(revision, run, attempt)
    require(arches and set(arches) <= set(native.handoff.ARCHES), 'invalid native source architecture')
    require(artifact_id is None or len(arches) == 1 and re.fullmatch(r'[1-9][0-9]*', artifact_id),
            'invalid source upload ID')
    records = payload['artifacts']
    total = payload['total_count']
    require(type(records) is list and type(total) is int and 0 <= total <= 100
            and len(records) <= 100, 'invalid CI artifact inventory')
    # Concurrent producers may finish uploads between the service's count and
    # list queries. Admission still requires a complete, coherent snapshot.
    # Validate any present expected records before retrying an incomplete list.
    incomplete = total != len(records)
    names = {f'native-source-{revision}-{attempt}',
             *(f'native-ffmpeg-source-{arch}-{revision}-{attempt}' for arch in arches)}
    missing = False
    for name in sorted(names):
        matches = [a for a in records if a['name'] == name]
        if not matches:
            missing = True
            continue
        require(len(matches) == 1, 'ambiguous CI corresponding source')
        item = matches[0]
        if artifact_id is not None and name.startswith('native-ffmpeg-source-'):
            require(type(item['id']) is int and item['id'] == int(artifact_id), 'incorrect CI source upload ID')
        origin = item['workflow_run']
        require(origin['id'] == int(run) and origin['repository_id'] == 1476064868
                and origin['head_sha'] == revision and item['expired'] is False
                and isinstance(item['digest'], str)
                and re.fullmatch(r'sha256:[a-f0-9]{64}', item['digest']), 'incorrect CI source artifact identity')
        expires = dt.datetime.fromisoformat(item['expires_at'])
        # Seven-day binary retention plus an hour for the bounded remaining
        # job. Verify actual service metadata rather than requested retention.
        require(expires >= now + dt.timedelta(days=7, hours=1), 'CI source expires before binary retention')
    if incomplete:
        raise SourceArtifactPending('incomplete CI artifact inventory')
    if missing:
        raise SourceArtifactPending('missing CI corresponding source')
    print('Corresponding source artifacts exist and outlive seven-day CI binaries')


def await_ci_retention(fetch, revision, run, attempt, arches, artifact_id=None, sleep=time.sleep):
    # Immediately after a successful upload, the artifact inventory may lag.
    # Retry only absence or a bounded inconsistent inventory, never an
    # identity, expiry, digest or API failure.
    for i in range(6):
        try:
            check_ci_retention(fetch(), revision, run, attempt, arches,
                               dt.datetime.now(dt.timezone.utc), artifact_id)
            return
        except SourceArtifactPending:
            if i == 5:
                raise
            sleep(5)


def ci_retention(arch, artifact_id=None):
    require(os.environ['GITHUB_REPOSITORY'] == REPO and os.environ['GITHUB_REPOSITORY_ID'] == '1476064868',
            'incorrect CI repository')
    revision = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
    run, attempt = os.environ['GITHUB_RUN_ID'], os.environ['GITHUB_RUN_ATTEMPT']
    native.handoff.context(revision, run, attempt)
    def fetch():
        return json.loads(subprocess.check_output(['gh', 'api', '--hostname', 'github.com',
            f'repos/{REPO}/actions/runs/{run}/artifacts?per_page=100'], timeout=30))

    await_ci_retention(fetch, revision, run, attempt, native.handoff.ARCHES if arch == 'both' else (arch,), artifact_id)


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
    require(re.fullmatch(r'v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)', tag), 'invalid release tag')
    sources = work / 'sources'
    manifest = native.read_json(sources / BINDING)
    require(set(manifest['assets']) == set(LIMITS), 'invalid source binding inventory')
    expected = dict(manifest['assets'], **{BINDING: digest(sources / BINDING, native.JSON_LIMIT)})
    with open_url(f'https://api.github.com/repos/{REPO}/releases/tags/{tag}') as response:
        raw = response.read(2 * 1024 * 1024 + 1)
    require(len(raw) <= 2 * 1024 * 1024, 'oversize release metadata')
    release = native.handoff.oci.decode(raw)
    require(release['tag_name'] == tag and release['draft'] is False and release['prerelease'] is False
            and release['published_at'], 'source release is not public and stable')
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
        elif mode in ('bind-admitted', 'bind-admitted-release'):
            bind_admitted(Path(args[0]), Path(args[1]), *args[2:], release=mode == 'bind-admitted-release')
        elif mode == 'ci-retention':
            ci_retention(*args)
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
