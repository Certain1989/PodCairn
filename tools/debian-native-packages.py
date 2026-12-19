#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Acquire exact planned Debian archives, without installation or execution.

Reproduce the supplied plan against freshly checked signed indexes and use
APT's download-only operation with explicit package versions. The output is
acquisition evidence, never a qualified root or release input.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import resource
import runpy
import shutil
import stat
import subprocess
import tarfile
import tempfile
from urllib.parse import quote

P = runpy.run_path(str(Path(__file__).with_name('debian-native-plan.py')))
I = P['I']
require = P['require']
MAX_BYTES = 512*1024*1024
MAX_PACKAGES = 1024


def selected(plan):
    groups, unique = {}, {}
    require(set(plan['architectures']) == set(I['ARCHES']), 'incomplete package plan')
    for arch, profiles in plan['architectures'].items():
        require(set(profiles) == {'build','recipient'}, 'incomplete package profiles')
        packages = {}
        for profile in profiles.values():
            for row in profile['packages']:
                name, digest = row['name'], row['sha256']
                require(P['D']['NAME'].fullmatch(name) and P['D']['VERSION'].fullmatch(row['version']) and
                        P['D']['HEX'].fullmatch(digest) and row['architecture'] in (arch,'all') and
                        type(row['bytes']) is int and 0 < row['bytes'] <= MAX_BYTES,
                        'invalid package identity')
                if name in packages:
                    require(packages[name] == row, 'conflicting profile package selection')
                packages[name] = row
                identity = {k: row[k] for k in ('name','version','architecture','source','source_version','sha256','bytes')}
                if digest in unique:
                    require(unique[digest] == identity, 'digest has conflicting package identity')
                unique[digest] = identity
        require(packages, 'empty architecture package set')
        groups[arch] = packages
    require(0 < len(unique) <= MAX_PACKAGES and sum(r['bytes'] for r in unique.values()) <= MAX_BYTES,
            'combined package acquisition exceeds limit')
    return groups, unique


def verify_downloads(directory, expected):
    found = {}
    for path in directory.iterdir():
        meta = path.lstat()
        require(path.suffix == '.deb' and stat.S_ISREG(meta.st_mode) and meta.st_nlink == 1 and
                0 < meta.st_size <= MAX_BYTES, 'unexpected downloaded package file')
        with path.open('rb') as stream:
            digest = hashlib.file_digest(stream,'sha256').hexdigest()
        require(digest in expected and digest not in found and meta.st_size == expected[digest]['bytes'],
                'unexpected, duplicate or corrupted downloaded package')
        found[digest] = path
    require(found.keys() == expected.keys(), 'incomplete downloaded package bytes')
    return found


def download(config, directory, rows):
    require(os.geteuid() != 0, 'package acquisition must be nonprivileged')
    # apt-get download fetches the named archives without installing them.
    # The private config supplies only the exact signed snapshot lists.
    args = [str(P['APT']), '-qq', 'download', *(row['name']+'='+row['version'] for row in rows)]
    result = subprocess.run(args,cwd=directory,
                            env={'PATH':'/usr/bin:/bin','LC_ALL':'C','APT_CONFIG':str(config)},
                            capture_output=True,timeout=300)
    require(len(result.stdout) <= P['MAX_PLAN'] and len(result.stderr) <= P['MAX_PLAN'], 'oversized package acquisition log')
    require(result.returncode == 0, 'APT archive acquisition failed: '+result.stderr.decode('utf-8',errors='replace')[-2000:])


def uapi_members(tar_path):
    """Inventory authenticated package data without extracting or following links."""
    result, total = {}, 0
    with tarfile.open(tar_path, mode='r:') as tar:
        for member in tar:
            name = member.name.removeprefix('./')
            if name in ('', '.') and member.isdir():
                continue
            require(len(result) < 10000 and name == str(PurePosixPath(name)) and
                    not name.startswith('/') and '..' not in PurePosixPath(name).parts and
                    re.fullmatch(r'[A-Za-z0-9_+./-]{1,1024}', name) and name not in result,
                    'invalid or duplicate UAPI package member')
            row = {'path': '/' + name, 'mode': member.mode}
            if member.isdir():
                row['type'] = 'directory'
            elif member.issym():
                require(re.fullmatch(r'[A-Za-z0-9_+./-]{1,1024}', member.linkname), 'invalid UAPI symlink')
                row.update(type='symlink', target=member.linkname)
            else:
                require(member.isfile() and 0 <= member.size <= 16*1024*1024,
                        'unexpected UAPI package member type or size')
                total += member.size
                require(total <= 128*1024*1024, 'UAPI package data exceeds limit')
                with tar.extractfile(member) as data:
                    row.update(type='file', bytes=member.size,
                               sha256=hashlib.file_digest(data,'sha256').hexdigest())
            result[name] = row
    require(result,'empty UAPI package inventory')
    return [result[k] for k in sorted(result)]


def inspect_uapi(path, identity, work):
    # The signed .deb is data. dpkg-deb reads metadata and the data tar stream;
    # it does not install the package, run scripts or execute target binaries.
    env = {'PATH':'/usr/bin:/bin','LC_ALL':'C'}
    for key, field in (('name','Package'),('architecture','Architecture'),('version','Version')):
        actual = subprocess.check_output(['/usr/bin/dpkg-deb','-f',str(path),field],env=env,timeout=10).decode().strip()
        require(actual == identity[key], 'UAPI archive control identity mismatch')
    tar_path = work/'uapi-data.tar'
    def limit_file():
        resource.setrlimit(resource.RLIMIT_FSIZE,(128*1024*1024,128*1024*1024))
    with tar_path.open('xb') as out:
        subprocess.run(['/usr/bin/dpkg-deb','--fsys-tarfile',str(path)],stdout=out,env=env,
                       check=True,timeout=30,preexec_fn=limit_file)
    entries = uapi_members(tar_path)
    return {'package':identity,'entries':entries,'scope':'package-data-only','installation':'not-run'}


def local_mirror(spec, verified, groups, actual, root):
    """Use the original signed repository layout, not a locally trusted index.

    This is a private sparse mirror of the exact acquisition. Do not generate
    or sign new package metadata, follow archive links, or use a network URI.
    """
    root.mkdir(mode=0o700)
    files = {}
    def copy(relative, path, digest, size):
        require(isinstance(relative,str) and not relative.startswith('/') and
                all(x not in ('','.','..') for x in relative.split('/')) and
                re.fullmatch(r'[A-Za-z0-9+._/~-]+',relative),'invalid offline mirror path')
        target = root/relative
        if relative in files:
            require(files[relative] == (digest,size),'conflicting offline mirror member')
            return
        meta=path.lstat()
        require(stat.S_ISREG(meta.st_mode) and meta.st_nlink==1 and meta.st_size==size,
                'invalid offline mirror input')
        target.parent.mkdir(parents=True,exist_ok=True)
        with path.open('rb') as src,target.open('xb') as dest:
            shutil.copyfileobj(src,dest,P['MAX_PLAN'])
        with target.open('rb') as stream:
            require(target.stat().st_size==size and hashlib.file_digest(stream,'sha256').hexdigest()==digest,
                    'offline mirror bytes differ from authenticated input')
        files[relative]=(digest,size)
    for suite, release in spec['releases'].items():
        prefix=P['prefix_for'](spec,I['SUITES'][suite]).lstrip('/')+'dists/'+suite+'/'
        signed=verified/suite/'InRelease'
        copy(prefix+'InRelease',signed,release['sha256'],signed.stat().st_size)
        for path,identity in release['indexes'].items():
            copy(prefix+path,verified/suite/path,identity['sha256'],identity['bytes'])
    keyring = verified/'keyring.gpg'
    receipt = verified/'receipt.json'
    if receipt.exists():
        require(keyring.is_file() and not keyring.is_symlink() and receipt.is_file() and not receipt.is_symlink(),
                'incomplete authenticated mirror identity')
        ring_bytes=P['checked'](keyring,P['MAX_PLAN'],spec['keyring']['sha256'])
        receipt_bytes=P['checked'](receipt,P['MAX_PLAN'])
        copy('archive-keyring.gpg',keyring,I['sha'](ring_bytes),len(ring_bytes))
        copy('receipt.json',receipt,I['sha'](receipt_bytes),len(receipt_bytes))
    for rows in groups.values():
        for row in rows.values():
            path=row['archive_path']; require(path.startswith('/archive/'),'invalid selected archive path')
            prefix=next((P['prefix_for'](spec,I['SUITES'][s]) for s in spec['releases']
                         if path.startswith(P['prefix_for'](spec,I['SUITES'][s]))),None)
            require(prefix is not None and path[len(prefix):] in row['filenames'],'offline archive outside signed selection')
            copy(path.lstrip('/'),actual[row['sha256']],row['sha256'],row['bytes'])
    # APT acquires files as _apt even when its caller is root. The bind mount
    # is read-only in the package container; make authenticated public inputs
    # traversable/readable without making their bytes writable.
    for path in root.rglob('*'):
        if path.is_dir():
            path.chmod(0o555)
        else:
            path.chmod(0o444)
    root.chmod(0o555)
    return files


def prepare_offline(spec,verified,mirror,state,arch):
    state.mkdir()
    # Start with no seeded lists or cached package metadata.
    config,_=P['prepare_apt'](spec,verified,state,arch,seed=False)
    (state/'lists/partial').mkdir()
    sources=[]
    for suite,archive in I['SUITES'].items():
        path=mirror/P['prefix_for'](spec,archive).lstrip('/')
        uri='file:'+quote(str(path),safe='/')
        sources.append(f'Types: deb\nURIs: {uri}\nSuites: {suite}\nComponents: main\n'
                       f'Architectures: {arch}\nSigned-By: {verified/"keyring.gpg"}\n'
                       'Check-Valid-Until: no\nBy-Hash: no\n')
    (state/'snapshot.sources').write_text('\n'.join(sources))
    with config.open('a') as out:
        out.write('Acquire::Languages "none";\nAcquire::PDiffs "false";\n'
                  'Acquire::IndexTargets::deb::DEP-11::DefaultEnabled "false";\n'
                  'APT::Update::Error-Mode "any";\n')
    env={'PATH':'/usr/bin:/bin','LC_ALL':'C','APT_CONFIG':str(config)}
    updated=subprocess.run([str(P['APT']),'-qq','update'],env=env,cwd=state,capture_output=True,timeout=120)
    require(updated.returncode==0 and len(updated.stdout)+len(updated.stderr)<=P['MAX_PLAN'],
            'offline signed APT update failed: '+updated.stderr.decode('utf-8',errors='replace')[-1000:])
    signed=[I['sha'](p.read_bytes()) for p in (state/'lists').glob('*_InRelease')]
    require(sorted(signed)==sorted(r['sha256'] for r in spec['releases'].values()),
            'offline APT Release inventory differs from lock')
    return config


def offline_replay(spec, verified, groups, actual, work):
    """Re-authenticate the sparse mirror with APT, then download only.

    No native root or package scripts are executed. This checks that the
    verified inputs can be consumed without reaching a remote repository.
    """
    mirror=work/'mirror'; files=local_mirror(spec,verified,groups,actual,mirror)
    outcomes={}
    for arch,rows in groups.items():
        state=work/('offline-'+arch)
        config=prepare_offline(spec,verified,mirror,state,arch)
        dest=state/'download';dest.mkdir()
        download(config,dest,sorted(rows.values(),key=lambda p:p['name']))
        checked=verify_downloads(dest,{r['sha256']:r for r in rows.values()})
        outcomes[arch]={'packages':len(checked),'bytes':sum(r['bytes'] for r in rows.values()),
                        'sha256':sorted(checked)}
        shutil.rmtree(dest)
    return {'kind':'file-only-signed-apt-replay','installation':'not-run',
            'mirror_files':len(files),'mirror_bytes':sum(size for _,size in files.values()),
            'architectures':outcomes}


def acquire(plan, raw, configs, expected_plan, output, *, fetch=download, verified=None, spec=None):
    require(raw == P['checked'](expected_plan,4*P['MAX_PLAN']), 'recomputed package plan differs from expected bytes')
    groups, unique = selected(plan)
    require((verified is None)==(spec is None),'incomplete offline acquisition context')
    output.mkdir(mode=0o700)
    try:
        offline = None
        acquired = set()
        with tempfile.TemporaryDirectory(prefix='native-archives-') as temp:
            work = Path(temp)
            packages = work/'packages'; packages.mkdir(mode=0o700)
            for arch in I['ARCHES']:
                needed = {r['sha256']:r for r in groups[arch].values() if r['sha256'] not in acquired}
                if not needed:
                    continue
                dest = work/arch; dest.mkdir(mode=0o700)
                fetch(configs[arch],dest,sorted(needed.values(),key=lambda r:r['name']))
                for digest, path in verify_downloads(dest,needed).items():
                    # No overwrites; the same digest is acquired only once.
                    target = packages/(digest+'.deb')
                    with path.open('rb') as src,target.open('xb') as dst:
                        shutil.copyfileobj(src,dst,P['MAX_PLAN'])
                    acquired.add(digest)
                print(f'{arch}: verified {len(needed)} downloaded package archives',flush=True)
            require(acquired == set(unique), 'combined archive inventory incomplete')
            actual = verify_downloads(packages,unique)
            require(all(p.name == digest+'.deb' for digest,p in actual.items()),'noncanonical archive name')
            if verified is not None:
                offline=offline_replay(spec,verified,groups,actual,work)
            kernel = [r for r in unique.values() if r['source']=='linux']
            if kernel:
                require(len(kernel)==1 and kernel[0]['name']=='linux-libc-dev', 'unexpected Linux source binary inventory')
                uapi = inspect_uapi(actual[kernel[0]['sha256']],kernel[0],work)
                with (output/'uapi-package.json').open('x') as out:
                    json.dump(uapi,out,sort_keys=True,indent=2); out.write('\n')
        # Export only bounded metadata, never the acquired executables or a
        # reusable package cache. A subsequent admitted build must reacquire.
        context = {k:plan[k] for k in ('revision','tree','run_id','run_attempt')}
        receipt = {**context,'kind':'authenticated-package-acquisition','admission':'not-qualified',
                   'execution':'not-run','plan_sha256':I['sha'](raw),
                   'packages':[unique[k] for k in sorted(unique)],
                   'total_bytes':sum(r['bytes'] for r in unique.values())}
        if offline is not None:
            receipt['offline_replay']=offline
        with (output/'receipt.json').open('x') as out:
            json.dump(receipt,out,sort_keys=True,indent=2); out.write('\n')
        return receipt
    except BaseException:
        shutil.rmtree(output)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('indexes',type=Path); parser.add_argument('expected_plan',type=Path); parser.add_argument('output',type=Path)
    for key in ('revision','tree','run_id','run_attempt'):
        parser.add_argument(key)
    args = parser.parse_args()
    context = {k:getattr(args,k) for k in ('revision','tree','run_id','run_attempt')}
    require(not args.output.exists(), 'package output already exists')
    with tempfile.TemporaryDirectory(prefix='native-plan-check-') as temp:
        P['plan'](args.indexes,Path(temp)/'recomputed.json',context,
                  after_plan=lambda plan,raw,configs,verified,spec: acquire(plan,raw,configs,args.expected_plan,args.output,verified=verified,spec=spec))


if __name__ == '__main__':
    main()
