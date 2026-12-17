#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Read-only authentication of observed Ubuntu role packages and bootstrap candidates.

No installation, profile change, candidate execution or loader binding is
performed. A signed package match is not security or containment admission.
"""
import argparse
import datetime as dt
import hashlib
import json
from pathlib import Path
import re
import resource
import runpy
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).parent
P = runpy.run_path(str(HERE / 'outer-boundary-packages.py'))
R = runpy.run_path(str(HERE / 'runtime-role-inventory.py'))
U = runpy.run_path(str(HERE / 'ubuntu-role-evidence.py'))
COMPONENTS = ('main', 'universe')
MAX_TAR = 512 * 1024 * 1024
VENDOR = {'docker-ce', 'docker-ce-cli', 'containerd.io'}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def source_identity(row):
    parts = row['source'].split(' ', 1)
    return parts[0], parts[1][1:-1] if len(parts) == 2 else row['version']


def fixed_path(path, arch):
    require(type(path) is str and path.startswith('/') and len(path) <= 256, 'invalid observed role path')
    target = Path(path)
    require(str(target) == path and '..' not in target.parts and '.' not in target.parts,
            'invalid observed role path')
    allowed = {*R['library_directories'](arch), Path('/usr/lib/systemd'),
               Path('/usr/lib') / R['TRIPLETS'][arch] / 'systemd', Path('/usr/bin'),
               Path('/usr/sbin'), Path('/bin'), Path('/sbin'), Path('/usr/libexec/docker'),
               Path('/usr/libexec/sudo'), Path('/usr/lib/apt')}
    require((target.parent in allowed and R['LIBRARY'].fullmatch(target.name)) or R['mapped_path_allowed'](target,arch) or
            path == '/etc/apparmor.d/mmdebstrap' or re.fullmatch(r'/boot/vmlinuz-[0-9][A-Za-z0-9.+~_-]{0,100}',path),
            'unexpected observed role path')
    return path


def observed_packages(report, arch):
    """Keep exact installed observations, including unavailable and vendor rows."""
    roles = [row for rows in report['roles'].values() for row in rows.values()
             if row.get('status') == 'observed']
    roles += [row for record in report['static_dependencies']['libraries'].values()
              for row in record.get('candidates', [])]
    profile = report['provisioning_observations'].get('vendor_profile', {})
    if profile.get('status') == 'observed':
        roles.append(profile)
    kernel=report.get('host_kernel',{})
    image=kernel.get('image',{})
    if image.get('status')=='observed':
        roles.append(image)
    for kind in ('inspection_process','pid1_process'):
        roles.extend(report.get('parent_observations',{}).get(kind,{}).get('files',[]))
    require(0 < len(roles) <= 512, 'invalid observed role count')
    result, unresolved = {}, []
    def package_group(package):
        require(set(package) == {'package', 'version', 'architecture', 'source', 'source_version'}
                and R['PACKAGE'].fullmatch(package['package']) and R['PACKAGE'].fullmatch(package['source'])
                and package['architecture'] in (arch, 'all') and all(R['VERSION'].fullmatch(package[k])
                for k in ('version', 'source_version')), 'invalid installed package identity')
        name, _, suffix = package['package'].partition(':')
        require(not suffix or suffix == package['architecture'], 'foreign installed package identity')
        identity = {**package, 'package': name}
        record = result.setdefault(name, {'installed': identity, 'files': {}})
        require(record['installed'] == identity, 'conflicting installed package identities')
        return record
    for row in roles:
        path = fixed_path(row['path'], arch)
        package = row.get('package')
        require(re.fullmatch(r'[0-9a-f]{64}', row['sha256']) and type(row['size']) is int
                and 0 < row['size'] <= R['MAX_BINARY'], 'invalid observed role bytes')
        if package is None:
            unresolved.append(path)
            continue
        record = package_group(package)
        file = {k: row[k] for k in ('size', 'sha256')}
        require(path not in record['files'] or record['files'][path] == file, 'conflicting observed file bytes')
        record['files'][path] = file
    # Running kernel package identity alone is not live kernel byte binding.
    for name, package in kernel.get('packages',{}).items():
        require(re.fullmatch(r'linux-(?:image(?:-unsigned)?|modules(?:-extra)?)-[0-9][a-zA-Z0-9.+~_-]{0,100}',name)
                and package.get('package','').split(':')[0]==name, 'invalid running kernel package identity')
        package_group(package)
    return result, sorted(set(unresolved))


def archive_file_matches(stream, targets):
    """Hash only fixed regular members; no extraction, symlink or path traversal."""
    aliases = {}
    for path in targets:
        candidates = {path.lstrip('/')}
        if path.startswith(('/usr/bin/', '/usr/sbin/', '/usr/lib/', '/usr/lib64/')):
            candidates.add(path[5:])
        elif path.startswith(('/bin/', '/sbin/', '/lib/', '/lib64/')):
            candidates.add('usr'+path)
        for candidate in candidates:
            require(candidate not in aliases or aliases[candidate] == path, 'ambiguous observed path alias')
            aliases[candidate] = path
    seen = {}
    with tarfile.open(fileobj=stream, mode='r:') as tar:
        for count, member in enumerate(tar, 1):
            require(count <= 100000, 'oversize package member count')
            name = member.name.removeprefix('./')
            if name not in aliases:
                continue
            path = aliases[name]
            # Merged-/usr symlink aliases may exist; only regular member
            # bytes qualify, and competing regular aliases are rejected.
            if not member.isfile():
                continue
            require(path not in seen and 0 < member.size <= R['MAX_BINARY'], 'ambiguous or oversized package member')
            with tar.extractfile(member) as raw:
                seen[path] = {'size': member.size, 'sha256': hashlib.file_digest(raw, 'sha256').hexdigest()}
    return {path: {'status': 'matches' if seen.get(path) == expected else
                   'different' if path in seen else 'missing', 'archive_file': seen.get(path)}
            for path, expected in sorted(targets.items())}


def inspect_files(path, targets):
    def limits():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (MAX_TAR, MAX_TAR))
    with tempfile.TemporaryFile() as raw, tempfile.TemporaryFile() as err:
        result = subprocess.run(['/usr/bin/dpkg-deb', '--fsys-tarfile', str(path)], stdout=raw, stderr=err,
                                env=R['ENV'], timeout=60, preexec_fn=limits)
        require(result.returncode == 0 and 0 < raw.tell() < MAX_TAR and err.tell() < 1024*1024,
                'bounded package member inspection failed')
        raw.seek(0)
        return archive_file_matches(raw, targets)


def match_installed(records, arch, work, env, evidence, *, archive='current', names=None, metadata_only=()):
    selected = {}
    for name, row in records.items():
        if row['status'] != 'unavailable' or (names is not None and name not in names):
            continue
        installed = row['installed']
        try:
            raw = P['run'](['/usr/bin/apt-cache', 'show', name+'='+installed['version']], work, env)
            candidate = P['package_metadata'](raw, name, installed['version'], arch,
                                              emulator_only=False, components=COMPONENTS)
            require(candidate['architecture'] == installed['architecture'] and source_identity(candidate) ==
                    (installed['source'], installed['source_version']), 'installed source identity differs')
            row['signed_metadata'] = candidate
            row['archive_scope'] = archive
            row['status'] = 'signed-metadata'
            if row['files'] and name not in metadata_only:
                selected[name] = installed['version']
        except (ValueError, OSError, subprocess.SubprocessError):
            continue
    try:
        if selected:
            location = work/'installed-packages'
            acquired = P['authenticate_packages'](selected, arch, work, env, components=COMPONENTS, location=location)
            paths = {P['run'](['/usr/bin/dpkg-deb', '-f', str(path), 'Package'], location, env).strip(): path
                     for path in location.iterdir()}
            for row in acquired:
                name = row['package']; record = records[name]
                record['archive'] = row
                try:
                    record['file_matches'] = inspect_files(paths[name], record['files'])
                    record['status'] = ('authenticated-file-match' if record['files'] and all(x['status'] == 'matches' for x in
                                         record['file_matches'].values()) else 'authenticated-package-identity' if not record['files'] else 'authenticated-file-mismatch')
                except (ValueError, OSError, tarfile.TarError, subprocess.SubprocessError):
                    record['status'] = 'authenticated-file-inspection-incomplete'
    except (ValueError, KeyError, TypeError, OSError, tarfile.TarError, subprocess.SubprocessError) as exc:
        evidence['installed_acquisition_error'] = type(exc).__name__


def platform_partition(report, records, arch):
    """Identify the narrow platform assumption without admitting any role.

    The running kernel and PID 1 are infrastructure observations. A package
    with *any* other observed file remains in exact-role qualification. In
    particular a shared systemd package/library cannot be exempted by its
    PID 1 association. Unclassified files stay in the strict scope. This
    classification is not evidence that an unobserved dependency is absent.
    """
    direct, platform = set(), set()
    for role, rows in report['roles'].items():
        for name, row in rows.items():
            if row.get('status') != 'observed':
                continue
            path = fixed_path(row['path'], arch)
            if (role, name, path) == ('isolation', 'systemd', '/usr/lib/systemd/systemd'):
                platform.add(path)
            else:
                direct.add(path)
    # Conservative: all static library candidates remain direct-role evidence,
    # including shared libraries that may also be used by PID 1. Do not infer
    # an invocation exclusion from a missing/incomplete dependency graph.
    for row in report['static_dependencies']['libraries'].values():
        direct.update(fixed_path(c['path'], arch) for c in row.get('candidates', []))
    parent = report.get('parent_observations', {})
    direct.update(fixed_path(c['path'], arch) for c in parent.get('inspection_process', {}).get('files', []))
    platform.update(fixed_path(c['path'], arch) for c in parent.get('pid1_process', {}).get('files', []))
    profile = report['provisioning_observations'].get('vendor_profile', {})
    if profile.get('status') == 'observed':
        direct.add(fixed_path(profile['path'], arch))
    kernel = report.get('host_kernel', {})
    image = kernel.get('image', {})
    if image.get('status') == 'observed':
        platform.add(fixed_path(image['path'], arch))
    kernel_names = set(kernel.get('packages', {}))
    # An empty file inventory is normally unresolved. Only the specifically
    # observed running kernel metadata has a platform-only purpose here.
    platform_only = sorted(name for name, row in records.items()
        if (row['files'] or name in kernel_names) and
        set(row['files']) <= platform and not set(row['files']) & direct)
    return {'platform_only': platform_only, 'exact_role_scope': sorted(set(records)-set(platform_only))}


def managed_platform_observation(report, records, arch):
    observed = report.get('hosted_platform', {})
    eligible = (observed.get('status') == 'observed-not-reviewed' and
                observed.get('provider') == 'github-actions' and
                observed.get('environment') == 'github-hosted' and
                observed.get('runner_label') == R['HOSTED_LABELS'][arch] and
                observed.get('architecture') == arch and
                observed.get('operating_system') == 'ubuntu-24.04' and
                type(observed.get('image')) is str and observed['image'] == report.get('runner_image') and
                re.fullmatch(r'20[0-9]{6}\.[0-9]{1,6}\.[0-9]{1,6}', observed['image']))
    partition = platform_partition(report, records, arch)
    # Unknown or contradictory provider observations never relax the previous
    # acquisition scope. In all cases actual admission is a separate decision.
    if not eligible:
        partition = {'platform_only': [], 'exact_role_scope': sorted(records)}
    return {'status': 'requires-independent-review' if eligible else 'unverified',
            'admission': 'not-qualified', 'scope': partition,
            'running_kernel_byte_attestation': 'not-established',
            'pid1_byte_attestation': 'not-established',
            'support_and_material_security': 'unreviewed',
            'inner_containment': 'not-established'}


def historical_role_packages(report, records):
    """Prioritize parent/bootstrap/inspection roles, not unused host tools.

    This is a conservative static acquisition scope, never an invocation or
    non-applicability decision. Other unresolved observations remain in the
    full report and must be qualified before those roles are used.
    """
    roots={role+'/'+name for role,rows in report['roles'].items() for name,row in rows.items()
           if row.get('status')=='observed' and (role in ('bootstrap','isolation','control') or
              (role=='inspection' and name in ('python3','readelf')))}
    names=set()
    def include(row):
        if row.get('package'):
            name=row['package']['package'].split(':')[0]
            if name in records:
                names.add(name)
    graph=report['static_dependencies']
    pending=set()
    for root in sorted(roots):
        role,name=root.split('/',1)
        include(report['roles'][role][name])
        pending.update(graph['programs'].get(root,{}).get('needed',[]))
    seen=set()
    while pending:
        name=min(pending);pending.remove(name);seen.add(name)
        for row in graph['libraries'].get(name,{}).get('candidates',[]):
            include(row)
            pending.update(set(row.get('elf',{}).get('needed',[]))-seen)
            interpreter=row.get('interpreter')
            if interpreter in R['INTERPRETERS'].values() and Path(interpreter).name not in seen:
                pending.add(Path(interpreter).name)
    for name in report.get('host_kernel',{}).get('packages',{}):
        if name in records:
            names.add(name)
    include(report['provisioning_observations'].get('vendor_profile',{}))
    for row in report.get('parent_observations',{}).get('inspection_process',{}).get('files',[]):
        include(row)
    for row in report.get('parent_observations',{}).get('pid1_process',{}).get('files',[]):
        include(row)
    return sorted(names)


def collect_history(report, records, arch, work, env, retained, evidence):
    names=historical_role_packages(report,records)
    platform_only=set(evidence.get('managed_platform',{}).get('scope',{}).get('platform_only',[]))
    names=sorted(set(names)-platform_only)
    missing=sorted(name for name,row in records.items() if row['status']=='unavailable')
    if not missing:
        evidence['historical_archive']={'status':'not-needed'}
        return
    history=U['historical_plan'](records,names,arch,work,env,P['run'],dt.datetime.now(dt.timezone.utc))
    evidence['historical_archive']=history
    history['target_scope']='bootstrap-control-inspection-static-observations'
    history['platform_only_observations']=sorted(set(missing)&platform_only)
    history['deferred_other_roles']=sorted(set(missing)-set(names)-platform_only)
    history['attempts']=[]
    for selection in history['plan']:
        stamp=selection['snapshot']
        attempt={'snapshot':stamp,'requested_packages':selection['packages'],'status':'unavailable'}
        history['attempts'].append(attempt)
        try:
            historical=work/('historical-'+stamp)
            historical.mkdir(mode=0o700)
            location=retained/('historical-'+stamp)
            _,old_env=P['prepare_archive'](arch,historical,attempt,
                sources=True,snapshot=stamp,retain=location,pockets=tuple(selection['pockets']),
                components=tuple(selection['components']))
            match_installed(records,arch,historical,old_env,attempt,archive='historical:'+stamp,names=selection['packages'])
            attempt['status']='observed-not-admitted'
            # Exact older source for the targeted helper/client/extractor
            # paths. No source extraction or execution on the host.
            source_root=location/'role-source'
            source_root.mkdir(mode=0o700)
            attempt['source_archives']={}
            identities={(records[n]['installed']['source'],records[n]['installed']['source_version'])
                        for n in selection['packages'] if records[n].get('archive_scope')=='historical:'+stamp}
            for name,version in sorted(identities):
                if name not in ('sudo','dpkg','shadow'):
                    continue
                key=name+'='+version
                try:
                    attempt['source_archives'][key]={'version':version,**U['retain_source'](
                        name,version,historical,old_env,source_root/name,P['run'])}
                except (ValueError,OSError,subprocess.SubprocessError) as exc:
                    attempt['source_archives'][key]={'version':version,'status':'unavailable','error':type(exc).__name__}
        except (ValueError,OSError,subprocess.SubprocessError) as exc:
            attempt.update(error=type(exc).__name__,reason=getattr(exc,'reason','historical-acquisition-incomplete'))
    history['remaining_unavailable']=sorted(name for name in missing if records[name]['status']=='unavailable')
    history['status']='observed-not-admitted' if any(a['status']=='observed-not-admitted' for a in history['attempts']) else 'unavailable'


def current_kernel_metadata(report, arch, work, env):
    """Current signed provider kernel metadata, not a running-byte attestation.

    Compare against the normal supported cloud metapackage rather than
    requiring a historical copy of the running kernel. A matching version is
    not a complete security assessment. Unknown flavours remain unresolved.
    """
    result={'status':'unavailable', 'running_image_binding':'unverified', 'security':'unreviewed'}
    kernel=report.get('host_kernel',{})
    release=kernel.get('release','')
    match=re.fullmatch(r'[0-9][0-9.]*-[0-9]+-(azure|aws)',release)
    if match is None:
        return result
    flavour=match[1]; name='linux-image-'+flavour
    try:
        version=P['exact_candidate'](name,work,env)
        raw=P['run'](['/usr/bin/apt-cache','show',name+'='+version],work,env)
        meta=P['package_metadata'](raw,name,version,arch,emulator_only=False,components=COMPONENTS)
        images=set()
        for paragraph in raw.split('\n\n'):
            if (f'Package: {name}' not in paragraph.splitlines() or
                    f'Version: {version}' not in paragraph.splitlines() or
                    not any(x.startswith('Filename: ') for x in paragraph.splitlines())):
                continue
            lines=[x[9:] for x in paragraph.splitlines() if x.startswith('Depends: ')]
            require(len(lines)==1,'missing cloud kernel dependency')
            deps=re.findall(r'(?:^|, )(linux-image-[0-9][0-9.]*-[0-9]+-'+flavour+
                            r')(?: \(= ([0-9][A-Za-z0-9.+:~\-]{0,127})\))?(?=,|$)',lines[0])
            require(len(deps)==1,'ambiguous cloud kernel dependency')
            images.add(deps[0])
        require(len(images)==1,'missing exact cloud kernel dependency')
        image,required_version=images.pop()
        selected=P['exact_candidate'](image,work,env)
        require(not required_version or selected==required_version,'cloud kernel dependency changed')
        raw=P['run'](['/usr/bin/apt-cache','show',image+'='+selected],work,env)
        image_meta=P['package_metadata'](raw,image,selected,arch,emulator_only=False,components=COMPONENTS)
        require(image_meta['architecture']==arch,'cloud kernel architecture differs')
        installed=kernel.get('packages',{}).get('linux-image-'+release,{})
        comparison=('matches-current-signed-metadata' if image=='linux-image-'+release and
                    installed.get('version')==selected and installed.get('architecture')==arch and
                    (installed.get('source'),installed.get('source_version'))==source_identity(image_meta)
                    else 'differs-from-current-signed-metadata')
        result.update(status='observed-not-reviewed', metapackage=meta, image=image_meta,
                      comparison=comparison)
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
        result['error']=type(exc).__name__
    return result


def current_role_replacements(report, records, arch, work, env, evidence, retained):
    """Acquire current vendor alternatives for the unresolved direct-role set.

    This is not a host upgrade plan or permission to install/execute. Reuse
    identical package bytes already authenticated in the bootstrap closure;
    preserve missing/ambiguous alternatives and never infer security by age.
    """
    platform_only=set(evidence['managed_platform']['scope']['platform_only'])
    names=[n for n in historical_role_packages(report,records) if n not in platform_only and
           records[n]['status']!='authenticated-file-match' and records[n]['status']!='vendor-separate']
    result={'status':'observed-not-admitted','installation':'not-run','packages':{},'source_archives':{}}
    evidence['current_role_replacements']=result
    existing={row['package']:row for row in evidence['bootstrap']['packages']}
    requested={}
    for name in names:
        row={'installed':records[name]['installed'],'status':'unavailable'}
        result['packages'][name]=row
        try:
            version=P['exact_candidate'](name,work,env)
            raw=P['run'](['/usr/bin/apt-cache','show',name+'='+version],work,env)
            metadata=P['package_metadata'](raw,name,version,arch,emulator_only=False,components=COMPONENTS)
            row.update(status='signed-metadata-not-installed',candidate=metadata)
            if existing.get(name)==metadata:
                row['status']='authenticated-candidate-not-installed'
            else:
                requested[name]=version
        except (ValueError,OSError,subprocess.SubprocessError) as exc:
            row['error']=type(exc).__name__
    if requested:
        try:
            acquired=P['authenticate_packages'](requested,arch,work,env,components=COMPONENTS,
                                                  location=work/'replacement-packages')
            require({row['package'] for row in acquired}==set(requested),'incomplete role candidate acquisition')
            for row in acquired:
                target=result['packages'][row['package']]
                require(target['candidate']==row,'role candidate metadata changed')
                target['status']='authenticated-candidate-not-installed'
        except (ValueError,KeyError,TypeError,OSError,subprocess.SubprocessError) as exc:
            result['acquisition_error']=type(exc).__name__
    # The affected sudo and dpkg paths already have material review findings.
    # Retain exact current candidate source for those two paths; shadow and
    # AppArmor/mmdebstrap are separately present in bootstrap source evidence.
    source_root=retained/'replacement-source';source_root.mkdir(mode=0o700)
    identities={source_identity(row['candidate']) for row in result['packages'].values()
                if row['status']=='authenticated-candidate-not-installed'}
    for name,version in sorted(identities):
        if name not in ('sudo','dpkg'):
            continue
        key=name+'='+version
        try:
            result['source_archives'][key]={'version':version,**U['retain_source'](
                name,version,work,env,source_root/name,P['run'])}
        except (ValueError,OSError,subprocess.SubprocessError) as exc:
            result['source_archives'][key]={'version':version,'status':'unavailable','error':type(exc).__name__}


def collect(report, arch, work, evidence, *, retained=None, recover_history=True):
    records, unresolved = observed_packages(report, arch)
    evidence.update(installed=records, unowned_paths=unresolved, bootstrap={'status': 'not-run'},
                    package_authentication='incomplete', loader_binding='unverified')
    evidence['managed_platform']=managed_platform_observation(report,records,arch)
    for name, row in records.items():
        row['status'] = 'vendor-separate' if name in VENDOR else 'unavailable'
    options = {} if retained is None else {'sources': True, 'retain': retained/'current'}
    uri, env = P['prepare_archive'](arch, work, evidence, components=COMPONENTS, **options)
    match_installed(records, arch, work, env, evidence,
                    metadata_only=evidence['managed_platform']['scope']['platform_only'])
    if evidence['managed_platform']['status']=='requires-independent-review':
        evidence['managed_platform']['current_kernel_metadata']=current_kernel_metadata(report,arch,work,env)
    # This is the explicitly selected bootstrap candidate, not an installed
    # or executable root. Keep its independent empty-state solver closure.
    boot = evidence['bootstrap']
    requested = {name:P['exact_candidate'](name, work, env) for name in ('mmdebstrap', 'uidmap', 'apparmor')}
    boot.update(status='resolved', requested=requested)
    plan = P['run'](['/usr/bin/apt-get', '-qq', '--yes', '--download-only', '--print-uris', '--no-install-recommends',
                     'install', *(name+'='+version for name, version in requested.items())], work, env, timeout=60)
    rows = P['download_plan'](plan, arch, requested, uri, components=COMPONENTS)
    boot.update(status='planned', plan=rows, solver_empty_installed_state=True)
    boot['packages'] = P['authenticate_packages']({name: row['version'] for name, row in rows.items()}, arch, work, env,
                                               plan=rows, components=COMPONENTS, location=work/'bootstrap-packages')
    boot['status'] = 'authenticated-candidate-package-bytes'
    if retained is not None:
        # Obtain public bootstrap source material without extracting or running
        # maintainer scripts. Each archive is bound to the signed Sources index.
        boot['source_archives'] = {}
        source_root = retained/'bootstrap-source'
        source_root.mkdir(mode=0o700)
        for row in boot['packages']:
            if row['package'] not in requested:
                continue
            name, version = source_identity(row)
            require(name not in boot['source_archives'], 'duplicate bootstrap source selection')
            try:
                boot['source_archives'][name] = {'version':version, **U['retain_source'](
                    name, version, work, env, source_root/name, P['run'])}
            except (ValueError, OSError, subprocess.SubprocessError) as exc:
                boot['source_archives'][name] = {'version':version, 'status':'unavailable', 'error':type(exc).__name__}
        # Historical package provenance is independent of current advisory
        # freshness. Select exact publishing intervals; never weaken expiry.
        if recover_history:
            collect_history(report,records,arch,work,env,retained,evidence)
        else:
            evidence['historical_archive']={'status':'not-requested',
                'remaining_unavailable':sorted(n for n,r in records.items() if r['status']=='unavailable')}
        current_role_replacements(report,records,arch,work,env,evidence,retained)
        try:
            evidence['ubuntu_cve_feed'] = U['retain_oval'](retained/'noble-cve.oval.xml.bz2',P['run'],work,env)
        except (ValueError, OSError, subprocess.SubprocessError) as exc:
            (retained/'noble-cve.oval.xml.bz2').unlink(missing_ok=True)
            evidence['ubuntu_cve_feed'] = {'status':'unavailable','error':type(exc).__name__}
    evidence['package_authentication'] = 'observed-not-admitted'
    evidence['installed_coverage'] = ('complete-observed-ubuntu-files' if not unresolved and
        all(row['status'] in ('authenticated-file-match','vendor-separate') for row in records.values())
        else 'incomplete')
    scope=evidence['managed_platform']['scope']['exact_role_scope']
    evidence['exact_role_file_coverage']=('complete-observed-ubuntu-files' if not unresolved and
        all(records[name]['status'] in ('authenticated-file-match','vendor-separate') for name in scope)
        else 'incomplete')


def decode_report(raw):
    def unique(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, 'duplicate role report key')
            result[key] = value
        return result
    require(0 < len(raw) <= 4*1024*1024, 'invalid role report size')
    result = json.loads(raw, object_pairs_hook=unique)
    require(type(result) is dict, 'invalid role report object')
    return result


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('arch', choices=R['ARCHES']); p.add_argument('revision'); p.add_argument('tree')
    p.add_argument('run'); p.add_argument('attempt'); p.add_argument('role_report', type=Path)
    p.add_argument('output', type=Path)
    p.add_argument('--evidence-dir', type=Path)
    p.add_argument('--skip-history', action='store_true', help='Do not repeat historical acquisition in a read-only diagnostic')
    a = p.parse_args()
    require(a.role_report.is_file() and not a.role_report.is_symlink() and a.role_report.stat().st_size <= 4*1024*1024,
            'invalid role report')
    raw = a.role_report.read_bytes()
    report = decode_report(raw)
    require(all(re.fullmatch(r'[0-9a-f]{40}', value) for value in (a.revision, a.tree))
            and all(re.fullmatch(r'[1-9][0-9]{0,19}', value) for value in (a.run, a.attempt)),
            'invalid run identity')
    context = {'architecture':a.arch, 'revision':a.revision, 'tree':a.tree, 'run_id':a.run, 'run_attempt':a.attempt}
    require(all(report.get(k)==v for k,v in context.items()) and report.get('kind')=='installed-role-observations'
            and report.get('admission')=='not-qualified', 'mixed role report context')
    evidence = {'format':1, 'kind':'host-input-observations', **context, 'admission':'not-qualified',
                'candidate_execution':'not-run', 'installation':'not-run', 'status':'incomplete',
                'role_report_sha256':hashlib.sha256(raw).hexdigest(), 'evidence':{}}
    if a.evidence_dir is not None:
        a.evidence_dir.mkdir(mode=0o700)
    with tempfile.TemporaryDirectory(prefix='podcairn-host-inputs-') as tmp:
        try:
            collect(report, a.arch, Path(tmp), evidence['evidence'], retained=a.evidence_dir,
                    recover_history=not a.skip_history)
            evidence['status'] = 'observed-not-admitted'
        except (ValueError, KeyError, TypeError, OSError, tarfile.TarError, subprocess.SubprocessError) as exc:
            evidence['failure'] = type(exc).__name__
    with a.output.open('x') as out:
        json.dump(evidence,out,sort_keys=True); out.write('\n')
    return 0 if evidence['status']=='observed-not-admitted' else 1


if __name__ == '__main__':
    raise SystemExit(main())
