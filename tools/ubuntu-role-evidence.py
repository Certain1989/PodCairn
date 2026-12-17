#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Retain authenticated Ubuntu index and source evidence for read-only role review.

APT remains the solver and authentication transport. Recompressed APT lists are
checked against the *uncompressed* signed SHA256 entries before retention.
This is not a scanner, role admission, package installation or loader test.
"""
import datetime as dt
import email.utils
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import resource
import shutil
import subprocess
import tempfile
from urllib.parse import urlencode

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


# Publishing history is a locator, not a trust anchor. Only APT and the
# independently checked signed package indexes authenticate package bytes.
PUBLICATION_API = 'https://api.launchpad.net/1.0/ubuntu/+archive/primary'
PUBLICATION_LIMIT = 1024 * 1024
HISTORY_REQUEST_LIMIT = 32
HISTORY_SNAPSHOT_LIMIT = 2
SNAPSHOT_START = dt.datetime(2023, 3, 1, tzinfo=dt.timezone.utc)


def publication_time(value):
    require(type(value) is str and len(value) <= 40 and re.fullmatch(
        r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,6})?(?:Z|\+00:00)', value),
        'invalid publication time')
    return dt.datetime.fromisoformat(value.replace('Z', '+00:00'))


def publication_query(installed, arch):
    name, version = installed['package'], installed['version']
    require(arch in ('amd64', 'arm64') and installed['architecture'] in (arch, 'all') and
            re.fullmatch(r'[a-z0-9][a-z0-9+.-]{0,127}', name) and
            re.fullmatch(r'[0-9][A-Za-z0-9.+:~\-]{0,127}', version), 'invalid historical package identity')
    return PUBLICATION_API+'?'+urlencode({'ws.op':'getPublishedBinaries',
        'binary_name':name, 'version':version, 'exact_match':'true',
        'distro_arch_series':f'https://api.launchpad.net/1.0/ubuntu/noble/{arch}', 'ws.size':32})


def publication_windows(raw, installed, arch, now):
    """Strictly bounded, exact primary-archive version/location candidates."""
    publication_query(installed, arch)
    require(type(raw) is str and 0 < len(raw.encode('utf-8')) <= PUBLICATION_LIMIT,
            'invalid publishing history size')
    def unique(pairs):
        result = dict(pairs)
        require(len(result)==len(pairs), 'duplicate publishing history field')
        return result
    data = json.loads(raw, object_pairs_hook=unique)
    require(type(data) is dict and type(data.get('entries')) is list and
            type(data.get('total_size')) is int and data['total_size']==len(data['entries'])<=32 and
            not data.get('next_collection_link'), 'incomplete or excessive publishing history')
    windows = []
    for row in data['entries']:
        require(type(row) is dict and row.get('archive_link')==PUBLICATION_API and
                row.get('distro_arch_series_link')==f'https://api.launchpad.net/1.0/ubuntu/noble/{arch}' and
                row.get('binary_package_name')==installed['package'] and
                row.get('binary_package_version')==installed['version'] and
                row.get('source_package_name')==installed['source'] and
                row.get('source_package_version')==installed['source_version'], 'foreign publishing history identity')
        require(type(row.get('architecture_specific')) is bool and
                row['architecture_specific']==(installed['architecture']!='all'), 'foreign publication architecture')
        pocket = {'Release':'noble','Updates':'noble-updates','Security':'noble-security'}.get(row.get('pocket'))
        if pocket is None or row.get('component_name') not in ('main','universe') or row.get('status') not in ('Published','Superseded','Deleted','Obsolete'):
            continue
        start = publication_time(row['date_published'])
        ends = [publication_time(row[key]) for key in ('date_superseded','date_removed') if row.get(key) is not None]
        if row['status']!='Published' and not ends:
            continue
        end = min([now,*ends])
        start = max(start, SNAPSHOT_START)
        # Never choose the publication or supersession second itself. APT
        # must still locate the version in the signed snapshot's actual index.
        start = start.replace(microsecond=0)+dt.timedelta(seconds=1)
        end = end.replace(microsecond=0)-dt.timedelta(seconds=1)
        if start<=end:
            windows.append({'pocket':pocket,'component':row['component_name'],
                'first':start.isoformat(),'last':end.isoformat()})
    return sorted(windows,key=lambda x:(x['first'],x['last'],x['pocket'],x['component']))


def snapshot_plan(histories):
    """Choose at most two dates that cover the most remaining exact versions.

    Use a point inside overlapping publication intervals, not a runner image
    date. Uncovered versions remain explicit evidence gaps.
    """
    pending = {name:[(publication_time(r['first']), publication_time(r['last'])) for r in rows]
               for name,rows in histories.items() if rows}
    result=[]
    for _ in range(HISTORY_SNAPSHOT_LIMIT):
        points={last for rows in pending.values() for _,last in rows}
        if not points:
            break
        def covered(point):
            return {name for name,rows in pending.items() if any(a<=point<=b for a,b in rows)}
        point=max(points,key=lambda x:(len(covered(x)),x))
        names=sorted(covered(point))
        # Prefer the latest common supported instant, already strictly
        # inside each publication window. An unnecessarily old selection
        # can fail signed index expiry even if a later one would qualify.
        locations={name:next(r for r in histories[name] if publication_time(r['first'])<=point<=publication_time(r['last'])) for name in names}
        pockets=sorted({r['pocket'] for r in locations.values()})
        components=['main','universe'] if any(r['component']=='universe' for r in locations.values()) else ['main']
        result.append({'snapshot':point.strftime('%Y%m%dT%H%M%SZ'),'packages':names,
                       'pockets':pockets,'components':components})
        for name in names:
            pending.pop(name)
    return result


def historical_plan(records, names, arch, work, env, run, now):
    requested=[name for name in sorted(set(names)) if records[name]['status']=='unavailable']
    histories={}; observations={}
    for index,name in enumerate(requested):
        if index>=HISTORY_REQUEST_LIMIT:
            observations[name]={'status':'request-limit'}
            continue
        try:
            installed=records[name]['installed']
            raw=run(['/usr/bin/curl','--disable','--fail','--silent','--show-error','--proto','=https',
                '--connect-timeout','5','--max-time','10','--max-filesize',str(PUBLICATION_LIMIT),
                publication_query(installed,arch)],work,env,timeout=12)
            windows=publication_windows(raw,installed,arch,now)
            histories[name]=windows
            observations[name]={'status':'observed' if windows else 'no-supported-window',
                'sha256':hashlib.sha256(raw.encode('utf-8')).hexdigest(),'windows':windows}
        except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
            # Never include raw network responses or subprocess command strings.
            observations[name]={'status':'unavailable','error':type(exc).__name__,
                'reason':getattr(exc,'reason','publication-query-or-identity-failed')}
    return {'status':'planned-not-admitted','queried_at':now.isoformat(),
            'publications':observations,'plan':snapshot_plan(histories)}


class HistoricalEvidenceError(ValueError):
    def __init__(self, reason):
        super().__init__(reason)
        self.reason=reason


def historical_release(clear, stamp, now):
    """Verify historical signed dates separately; never waive Valid-Until."""
    fields={}
    for line in clear.decode('utf-8',errors='strict').splitlines():
        if line.startswith((' ','\t')) or not line:
            continue
        key,sep,value=line.partition(':')
        require(sep and key not in fields,'duplicate or invalid historical Release field')
        fields[key]=value.strip()
    require(re.fullmatch(r'20[0-9]{6}T[0-9]{6}Z',stamp),'invalid historical timestamp')
    selected=dt.datetime.strptime(stamp,'%Y%m%dT%H%M%SZ').replace(tzinfo=dt.timezone.utc)
    require('Date' in fields,'missing historical Release date')
    date=email.utils.parsedate_to_datetime(fields['Date'])
    if date.tzinfo is None or not date<=selected<=now:
        raise HistoricalEvidenceError('historical-release-date-mismatch')
    valid_until=None
    if 'Valid-Until' in fields:
        valid_until=email.utils.parsedate_to_datetime(fields['Valid-Until'])
        if valid_until.tzinfo is None or not date<=valid_until or now>valid_until:
            raise HistoricalEvidenceError('historical-release-expired')
    return {'date':date.isoformat(),'valid_until':valid_until.isoformat() if valid_until is not None else None}


def snapshot_index_origins(raw, stamp, arch, pockets):
    """Reject native APT silently ignoring a snapshot request."""
    require(arch in ('amd64','arm64') and re.fullmatch(r'20[0-9]{6}T[0-9]{6}Z',stamp),
            'invalid snapshot selection')
    base={'amd64':'https://snapshot.ubuntu.com/ubuntu/',
          'arm64':'https://snapshot.ports.ubuntu.com/ubuntu-ports/'}[arch]+stamp+'/dists/'
    rows=raw.splitlines()
    require(0<len(rows)<=128,'invalid snapshot index target inventory')
    observed=set()
    for row in rows:
        if not row.startswith(base):
            raise HistoricalEvidenceError('snapshot-origin-unverified')
        suite,sep,relative=row[len(base):].partition('/')
        require(sep and suite in pockets and re.fullmatch(r'[A-Za-z0-9_.+/-]+',relative) and
                all(x not in ('','.','..') for x in relative.split('/')),'unexpected snapshot index target')
        observed.add(suite)
    require(observed==set(pockets),'incomplete snapshot index targets')
    return base.removesuffix('/dists/')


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
