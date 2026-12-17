#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Retain authenticated Ubuntu index and source evidence for read-only role review.

APT remains the solver and authentication transport. Recompressed APT lists are
checked against the *uncompressed* signed SHA256 entries before retention.
This is not a scanner, role admission, package installation or loader test.
"""
import datetime as dt
import gzip
import hashlib
import os
from pathlib import Path
import re
import resource
import shutil
import subprocess
import tempfile

POCKETS = ('noble', 'noble-updates', 'noble-security')
INDEX_LIMIT = 256 * 1024 * 1024
SOURCE_LIMIT = 128 * 1024 * 1024
OVAL = 'https://security-metadata.canonical.com/oval/com.ubuntu.noble.cve.oval.xml.bz2'


def require(ok, message):
    if not ok:
        raise ValueError(message)


def sha(path):
    with path.open('rb') as raw:
        return hashlib.file_digest(raw, 'sha256').hexdigest()


def signed_indexes(clear, suite, arch, components, sources):
    """Use only the verified Release's exact requested index keys."""
    require(suite in POCKETS and arch in ('amd64', 'arm64') and
            tuple(components) in (('main',), ('main', 'universe')), 'invalid Ubuntu index scope')
    fields, hashes, section = {}, {}, None
    for line in clear.decode('utf-8', errors='strict').splitlines():
        if line.startswith((' ', '\t')):
            if section == 'SHA256':
                parts = line.split()
                require(len(parts) == 3 and re.fullmatch(r'[0-9a-f]{64}', parts[0]) and
                        re.fullmatch(r'[0-9]{1,12}', parts[1]) and parts[2] not in hashes,
                        'invalid signed Ubuntu index identity')
                hashes[parts[2]] = {'sha256': parts[0], 'bytes': int(parts[1])}
        elif line:
            section, sep, value = line.partition(':')
            require(sep and section not in fields, 'duplicate or invalid Ubuntu Release field')
            fields[section] = value.strip()
    require(fields.get('Origin') == 'Ubuntu' and fields.get('Codename') == 'noble' and
            fields.get('Suite') == suite, 'wrong signed Ubuntu pocket')
    keys = [f'{c}/binary-{arch}/Packages' for c in components]
    if sources:
        keys += [f'{c}/source/Sources' for c in components]
    require(all(k in hashes and 0 <= hashes[k]['bytes'] <= INDEX_LIMIT for k in keys),
            'missing or excessive signed Ubuntu index')
    return {k: hashes[k] for k in keys}


def retain_index(path, expected, target, *, cat='/usr/lib/apt/apt-helper'):
    """Bound the decoded index, authenticate it, and retain a lossless gzip."""
    require(path.is_file() and not path.is_symlink() and 0 < path.stat().st_size <= INDEX_LIMIT,
            'invalid APT list file')
    def limits():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (INDEX_LIMIT, INDEX_LIMIT))
    with tempfile.TemporaryFile() as raw, tempfile.TemporaryFile() as err:
        subprocess.run([cat, 'cat-file', str(path)], stdout=raw, stderr=err, check=True,
                       timeout=60, env={'PATH':'/usr/bin:/bin', 'LC_ALL':'C'}, preexec_fn=limits)
        require(raw.tell() == expected['bytes'] and err.tell() < 1024*1024,
                'decoded Ubuntu index size differs')
        raw.seek(0)
        require(hashlib.file_digest(raw, 'sha256').hexdigest() == expected['sha256'],
                'decoded Ubuntu index digest differs')
        raw.seek(0)
        with target.open('xb') as out, gzip.GzipFile(filename='', fileobj=out, mode='wb',
                                                    compresslevel=3, mtime=0) as compressed:
            shutil.copyfileobj(raw, compressed, length=1024*1024)
    return {**expected, 'retained_sha256':sha(target), 'retained_bytes':target.stat().st_size}


def retain_pocket(release, clear, suite, arch, components, sources, target):
    """Select only APT list filenames belonging to the exact signed pocket."""
    require(release.name.endswith('_dists_'+suite+'_InRelease'), 'unexpected Ubuntu list name')
    prefix = release.name.removesuffix('InRelease')
    identities = signed_indexes(clear, suite, arch, components, sources)
    target.mkdir(mode=0o700)
    shutil.copyfile(release, target/'InRelease')
    records = {}
    for key, expected in identities.items():
        stem = prefix + key.replace('/', '_')
        choices = [release.parent/(stem+suffix) for suffix in ('', '.lz4', '.xz', '.gz', '.bz2', '.zst')]
        present = [p for p in choices if p.exists()]
        dest = target / (key.replace('/', '_')+'.gz')
        try:
            if not present and expected == {'bytes':0,'sha256':hashlib.sha256(b'').hexdigest()}:
                with dest.open('xb') as out, gzip.GzipFile(filename='',fileobj=out,mode='wb',mtime=0):
                    pass
                records[key] = {**expected,'retained_sha256':sha(dest),'retained_bytes':dest.stat().st_size}
            else:
                require(len(present)==1, 'missing or ambiguous exact APT list')
                records[key] = retain_index(present[0], expected, dest)
        except (ValueError, OSError, subprocess.SubprocessError) as exc:
            dest.unlink(missing_ok=True)
            records[key] = {**expected,'status':'retention-incomplete','error':type(exc).__name__}
    return {'release_sha256':sha(target/'InRelease'), 'indexes':records}


def snapshot_stamp(image, now):
    """One bounded historical identity probe; never relax APT expiry checks."""
    if type(image) is not str or not re.fullmatch(r'20[0-9]{6}\.[0-9]{1,6}\.[0-9]{1,6}', image):
        return None
    try:
        day = dt.datetime.strptime(image.split('.')[0], '%Y%m%d').replace(tzinfo=dt.timezone.utc)
    except ValueError:
        return None
    if not dt.timedelta(0) <= now-day <= dt.timedelta(days=7):
        return None
    return day.strftime('%Y%m%dT000000Z')


def source_files(raw, name, version):
    """Extract exact source archive identities from authenticated Sources metadata."""
    require(re.fullmatch(r'[a-z0-9][a-z0-9+.-]{0,127}', name) and
            re.fullmatch(r'[0-9][A-Za-z0-9.+:~\-]{0,127}', version), 'invalid source selection')
    found = []
    for paragraph in raw.split('\n\n'):
        fields, section = {}, None
        for line in paragraph.splitlines():
            if line.startswith((' ', '\t')):
                if section == 'Checksums-Sha256':
                    fields[section] += '\n'+line.strip()
            elif line:
                section, sep, value = line.partition(':')
                require(sep and section not in fields, 'invalid source metadata field')
                fields[section] = value.strip()
        if fields.get('Package') != name or fields.get('Version') != version:
            continue
        directory = fields.get('Directory','')
        require(re.fullmatch(r'pool/(main|universe)/[a-z0-9+.-]+/[a-z0-9+.-]+', directory) and
                all(x not in ('.','..') for x in directory.split('/')),
                'unexpected source directory')
        files = {}
        for line in fields.get('Checksums-Sha256','').splitlines():
            if not line.strip():
                continue
            parts = line.split()
            require(len(parts)==3 and re.fullmatch(r'[a-f0-9]{64}',parts[0]) and
                    re.fullmatch(r'[1-9][0-9]{0,10}',parts[1]) and
                    re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.+~%-]{0,255}',parts[2]) and
                    parts[2].startswith(name+'_') and parts[2] not in files,
                    'invalid signed source file identity')
            files[parts[2]]={'sha256':parts[0], 'bytes':int(parts[1])}
        require(1 <= len(files)<=16 and sum(f['bytes'] for f in files.values())<=SOURCE_LIMIT and
                sum(n.endswith('.dsc') for n in files)==1, 'incomplete or excessive source closure')
        found.append({'directory':directory, 'files':files})
    require(found and all(x==found[0] for x in found), 'missing or ambiguous exact source metadata')
    return found[0]


def retain_source(name, version, work, env, target, run):
    metadata = source_files(run(['/usr/bin/apt-cache','showsrc','--only-source',name],work,env),name,version)
    target.mkdir(mode=0o700)
    try:
        run(['/usr/bin/apt-get','-o','Acquire::Source-Symlinks=false','source','--download-only','--only-source',name+'='+version],target,env,timeout=180)
        require({p.name for p in target.iterdir()} == set(metadata['files']), 'source archive inventory differs')
        for filename, identity in metadata['files'].items():
            path = target/filename
            require(path.is_file() and not path.is_symlink() and path.stat().st_size == identity['bytes'] and
                    sha(path)==identity['sha256'], 'source archive differs from authenticated Sources')
        return metadata
    except BaseException:
        shutil.rmtree(target)
        raise


def retain_oval(target, run, work, env):
    # Canonical's public machine-readable CVE feed is retained raw, not
    # interpreted as a complete/admitted scan. TLS provenance, not a package
    # archive signature; the independent reviewer evaluates its applicability.
    maximum = 64*1024*1024
    status = run(['/usr/bin/curl','--disable','--fail','--silent','--show-error','--proto','=https',
         '--connect-timeout','15','--max-time','90','--max-filesize',str(maximum),
         '--output',str(target),'--write-out','%{http_code}',OVAL],work,env,timeout=100)
    require(status.strip()=='200','Ubuntu CVE feed HTTP response differs')
    require(0<target.stat().st_size<=maximum and not target.is_symlink(), 'invalid Ubuntu CVE feed')
    with target.open('rb') as stream:
        require(stream.read(3)==b'BZh','invalid Ubuntu CVE feed format')
    return {'url':OVAL, 'sha256':sha(target),'bytes':target.stat().st_size,
            'retrieved_at':dt.datetime.now(dt.timezone.utc).isoformat(), 'applicability':'not-reviewed'}
