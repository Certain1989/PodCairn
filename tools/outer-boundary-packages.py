#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Authenticate the proposed emulator dependency and guest kernel packages.

This is acquisition and dependency-resolution evidence, not security clearance
or permission to run an untrusted guest. No package is installed or executed.
Only the supported Ubuntu host archive is queried.
"""
import argparse
import datetime as dt
import hashlib
import json
from pathlib import Path
import platform
import re
import resource
import runpy
import shutil
import stat
import subprocess
import tempfile
from urllib.parse import unquote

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


class ArchiveCommandError(subprocess.SubprocessError):
    """Bounded reason codes, never raw subprocess diagnostics."""
    def __init__(self, reason):
        super().__init__(reason)
        self.reason = reason


def archive_failure(program, returncode, stderr):
    if program=='/usr/bin/curl':
        return {6:'dns-unavailable',7:'connect-failed',22:'http-error',28:'timeout',
                35:'tls-failed',51:'tls-verification-failed',60:'tls-verification-failed',
                63:'download-size-limit'}.get(returncode,'transport-failed')
    if program=='/usr/bin/apt-get':
        text=stderr.lower()
        for pattern, reason in ((b'not valid yet','release-not-yet-valid'),
                                (b'is expired','release-expired'),
                                (b'no_pubkey','archive-key-unavailable'),
                                (b'not signed','archive-signature-rejected'),
                                (b'certificate verification failed','tls-verification-failed'),
                                (b'could not resolve','dns-unavailable'),
                                (b'does not have a release file','release-unavailable'),
                                (b'hash sum mismatch','archive-hash-mismatch'),
                                (b'404','http-not-found'),
                                (b'snapshot','snapshot-request-failed')):
            if pattern in text:
                return reason
        return 'apt-command-failed'
    return 'archive-command-failed'


def run(args, work, env, *, timeout=60):
    # The per-file limit also applies to package/index downloads; the
    # aggregate package size is checked separately against signed metadata.
    maximum = 512 * 1024 * 1024
    output_limit = 8 * 1024 * 1024
    def limits():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (maximum, maximum))
    with tempfile.TemporaryFile() as stdout, tempfile.TemporaryFile() as stderr:
        result=subprocess.run(args, cwd=work, env=env, stdout=stdout, stderr=stderr,
                       check=False, timeout=timeout, preexec_fn=limits)
        require(max(stdout.tell(), stderr.tell()) <= output_limit, 'oversize archive command output')
        if result.returncode:
            stderr.seek(0)
            raise ArchiveCommandError(archive_failure(args[0],result.returncode,stderr.read(output_limit)))
        stdout.seek(0)
        return stdout.read(output_limit).decode('utf-8', errors='strict')


def signers(status):
    fields = [line.split() for line in status.splitlines() if line.startswith('[GNUPG:] ')]
    require(not any(row[1] in {'BADSIG','ERRSIG','EXPKEYSIG','REVKEYSIG','EXPSIG','NO_PUBKEY'} for row in fields),
            'invalid archive signature status')
    result = {row[-1] for row in fields if row[1]=='VALIDSIG' and len(row)>=12}
    require(bool(result) and result <= KEYS,'unexpected archive signing identity')
    return sorted(result)


def archive_components(components):
    require(tuple(components) in (('main',), ('main', 'universe')), 'unexpected Ubuntu archive components')
    return '(?:' + '|'.join(components) + ')'


def package_metadata(data, package, version, arch, *, emulator_only=True, components=('main',)):
    component=archive_components(components)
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
                re.fullmatch(r'pool/'+component+r'/[a-z0-9+.-]+/[a-z0-9+.-]+/[A-Za-z0-9_.+~%-]+\.deb',fields['Filename']) and
                (not emulator_only or fields['Filename'].startswith('pool/main/q/qemu/')),
                'invalid authenticated package metadata')
        records.append({'package':package,'version':version,'architecture':fields['Architecture'],
                        'sha256':fields['SHA256'],'size':int(fields['Size']),
                        'source':fields.get('Source',package),'filename':fields['Filename']})
    require(bool(records) and all(row==records[0] for row in records),'missing or ambiguous exact package')
    require(re.fullmatch(r'[a-z0-9][a-z0-9+.-]*(?: \([A-Za-z0-9.+:~\-]+\))?',records[0]['source']) and
            (not emulator_only or re.fullmatch(r'qemu(?: \([A-Za-z0-9.+:~\-]+\))?',records[0]['source'])),
            'unexpected package source')
    return records[0]


def exact_candidate(package,work,env):
    require(re.fullmatch(r'[a-z0-9][a-z0-9+.-]{0,127}',package),'invalid package name')
    policy=run(['/usr/bin/apt-cache','policy',package],work,env)
    versions=re.findall(r'^  Candidate: ([0-9][A-Za-z0-9.+:~\-]{0,127})$',policy,re.M)
    require(len(versions)==1,'supported package unavailable')
    return versions[0]


def download_plan(plan, arch, requested, uri, *, components=('main',)):
    """APT --print-uris emits a download record for every selected archive.

    Use the destination filename (which retains epochs), not the mirror's
    filename, to identify the solver's selected version. The printed hash is
    not the trust anchor: each record is checked against signed index metadata
    and every downloaded archive is independently verified by SHA256.
    """
    component=archive_components(components)
    result = {}
    require(len(plan) <= 1024*1024, 'dependency plan exceeds bound')
    for line in plan.splitlines():
        if not line.strip():
            continue
        m = re.fullmatch(r"'([^'\s]+)' ([^\s]+) ([1-9][0-9]{0,9}) (?:[A-Za-z0-9-]+:[a-fA-F0-9]+)", line)
        require(m is not None, 'unrecognized package download plan record')
        remote, dest, size = m.groups()
        require(any(remote.startswith(uri+'/pool/'+c+'/') for c in components), 'unexpected package download origin')
        filename = unquote(dest, errors='strict')
        parts = re.fullmatch(r'([a-z0-9][a-z0-9+.-]{0,127})_([0-9][A-Za-z0-9.+:~\-]{0,127})_([a-z0-9]+)\.deb',filename)
        require(parts is not None, 'invalid selected package filename')
        name,version,actual_arch = parts.groups()
        require(actual_arch in (arch,'all') and name not in result, 'foreign or duplicate closure package')
        relative = unquote(remote[len(uri)+1:], errors='strict')
        require(re.fullmatch(r'pool/'+component+r'/[a-z0-9+.-]+/[a-z0-9+.-]+/[A-Za-z0-9_.+~%-]+\.deb',relative),
                'invalid package download path')
        result[name] = {'version':version,'architecture':actual_arch,'size':int(size),'filename':relative}
    require(0<len(result)<=512 and all(result.get(name,{}).get('version')==version for name,version in requested.items()),
            'incomplete exact dependency closure')
    return result


def guest_kernel_name(data,version):
    """Select only the single signed generic image from the exact metapackage."""
    names=set()
    for paragraph in data.split('\n\n'):
        fields={}
        for line in paragraph.splitlines():
            if line and not line.startswith((' ','\t')) and ': ' in line:
                k,v=line.split(': ',1)
                require(k not in fields,'duplicate guest kernel metadata field');fields[k]=v
        if fields.get('Package')=='linux-image-generic' and fields.get('Version')==version and 'Filename' in fields:
            matches=re.findall(r'(?:^|, )(linux-image-[0-9][0-9.]*-[0-9]+-generic)(?: \(= ([0-9][A-Za-z0-9.+:~\-]{0,127})\))?(?=,|$)',fields.get('Depends',''))
            require(len(matches)==1,'ambiguous signed guest kernel dependency')
            names.add(matches[0])
    require(len(names)==1,'signed generic kernel unavailable')
    return names.pop()


def authenticate_packages(selected,arch,work,env,*,plan=None,maximum=512*1024*1024,components=('main',),location=None):
    rows={name:package_metadata(run(['/usr/bin/apt-cache','show',name+'='+version],work,env),
              name,version,arch,emulator_only=False,components=components) for name,version in sorted(selected.items())}
    if plan is not None:
        require(set(plan)<=set(rows) and all(all(rows[name][key]==value for key,value in selected_row.items())
                for name,selected_row in plan.items()), 'download plan differs from authenticated package metadata')
    require(sum(row['size'] for row in rows.values())<=maximum,'dependency closure exceeds acquisition bound')
    location=work/'packages' if location is None else location
    location.mkdir()
    run(['/usr/bin/apt-get','download',*(name+'='+version for name,version in sorted(selected.items()))],
        location,env,timeout=240)
    seen=set()
    for path in sorted(location.iterdir()):
        require(path.suffix=='.deb' and stat.S_ISREG(path.lstat().st_mode),'unexpected downloaded package entry')
        fields={field:run(['/usr/bin/dpkg-deb','-f',str(path),field],location,env).strip()
                for field in ('Package','Version','Architecture')}
        name=fields['Package'];require(name in rows and name not in seen,'unexpected or duplicate downloaded package')
        row=rows[name]
        require(fields['Version']==row['version'] and fields['Architecture']==row['architecture'] and
                path.stat().st_size==row['size'] and sha(path)==row['sha256'],
                'downloaded package differs from authenticated metadata')
        seen.add(name)
    require(seen==set(rows),'missing dependency package bytes')
    return list(rows.values())


def prepare_archive(arch, work, evidence, *, components=('main',), sources=False, snapshot=None, retain=None,
                    pockets=('noble','noble-updates','noble-security')):
    archive_components(components)
    require(0<len(pockets)<=3 and len(set(pockets))==len(pockets) and
            set(pockets)<={'noble','noble-updates','noble-security'},'invalid Ubuntu pocket selection')
    require(snapshot is None or retain is not None,'historical archive requires retained evidence')
    machine,uri,_=ARCHES[arch]
    require(platform.machine()==machine,'not the requested native architecture')
    # The existing trusted runner image supplies the Ubuntu archive keyring.
    require(Path(KEYRING).is_file() and not Path(KEYRING).is_symlink(),'archive keyring unavailable')
    lists=work/'lists'; lists.mkdir(); (lists/'partial').mkdir()
    cache=work/'cache'; cache.mkdir()
    source_file=work/'ubuntu.sources'
    require(snapshot is None or re.fullmatch(r'20[0-9]{6}T[0-9]{6}Z',snapshot),'invalid snapshot identity')
    source_file.write_text(f"Types: deb{' deb-src' if sources else ''}\nURIs: {uri}\nSuites: {' '.join(pockets)}\nComponents: {' '.join(components)}\n"
                       f'Architectures: {arch}\nSigned-By: {KEYRING} '+ ' '.join(sorted(KEYS))+'\n'+
                       (f'Snapshot: {snapshot}\n' if snapshot is not None else ''))
    status_file=work/'empty-status';status_file.touch()
    config=work/'apt.conf'
    config.write_text(f'''Dir::Etc::parts "-";
Dir::Etc::main "/dev/null";
Dir::Etc::sourcelist "{source_file}";
Dir::Etc::sourceparts "-";
Dir::State::lists "{lists}";
Dir::State::status "{status_file}";
Dir::State::extended_states "{work}/extended-states";
Dir::Cache "{cache}";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
APT::Architecture "{arch}";
APT::Get::AllowUnauthenticated "false";
APT::Update::Error-Mode "any";
Acquire::AllowInsecureRepositories "false";
Acquire::AllowDowngradeToInsecureRepositories "false";
Acquire::Check-Valid-Until "true";
Acquire::Check-Date "true";
Acquire::https::Verify-Peer "true";
Acquire::https::Verify-Host "true";
Acquire::https::Timeout "20";
Acquire::Retries "1";
Acquire::Languages "none";
''')
    env={'APT_CONFIG':str(config),'HOME':str(work),'PATH':'/usr/bin:/bin','LC_ALL':'C'}
    run(['/usr/bin/apt-get','update'],work,env,timeout=300 if retain is not None else 150)
    releases={}
    evidence.update(archive=uri,releases=releases,keyring_sha256=sha(Path(KEYRING)),packages=[])
    if snapshot is not None:
        evidence['snapshot']=snapshot
    if retain is not None:
        retention=runpy.run_path(str(Path(__file__).with_name('ubuntu-role-evidence.py')))
        if snapshot is not None:
            targets=run(['/usr/bin/apt-get','indextargets','--format','$(URI)'],work,env)
            evidence['snapshot_origin']=retention['snapshot_index_origins'](targets,snapshot,arch,pockets)
        retain.mkdir(mode=0o700)
        shutil.copyfile(KEYRING,retain/'archive-keyring.gpg')
    for path in sorted(lists.glob('*_InRelease')):
        suite=path.name.rsplit('_',2)[-2]
        require(suite in pockets and suite not in releases and
                path.is_file() and not path.is_symlink(),'unexpected signed release inventory')
        cmd=['/usr/bin/gpgv','--status-fd=1','--keyring',KEYRING]
        if retain is not None:
            clear=work/(suite+'.Release')
            cmd+=['--output',str(clear)]
        status=run([*cmd,str(path)],work,env)
        releases[suite]={'sha256':sha(path),'signers':signers(status)}
        if retain is not None:
            require(0<clear.stat().st_size<=2*1024*1024,'invalid signed Ubuntu Release size')
            raw=clear.read_bytes()
            if snapshot is not None:
                releases[suite]['historical_dates']=retention['historical_release'](raw,snapshot,dt.datetime.now(dt.timezone.utc))
            releases[suite]['retained']=retention['retain_pocket'](path,raw,suite,arch,components,sources,retain/suite)
    require(set(releases)==set(pockets),'incomplete authenticated Ubuntu pockets')
    return uri,env


def collect(arch, work, evidence):
    _,_,emulator=ARCHES[arch]
    uri,env=prepare_archive(arch,work,evidence)
    requested={name:exact_candidate(name,work,env) for name in (emulator,'qemu-system-common','qemu-system-data')}
    plan=run(['/usr/bin/apt-get','-qq','--yes','--download-only','--print-uris','--no-install-recommends','install',
              *(name+'='+version for name,version in requested.items())],work,env,timeout=60)
    evidence['solver_plan_sha256']=hashlib.sha256(plan.encode()).hexdigest()
    plan_rows=download_plan(plan,arch,requested,uri)
    closure={name:row['version'] for name,row in plan_rows.items()}
    evidence['solver_plan']=plan_rows
    evidence['solver_empty_installed_state']=True
    evidence['requested']=requested
    evidence['dependency_count']=len(closure)
    meta=exact_candidate('linux-image-generic',work,env)
    data=run(['/usr/bin/apt-cache','show','linux-image-generic='+meta],work,env)
    kernel,required_kernel_version=guest_kernel_name(data,meta)
    kernel_version=exact_candidate(kernel,work,env)
    require(not required_kernel_version or kernel_version==required_kernel_version,'guest kernel candidate differs from exact dependency')
    require(kernel not in closure and 'linux-image-generic' not in closure,'unexpected kernel in emulator closure')
    evidence['guest_kernel_selection']={'meta':'linux-image-generic','meta_version':meta,
                                        'image':kernel,'image_version':kernel_version}
    rows=authenticate_packages({**closure,'linux-image-generic':meta,kernel:kernel_version},arch,work,env,plan=plan_rows)
    evidence['packages']=[row for row in rows if row['package'] in closure]
    evidence['guest_kernel_packages']=[row for row in rows if row['package'] not in closure]
    require(len(evidence['packages'])==len(closure) and len(evidence['guest_kernel_packages'])==2,
            'incomplete authenticated package acquisition')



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
            collect(arch,Path(work),report['evidence']);report['status']='authenticated-dependency-and-kernel-package-bytes'
        except (ValueError,OSError,subprocess.SubprocessError) as error:
            report['failure']=str(error) if type(error) is ValueError and re.fullmatch(r'[a-zA-Z0-9 ,_-]{1,120}',str(error)) else type(error).__name__
    with Path(output).open('x') as out:
        json.dump(report,out,sort_keys=True);out.write('\n')
    return report['status']=='authenticated-dependency-and-kernel-package-bytes'


if __name__=='__main__':
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch',choices=tuple(ARCHES));p.add_argument('revision');p.add_argument('tree')
    p.add_argument('run');p.add_argument('attempt');p.add_argument('output')
    a=p.parse_args()
    raise SystemExit(0 if main((a.arch,a.revision,a.tree,a.run,a.attempt,a.output)) else 1)
