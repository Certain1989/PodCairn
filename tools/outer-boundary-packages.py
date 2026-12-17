#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Authenticate the proposed system-emulator package bytes without installation.

This is a limited availability receipt, not complete dependency closure,
security clearance, or permission to run an untrusted guest. Only the supported
Ubuntu host archive is queried; no repository configuration is changed.
"""
import argparse
import hashlib
import json
from pathlib import Path
import platform
import re
import stat
import subprocess
import tempfile

KEYRING = '/usr/share/keyrings/ubuntu-archive-keyring.gpg'
# Ubuntu's published archive signing keys, not image-signing keys.
KEYS = {'790BC7277767219C42C86F933B4FE6ACC0B21F32',
        'F6ECB3762474EDA9D21B7022871920D1991BC93C'}
ARCHES = {'amd64': ('x86_64', 'https://archive.ubuntu.com/ubuntu', 'qemu-system-x86'),
          'arm64': ('aarch64', 'https://ports.ubuntu.com/ubuntu-ports', 'qemu-system-arm')}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def sha(path):
    with path.open('rb') as raw:
        return hashlib.file_digest(raw, 'sha256').hexdigest()


def run(args, work, env, *, timeout=60):
    return subprocess.run(args,cwd=work,env=env,stdout=subprocess.PIPE,stderr=subprocess.PIPE,
                          check=True,timeout=timeout).stdout.decode('utf-8',errors='strict')


def signers(status):
    fields = [line.split() for line in status.splitlines() if line.startswith('[GNUPG:] ')]
    require(not any(row[1] in {'BADSIG','ERRSIG','EXPKEYSIG','REVKEYSIG','EXPSIG','NO_PUBKEY'} for row in fields),
            'invalid archive signature status')
    result = {row[-1] for row in fields if row[1]=='VALIDSIG' and len(row)>=12}
    require(bool(result) and result <= KEYS,'unexpected archive signing identity')
    return sorted(result)


def package_metadata(data, package, version, arch):
    records=[]
    for paragraph in data.split('\n\n'):
        fields={}
        for line in paragraph.splitlines():
            if line and not line.startswith((' ','\t')) and ': ' in line:
                k,v=line.split(': ',1)
                require(k not in fields,'duplicate package metadata field')
                fields[k]=v
        if fields.get('Package')!=package or fields.get('Version')!=version or 'Filename' not in fields:
            continue
        require(fields.get('Architecture') in (arch,'all') and
                re.fullmatch(r'[a-f0-9]{64}',fields.get('SHA256','')) and
                re.fullmatch(r'[1-9][0-9]{0,9}',fields.get('Size','')) and
                0<int(fields['Size'])<=100*1024*1024 and
                fields['Filename'].startswith('pool/main/q/qemu/'), 'invalid emulator package metadata')
        records.append({'package':package,'version':version,'architecture':fields['Architecture'],
                        'sha256':fields['SHA256'],'size':int(fields['Size']),
                        'source':fields.get('Source',package)})
    require(bool(records) and all(row==records[0] for row in records),'missing or ambiguous exact package')
    require(re.fullmatch(r'qemu(?: \([A-Za-z0-9.+:~\-]+\))?',records[0]['source']), 'unexpected emulator source')
    return records[0]


def collect(arch, work, evidence):
    machine,uri,emulator=ARCHES[arch]
    require(platform.machine()==machine,'not the requested native architecture')
    # The existing trusted runner image supplies the Ubuntu archive keyring.
    require(Path(KEYRING).is_file() and not Path(KEYRING).is_symlink(),'archive keyring unavailable')
    lists=work/'lists'; lists.mkdir(); (lists/'partial').mkdir()
    cache=work/'cache'; cache.mkdir()
    sources=work/'ubuntu.sources'
    sources.write_text(f'Types: deb\nURIs: {uri}\nSuites: noble noble-updates noble-security\nComponents: main\n'
                       f'Architectures: {arch}\nSigned-By: {KEYRING} '+ ' '.join(sorted(KEYS))+'\n')
    config=work/'apt.conf'
    config.write_text(f'''Dir::Etc::parts "-";
Dir::Etc::main "/dev/null";
Dir::Etc::sourcelist "{sources}";
Dir::Etc::sourceparts "-";
Dir::State::lists "{lists}";
Dir::Cache "{cache}";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
APT::Architecture "{arch}";
APT::Get::AllowUnauthenticated "false";
APT::Update::Error-Mode "any";
Acquire::AllowInsecureRepositories "false";
Acquire::AllowDowngradeToInsecureRepositories "false";
Acquire::Check-Valid-Until "true";
Acquire::https::Verify-Peer "true";
Acquire::https::Verify-Host "true";
Acquire::https::Timeout "20";
Acquire::Retries "1";
Acquire::Languages "none";
''')
    env={'APT_CONFIG':str(config),'HOME':str(work),'PATH':'/usr/bin:/bin','LC_ALL':'C'}
    run(['/usr/bin/apt-get','update'],work,env,timeout=150)
    releases={}
    evidence.update(archive=uri,releases=releases,keyring_sha256=sha(Path(KEYRING)),packages=[])
    for path in sorted(lists.glob('*_InRelease')):
        suite=path.name.rsplit('_',2)[-2]
        require(suite in {'noble','noble-updates','noble-security'} and suite not in releases and
                path.is_file() and not path.is_symlink(),'unexpected signed release inventory')
        status=run(['/usr/bin/gpgv','--status-fd=1','--keyring',KEYRING,str(path)],work,env)
        releases[suite]={'sha256':sha(path),'signers':signers(status)}
    require(set(releases)=={'noble','noble-updates','noble-security'},'incomplete authenticated Ubuntu pockets')
    packages=evidence['packages']
    for package in (emulator,'qemu-system-common','qemu-system-data'):
        policy=run(['/usr/bin/apt-cache','policy',package],work,env)
        versions=re.findall(r'^  Candidate: ([0-9][A-Za-z0-9.+:~\-]{0,127})$',policy,re.M)
        require(len(versions)==1,'supported emulator package unavailable')
        version=versions[0]
        row=package_metadata(run(['/usr/bin/apt-cache','show',package+'='+version],work,env),package,version,arch)
        location=work/package; location.mkdir()
        run(['/usr/bin/apt-get','download',package+'='+version],location,env,timeout=120)
        files=list(location.iterdir())
        require(len(files)==1 and files[0].suffix=='.deb' and stat.S_ISREG(files[0].lstat().st_mode)
                and files[0].stat().st_size==row['size'] and sha(files[0])==row['sha256'],
                'downloaded emulator package differs from authenticated metadata')
        for field,key in (('Package','package'),('Version','version'),('Architecture','architecture')):
            require(run(['/usr/bin/dpkg-deb','-f',str(files[0]),field],location,env).strip()==row[key],
                    'downloaded emulator control identity mismatch')
        packages.append(row)


def main(args):
    arch,revision,tree,run_id,attempt,output=args
    require(all(re.fullmatch(r'[0-9a-f]{40}',x) for x in (revision,tree)) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}',x) for x in (run_id,attempt)),'invalid package probe context')
    report={'format':1,'kind':'outer-emulator-acquisition','architecture':arch,'revision':revision,
            'tree':tree,'run_id':run_id,'run_attempt':attempt,'admission':'not-qualified',
            'containment':'unverified','candidate_execution':'not-run','emulator_execution':'not-run',
            'status':'failed','harness_sha256':sha(Path(__file__)),'evidence':{}}
    with tempfile.TemporaryDirectory(prefix='podcairn-emulator-') as work:
        try:
            collect(arch,Path(work),report['evidence']);report['status']='authenticated-package-bytes'
        except (ValueError,OSError,subprocess.SubprocessError) as error:
            report['failure']=str(error) if type(error) is ValueError and re.fullmatch(r'[a-zA-Z0-9 ,_-]{1,120}',str(error)) else type(error).__name__
    with Path(output).open('x') as out:
        json.dump(report,out,sort_keys=True);out.write('\n')
    return report['status']=='authenticated-package-bytes'


if __name__=='__main__':
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch',choices=tuple(ARCHES));p.add_argument('revision');p.add_argument('tree')
    p.add_argument('run');p.add_argument('attempt');p.add_argument('output')
    a=p.parse_args()
    raise SystemExit(0 if main((a.arch,a.revision,a.tree,a.run,a.attempt,a.output)) else 1)
