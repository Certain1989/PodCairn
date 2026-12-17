#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Offline APT package selection from a privately copied, verified Debian snapshot.

This is acquisition planning, not a bootstrap implementation or admission.
No packages are installed or executed. APT is the dependency solver; SHA256
and source identities come from the authenticated indexes, not APT stdout.
"""
import argparse
import gzip
import hashlib
import json
import lzma
from pathlib import Path
import re
import runpy
import shutil
import stat
import subprocess
import tempfile
from urllib.parse import unquote, urlsplit

HERE = Path(__file__).resolve().parent
N = runpy.run_path(str(HERE/'debian-native-indexes.py'))
I = N['INPUT']
D = runpy.run_path(str(HERE/'debian-inventory.py'))
require = I['require']
MAX_INDEX = 256*1024*1024
MAX_PLAN = 1024*1024
MAX_DOWNLOAD = 1024*1024*1024
APT = Path('/usr/bin/apt-get')


def checked(path, limit, digest=None, size=None):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and 0 < info.st_size <= limit, 'invalid metadata file')
    with path.open('rb') as stream:
        data = stream.read(limit+1)
    require(len(data) == info.st_size and (size is None or len(data) == size)
            and (digest is None or I['sha'](data) == digest), 'metadata identity mismatch')
    return data


def unique(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, 'duplicate receipt key')
        result[key] = value
    return result


def authenticate(indexes, work, context, lock=N['LOCK'], keyring=N['KEYRING']):
    require(set(context) == {'revision','tree','run_id','run_attempt'} and
            all(re.fullmatch(r'[a-f0-9]{40}',context[k]) for k in ('revision','tree')) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}',context[k]) for k in ('run_id','run_attempt')),
            'invalid planning context')
    spec, _, _, _ = I['frozen_context'](lock,'amd64')
    ring = checked(keyring,MAX_PLAN,spec['keyring']['sha256'])
    require(checked(indexes/'archive-keyring.gpg',MAX_PLAN) == ring, 'artifact keyring mismatch')
    (work/'keyring.gpg').write_bytes(ring)
    home = work/'gnupg'; home.mkdir(mode=0o700)
    expected = {**context,'architectures':list(I['ARCHES']),'kind':'authenticated-index-acquisition',
                'admission':'not-qualified','execution':'not-run','keyring':spec['keyring']['sha256'],
                'cutoff':spec['cutoff'],'releases':{}}
    for suite,archive in I['SUITES'].items():
        release = spec['releases'][suite]
        dest = work/suite; dest.mkdir()
        signed = dest/'InRelease'
        signed.write_bytes(checked(indexes/suite/'InRelease',2*MAX_PLAN,release['sha256']))
        actual = I['verify_release'](signed,work/'keyring.gpg',home,suite,spec['imports'][archive])
        require(actual == {k:release[k] for k in ('date','indexes')},'signed descriptors differ from lock')
        for path,identity in actual['indexes'].items():
            target = dest/path; target.parent.mkdir(parents=True,exist_ok=True)
            target.write_bytes(checked(indexes/suite/path,MAX_INDEX,identity['sha256'],identity['bytes']))
        expected['releases'][suite] = {'sha256':release['sha256'],'indexes':actual['indexes']}
    receipt = checked(indexes/'receipt.json',MAX_PLAN)
    require(json.loads(receipt, object_pairs_hook=unique) == expected,'acquisition receipt differs from expected context')
    return spec,I['sha'](receipt)


def decompress(source,target):
    opener = {'.xz':lzma.open,'.gz':gzip.open}.get(source.suffix,open)
    count = 0
    with opener(source,'rb') as src,target.open('xb') as dest:
        while chunk := src.read(MAX_PLAN):
            count += len(chunk)
            require(count <= MAX_INDEX,'decoded index exceeds limit')
            dest.write(chunk)
    require(count > 0,'empty decoded index')


def paragraphs(path):
    with path.open(encoding='utf-8') as stream:
        lines,size = [],0
        for line in stream:
            if line == '\n':
                if lines:
                    yield ''.join(lines)
                    lines,size = [],0
            else:
                size += len(line)
                require(size <= MAX_PLAN,'oversized package stanza')
                lines.append(line)
        if lines:
            yield ''.join(lines)


def field(stanza,name):
    match = re.search(r'^'+re.escape(name)+r': ([^\r\n]+)$',stanza,re.MULTILINE)
    return match[1] if match else None


def roots(base,arch,profile):
    # Debian minbase: required and essential packages plus apt. Use the same
    # existing compiler/recipient roots as the previous provisioning recipe.
    result = {field(s,'Package') for s in paragraphs(base)
              if field(s,'Essential') == 'yes' or field(s,'Priority') == 'required'} | {'apt'}
    extra = subprocess.check_output(['/bin/bash','-c','source "$1"; package_roots native "$2" "$3"',
                                     'package-roots',str(HERE/'debian-provision.sh'),arch,profile],
                                    env={'PATH':'/usr/bin:/bin','LC_ALL':'C'},text=True,timeout=5)
    result.update(extra.splitlines())
    require(0 < len(result) <= 128 and all(x and D['NAME'].fullmatch(x) for x in result),'invalid roots')
    return sorted(result)


def prepare_apt(spec,verified,work,arch,*,seed=True):
    for directory in ('lists','cache','cache/archives','empty'):
        (work/directory).mkdir()
    (work/'status').touch()
    sources,binaries = [],{}
    for suite,archive in I['SUITES'].items():
        base = f'{I["SNAPSHOT"]}{archive}/{spec["imports"][archive]}/'
        sources.append(f'Types: deb\nURIs: {base}\nSuites: {suite}\nComponents: main\n'
                       f'Architectures: {arch}\nSigned-By: {verified/"keyring.gpg"}\nCheck-Valid-Until: no\n')
        if seed:
            prefix = f'snapshot.debian.org_archive_{archive}_{spec["imports"][archive]}_dists_{suite}_'
            shutil.copyfile(verified/suite/'InRelease',work/'lists'/(prefix+'InRelease'))
            path = next(x for x in spec['releases'][suite]['indexes'] if x.startswith(f'main/binary-{arch}/'))
            dest = work/'lists'/(prefix+f'main_binary-{arch}_Packages')
            decompress(verified/suite/path,dest)
            binaries[suite] = dest
    (work/'snapshot.sources').write_text('\n'.join(sources))
    config = work/'apt.conf'
    # Read APT_CONFIG first, suppress system configuration, hooks, host dpkg
    # status/preferences and environment. Uncompressed indexes and private
    # caches avoid repeatedly decompressing the full archive in the solver.
    config.write_text(f'''Dir::Etc::parts "{work/'empty'}";
Dir::Etc::main "/dev/null";
Dir::Etc::sourcelist "{work/'snapshot.sources'}";
Dir::Etc::sourceparts "{work/'empty'}";
Dir::Etc::preferences "/dev/null";
Dir::Etc::preferencesparts "{work/'empty'}";
Dir::State::lists "{work/'lists'}";
Dir::State::status "{work/'status'}";
Dir::State::extended_states "{work/'extended'}";
Dir::Cache "{work/'cache'}";
Dir::Cache::archives "{work/'cache/archives'}";
Dir::Cache::pkgcache "{work/'cache/pkgcache.bin'}";
Dir::Cache::srcpkgcache "{work/'cache/srcpkgcache.bin'}";
APT::Architecture "{arch}";
APT::Architectures {{ "{arch}"; }};
APT::Install-Recommends "false";
APT::Install-Suggests "false";
APT::Get::AllowUnauthenticated "false";
Acquire::AllowInsecureRepositories "false";
Acquire::AllowDowngradeToInsecureRepositories "false";
Acquire::https::Verify-Peer "true";
Acquire::https::Verify-Host "true";
Acquire::https::Timeout "30";
Acquire::Retries "1";
''')
    return config,binaries


def prefix_for(spec,archive):
    return f'/archive/{archive}/{spec["imports"][archive]}/'


def parse_plan(text,spec):
    selected,total = {},0
    for line in text.splitlines():
        m = re.fullmatch(r"'([^']+)' ([A-Za-z0-9+.%~_-]+\.deb) ([0-9]+)(?: [A-Za-z0-9:-]*)?",line)
        require(m,'unexpected APT print-only output')
        url = urlsplit(m[1])
        require(url.scheme == 'https' and url.netloc == 'snapshot.debian.org' and not url.query and not url.fragment,
                'unexpected package origin')
        path = unquote(url.path,errors='strict')
        prefix = next((p for p in {prefix_for(spec,a) for a in I['SUITES'].values()} if path.startswith(p)),None)
        require(prefix is not None,'package outside pinned import')
        filename = path[len(prefix):]
        require(filename.startswith(('pool/main/','pool/updates/main/')) and
                re.fullmatch(r'[A-Za-z0-9+._/~-]+\.deb',filename) and
                all(x not in ('','.','..') for x in filename.split('/')),'invalid package path')
        size = int(m[3]); key = prefix,filename
        require(key not in selected and 0 < size <= MAX_DOWNLOAD,'duplicate or invalid package plan entry')
        selected[key] = size; total += size
        require(len(selected) <= 1024 and total <= MAX_DOWNLOAD,'package closure exceeds limit')
    require(selected,'empty package closure')
    return selected


def bind_binaries(selected,spec,binaries,arch,requested):
    found = {}
    for suite,path in binaries.items():
        prefix = prefix_for(spec,I['SUITES'][suite])
        for stanza in paragraphs(path):
            key = prefix,field(stanza,'Filename')
            if key not in selected:
                continue
            items = D['binary_records'](stanza)
            require(len(items) == 1,'invalid selected binary stanza')
            (name,architecture,version),item = next(iter(items.items()))
            require(D['NAME'].fullmatch(name) and D['VERSION'].fullmatch(version) and architecture in (arch,'all')
                    and item['bytes'] == selected[key],'selected binary architecture or size mismatch')
            record = {'name':name,'architecture':architecture,'version':version,'archive_path':prefix+key[1],**item}
            if key in found:
                require(found[key] == record,'conflicting signed package identity')
            found[key] = record
    require(found.keys() == selected.keys(),'APT selection absent from signed index')
    packages = sorted(found.values(),key=lambda p:p['name'])
    names = {p['name'] for p in packages}
    require(len(names) == len(packages) and set(requested) <= names,'duplicate package name or omitted root')
    return packages


def bind_sources(packages,source_indexes,spec):
    wanted = {(p['source'],p['source_version']) for p in packages}
    found = {}
    for suite,path in source_indexes.items():
        prefix = prefix_for(spec,I['SUITES'][suite])
        for stanza in paragraphs(path):
            key = field(stanza,'Package'),field(stanza,'Version')
            if key not in wanted:
                continue
            items = D['source_records'](stanza)
            require(items.keys() == {key},'invalid selected source stanza')
            item = items[key]
            item['archive_paths'] = [prefix+d for d in item['directories']]
            if key in found:
                require(found[key]['files'] == item['files'],'conflicting signed source identity')
                item['directories'] = sorted(set(found[key]['directories']+item['directories']))
                item['archive_paths'] = sorted(set(found[key]['archive_paths']+item['archive_paths']))
            found[key] = item
    require(found.keys() == wanted,'selected package source absent from signed index')
    return [{'name':k[0],'version':k[1],**v} for k,v in sorted(found.items())]


def resolve(config,requested,spec,binaries,arch):
    env = {'PATH':'/usr/bin:/bin','LC_ALL':'C','APT_CONFIG':str(config)}
    # Print only, never update, download or install; no target code or dpkg.
    result = subprocess.run([str(APT),'-qq','--print-uris','--download-only','--yes',
                             '--no-install-recommends','--no-remove','install',*requested],
                            env=env,cwd=config.parent,capture_output=True,timeout=120)
    require(len(result.stdout) <= MAX_PLAN and len(result.stderr) <= MAX_PLAN,'oversized APT output')
    require(result.returncode == 0, 'APT print-only selection failed: '+result.stderr.decode('utf-8',errors='replace')[-2000:])
    return bind_binaries(parse_plan(result.stdout.decode('utf-8'),spec),spec,binaries,arch,requested)


def plan(indexes,output,context, *, after_plan=None):
    require(not output.exists(),'output already exists')
    with tempfile.TemporaryDirectory(prefix='native-plan-') as temp:
        work = Path(temp); verified = work/'verified'; verified.mkdir(mode=0o700)
        spec,receipt_hash = authenticate(indexes,verified,context)
        source_indexes = {}
        for suite,release in spec['releases'].items():
            path = next(x for x in release['indexes'] if x.startswith('main/source/'))
            dest = work/(suite+'-Sources'); decompress(verified/suite/path,dest); source_indexes[suite] = dest
        with APT.open('rb') as solver:
            solver_hash = hashlib.file_digest(solver,'sha256').hexdigest()
        result = {**context,'kind':'authenticated-package-plan','admission':'not-qualified','execution':'not-run',
                  'index_receipt_sha256':receipt_hash,'lock_sha256':I['sha'](N['LOCK'].read_bytes()),
                  'solver':{'version':subprocess.check_output([str(APT),'--version'],text=True,timeout=5).splitlines()[0],
                            'sha256':solver_hash},'architectures':{}}
        configs = {}
        for arch in I['ARCHES']:
            state = work/arch; state.mkdir()
            config,binaries = prepare_apt(spec,verified,state,arch)
            configs[arch] = config
            profiles = {}
            for profile in ('build','recipient'):
                requested = roots(binaries['trixie'],arch,profile)
                packages = resolve(config,requested,spec,binaries,arch)
                profiles[profile] = {'roots':requested,'packages':packages,'sources':bind_sources(packages,source_indexes,spec)}
                print(f'{arch} {profile}: {len(packages)} planned packages',flush=True)
            result['architectures'][arch] = profiles
        # All profiles must succeed; a partial plan is not publishable.
        raw = (json.dumps(result,sort_keys=True,indent=2)+'\n').encode('utf-8')
        require(len(raw) <= 4*MAX_PLAN,'package plan receipt exceeds limit')
        with output.open('xb') as out:
            out.write(raw)
        if after_plan is not None:
            after_plan(result, raw, configs, verified, spec)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('indexes',type=Path); parser.add_argument('output',type=Path)
    for key in ('revision','tree','run_id','run_attempt'):
        parser.add_argument(key)
    args = parser.parse_args()
    plan(args.indexes,args.output,{k:getattr(args,k) for k in ('revision','tree','run_id','run_attempt')})


if __name__ == '__main__':
    main()
