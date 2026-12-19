#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic tests of the trusted workspace interface; no daemon is needed."""
import copy
import base64
import gzip
import io
import json
from pathlib import Path
import re
import runpy
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

W = runpy.run_path(str(Path(__file__).with_name('normal-build-workspace.py')))
D = W['digest']; C = W['canonical']; MIB = W['MIB']
TAG = 'podcairn-workspace:' + 'a' * 24
NAME = 'podcairn-workspace-' + 'b' * 24
IMAGE = 'sha256:' + '1' * 64


def fixture(path, arch='amd64', *, config=None, bad_diff=False):
    path.mkdir()
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode='w') as t:
        h = tarfile.TarInfo('synthetic'); h.size = 3; t.addfile(h, io.BytesIO(b'abc'))
    raw = stream.getvalue(); layer = gzip.compress(raw, mtime=0)
    config = config or {'architecture': arch, 'os': 'linux', 'config': {'Env': ['PATH=/usr/bin:/bin'], 'Cmd': ['bash']},
                        'rootfs': {'type': 'layers', 'diff_ids': [D(raw) if not bad_diff else IMAGE]}}
    c = C(config)
    manifest = C({'schemaVersion': 2, 'mediaType': 'application/vnd.oci.image.manifest.v1+json',
                  'config': {'mediaType': 'application/vnd.oci.image.config.v1+json', 'digest': D(c), 'size': len(c)},
                  'layers': [{'mediaType': 'application/vnd.oci.image.layer.v1.tar+gzip', 'digest': D(layer), 'size': len(layer)}]})
    (path/'manifest.json').write_bytes(manifest); (path/'version').write_bytes(b'Directory Transport Version: 1.1\n')
    (path/D(c)[7:]).write_bytes(c); (path/D(layer)[7:]).write_bytes(layer)
    return D(manifest), c, raw, D(layer)


def inspect_fixture(source):
    return {'Image': IMAGE, 'AppArmorProfile':'docker-default',
            'Config': {'User': '65534:65534', 'Entrypoint': ['/bin/bash'], 'Cmd': ['-ec', W['PROBE']],
            'WorkingDir': '/work', 'Env': ['PATH=/usr/bin:/bin', 'HOME=/work', 'LC_ALL=C']},
            'HostConfig': {'NetworkMode': 'none', 'IpcMode': 'private', 'ReadonlyRootfs': True, 'Privileged': False,
            'CapDrop': ['ALL'], 'CapAdd': None, 'SecurityOpt': ['no-new-privileges'], 'PidsLimit': 32,
            'Memory': 256*MIB, 'MemorySwap': 256*MIB, 'NanoCpus': 1000000000, 'ShmSize': 16*MIB,
            'LogConfig': {'Type': 'none'}, 'Tmpfs': copy.deepcopy(W['TMPFS']), 'Ulimits': [
                {'Name': n, 'Soft': v, 'Hard': v} for n,v in [('fsize', MIB), ('core', 0), ('nofile', 64)]]},
            'Mounts': [{'Type': 'bind', 'Source': str(source), 'Destination': '/input', 'RW': False}]}


def installer_fixture(mirror, control, base, bootstrap):
    return {'Image': IMAGE, 'AppArmorProfile':'docker-default',
            'Config': {'User': '0:0', 'Entrypoint': ['/input/bootstrap'], 'Cmd': ['install'], 'WorkingDir': '/',
            'Env': ['PATH=/usr/sbin:/usr/bin:/sbin:/bin','LC_ALL=C','HOME=/root',
                    'DEBIAN_FRONTEND=noninteractive','APT_CONFIG=/input/control/apt.conf']},
            'HostConfig': {'NetworkMode':'none','IpcMode':'private','ReadonlyRootfs':True,'Privileged':False,
            'CapDrop':['ALL'],'CapAdd':list(W['INSTALL_CAPS']),'SecurityOpt':['no-new-privileges'],
            'PidsLimit':128,'Memory':4*1024*MIB,'MemorySwap':4*1024*MIB,'NanoCpus':2_000_000_000,
            'LogConfig':{'Type':'json-file','Config':{'max-size':'4k','max-file':'1'}},
            'StorageOpt':{},'Tmpfs':copy.deepcopy(W['INSTALL_TMPFS']),'Ulimits':[
                {'Name':n,'Soft':v,'Hard':v} for n,v in [('fsize',1024*MIB),('core',0),('nofile',256)]]},
            'Mounts':[{'Type':'bind','Source':str(mirror),'Destination':'/input/mirror','RW':False},
                      {'Type':'bind','Source':str(control),'Destination':'/input/control','RW':False},
                      {'Type':'bind','Source':str(base),'Destination':'/input/base','RW':False},
                      {'Type':'bind','Source':str(bootstrap),'Destination':'/input/bootstrap','RW':False}]}


class Workspace(unittest.TestCase):
    def test_only_prepared_compiler_has_executable_bounded_scratch(self):
        source = Path('/private/synthetic')
        base = W['TMPFS']
        compiled = W['COMPILER_TMPFS']
        self.assertIn('exec', compiled['/work'].split(','))
        self.assertNotIn('exec', base['/work'].split(','))
        self.assertEqual(compiled['/tmp'], base['/tmp'])
        self.assertIn('noexec', compiled['/tmp'].split(','))
        args = W['probe_args'](IMAGE, 'amd64', NAME, source, tmpfs=compiled)
        self.assertIn('/work:' + compiled['/work'], args)
        fixture = inspect_fixture(source)
        with self.assertRaises(ValueError):
            W['inspect_probe'](fixture, IMAGE, source, tmpfs=compiled)
        fixture['HostConfig']['Tmpfs'] = compiled
        W['inspect_probe'](fixture, IMAGE, source, tmpfs=compiled)

    def test_runtime_failure_classifier_reports_only_allowlisted_categories(self):
        classify = W['runtime_failure_category']
        docker = ['/usr/bin/docker', 'create', '--storage-opt', 'size=3G']
        self.assertEqual(classify(docker, b'Error response: storage-opt is not supported'),
                         'storage-limit-unsupported')
        self.assertEqual(classify(docker, b'--storage-opt is only supported with xfs pquota'),
                         'storage-limit-unsupported')
        self.assertEqual(classify(docker, b'overlay2 does not support per-container size'),
                         'storage-limit-unsupported')
        self.assertEqual(classify(docker, b'Error response for /private/runner/path: denied'),
                         'unclassified')
        self.assertEqual(classify(docker, b'storage driver overlay2: size only supports XFS with quota'),
                         'storage-limit-unsupported')
        self.assertEqual(classify(['/usr/bin/docker', 'start'], b'storage-opt unsupported'),
                         'unclassified')
        self.assertNotIn(b'/private/runner/path', classify(docker, b'/private/runner/path denied').encode())

    def test_host_runtime_requires_enforced_security_facilities(self):
        valid = ['name=seccomp,profile=builtin', 'name=apparmor', 'name=cgroupns']
        self.assertEqual(W['host_security_options'](valid), valid)
        for invalid in ([], ['name=seccomp'], ['name=apparmor'], ['name=seccomp','name=apparmor','name=rootless'],
                        ['name=seccomp','name=apparmor','name=userns'], ['name=seccomp','name=apparmor',None]):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                W['host_security_options'](invalid)

    def test_verified_mirror_archive_is_relative_bounded_and_exact(self):
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp); mirror=root/'mirror'; mirror.mkdir()
            (mirror/'dists').mkdir(); (mirror/'dists'/'InRelease').write_bytes(b'signed')
            (mirror/'pool').mkdir(); (mirror/'pool'/'package.deb').write_bytes(b'package')
            output=root/'mirror.tar'
            receipt=W['archive_verified_mirror'](mirror,output)
            self.assertEqual(receipt['sha256'], W['digest'](output.read_bytes()).removeprefix('sha256:'))
            with tarfile.open(output) as tar:
                self.assertEqual(tar.getnames(), ['dists/InRelease','pool/package.deb'])
                self.assertEqual(tar.extractfile('dists/InRelease').read(), b'signed')
                self.assertEqual(tar.extractfile('pool/package.deb').read(), b'package')
            extracted=root/'verified-mirror'
            self.assertEqual(W['verify_mirror_archive'](output,receipt,extracted), 'sha256:'+receipt['sha256'])
            self.assertEqual((extracted/'pool/package.deb').read_bytes(), b'package')
            self.assertEqual(extracted.stat().st_mode & 0o777,0o555)
            self.assertEqual((extracted/'pool').stat().st_mode & 0o777,0o555)
            self.assertEqual((extracted/'dists'/'InRelease').stat().st_mode & 0o777,0o444)
            self.assertEqual((extracted/'pool'/'package.deb').stat().st_mode & 0o777,0o444)
            with self.assertRaises(ValueError): W['verify_mirror_archive'](output,receipt,extracted)

    def test_verified_mirror_archive_rejects_unexpected_files_and_links(self):
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp); mirror=root/'mirror'; mirror.mkdir()
            (mirror/'unexpected.txt').write_text('synthetic')
            with self.assertRaises(ValueError): W['archive_verified_mirror'](mirror,root/'out.tar')
            (mirror/'unexpected.txt').unlink()
            (mirror/'alias.deb').symlink_to('/etc/passwd')
            with self.assertRaises(ValueError): W['archive_verified_mirror'](mirror,root/'out.tar')

    def test_verified_mirror_archive_enforces_byte_limit(self):
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp); mirror=root/'mirror'; mirror.mkdir()
            (mirror/'package.deb').write_bytes(b'package')
            with patch.dict(W['archive_verified_mirror'].__globals__, {'MIRROR_LIMIT': 1}):
                with self.assertRaises(ValueError): W['archive_verified_mirror'](mirror,root/'out.tar')
            self.assertFalse((root/'out.tar').exists())

    def test_verified_mirror_rejects_tampered_receipt_and_traversal(self):
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp); mirror=root/'mirror'; mirror.mkdir()
            (mirror/'package.deb').write_bytes(b'package')
            archive=root/'mirror.tar'; receipt=W['archive_verified_mirror'](mirror,archive)
            altered=copy.deepcopy(receipt); altered['files'][0]['sha256']='0'*64
            with self.assertRaises(ValueError): W['verify_mirror_archive'](archive,altered,root/'bad-content')
            traversal=copy.deepcopy(receipt); traversal['files'][0]['path']='../package.deb'
            with self.assertRaises(ValueError): W['verify_mirror_archive'](archive,traversal,root/'bad-path')
            self.assertFalse((root/'bad-content').exists())
            self.assertFalse((root/'bad-path').exists())

    def test_exact_base_wrapper_both_architectures(self):
        for arch in W['ARCHES']:
            with self.subTest(arch=arch), tempfile.TemporaryDirectory() as temp:
                root = Path(temp); expected, c, raw, _ = fixture(root/'input', arch)
                report = W['base_load_archive'](root/'input', expected, arch, TAG, root/'load.tar')
                self.assertEqual(report, {'manifest': expected, 'config': D(c), 'diff_ids': [D(raw)], 'expanded_bytes': len(raw),
                                          'runtime_config': {'Env': ['PATH=/usr/bin:/bin'], 'Cmd': ['bash']}})
                with tarfile.open(root/'load.tar') as tar:
                    self.assertEqual(set(tar.getnames()), {'manifest.json', D(c)[7:]+'.json', 'layer-0.tar'})
                    self.assertEqual(tar.extractfile('layer-0.tar').read(), raw)
                    self.assertEqual(tar.extractfile(D(c)[7:]+'.json').read(), c)
                    self.assertEqual(json.load(tar.extractfile('manifest.json'))[0]['RepoTags'], [TAG])

    def test_substituted_or_invalid_base_refused(self):
        for mutation in ('manifest', 'layer', 'extra', 'missing', 'symlink', 'wrong-arch', 'diffid', 'bad-tag'):
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as temp:
                root = Path(temp); path = root/'input'
                expected, c, _, layer = fixture(path, bad_diff=mutation=='diffid')
                if mutation == 'manifest': (path/'manifest.json').write_bytes(b'{}')
                if mutation == 'layer': (path/layer[7:]).write_bytes(b'bad')
                if mutation == 'extra': (path/'unexpected').touch()
                if mutation == 'missing': (path/layer[7:]).unlink()
                if mutation == 'symlink':
                    (path/layer[7:]).rename(root/'original'); (path/layer[7:]).symlink_to(root/'original')
                with self.assertRaises((ValueError, OSError)):
                    W['base_load_archive'](path, expected, 'arm64' if mutation=='wrong-arch' else 'amd64',
                                           'other:tag' if mutation=='bad-tag' else TAG, root/'load.tar')
                self.assertFalse((root/'load.tar').exists())

    def test_unexpected_base_config(self):
        for field,value in [('Volumes', {'/x':{}}), ('OnBuild',['RUN true']), ('Healthcheck', {'Test':['CMD','true']}),
                            ('Entrypoint',['/bin/true']), ('User','1'), ('Env',['TOKEN=synthetic'])]:
            with self.subTest(field=field):
                config={'architecture':'amd64','os':'linux','rootfs':{'type':'layers','diff_ids':[IMAGE]},'config':{field:value}}
                with self.assertRaises(ValueError): W['base_config'](C(config),'amd64',1)

    def test_oci_optional_descriptor_metadata(self):
        raw=b'config'; value={'mediaType':'application/vnd.oci.image.config.v1+json','digest':D(raw),'size':len(raw),
                            'data':base64.b64encode(raw).decode(),'platform':{'os':'linux','architecture':'amd64'}}
        self.assertEqual(W['descriptor'](value,W['CONFIGS'],1024),(D(raw),len(raw)))
        value['data']=base64.b64encode(b'wrong!').decode()
        with self.assertRaises(ValueError): W['descriptor'](value,W['CONFIGS'],1024)

    def test_checked_base_status_tar(self):
        class Runtime:
            def __init__(self, names): self.names=names
            def docker(self,*args,**kwargs):
                self.assertion=args==('cp','c'*64+':/var/lib/dpkg/status','-')
                if not self.assertion: raise AssertionError(args)
                stream=io.BytesIO()
                with tarfile.open(fileobj=stream,mode='w') as t:
                    for n in self.names:
                        h=tarfile.TarInfo(n); h.size=1; t.addfile(h,io.BytesIO(b'a'))
                return stream.getvalue()
        self.assertEqual(W['read_base_status'](Runtime(['status']),'c'*64),b'a')
        for names in (['../status'],['status','extra'],[]):
            with self.assertRaises(ValueError): W['read_base_status'](Runtime(names),'c'*64)

    def test_base_archive_set_preserves_metadata_and_rejects_unsafe_members(self):
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp); base=root/'base'; base.mkdir()
            for name in W['BASE_ROOT_DIRS']:
                with tarfile.open(base/(name+'.tar'),'w') as archive:
                    if name=='usr':
                        root_member=tarfile.TarInfo('./'); root_member.type=tarfile.DIRTYPE; root_member.mode=0o755
                        archive.addfile(root_member)
                        directory=tarfile.TarInfo('./bin'); directory.type=tarfile.DIRTYPE; directory.mode=0o755
                        archive.addfile(directory)
                        file=tarfile.TarInfo('bin/tool'); file.mode=0o4755; file.size=9; file.uid=120; file.gid=121
                        archive.addfile(file,io.BytesIO(b'synthetic'))
                        link=tarfile.TarInfo('tool'); link.type=tarfile.SYMTYPE; link.linkname='bin/tool'
                        archive.addfile(link)
            receipt=W['validate_tree'](base,1024*1024)
            self.assertEqual(receipt['entries'],3)
            self.assertEqual(receipt['bytes'],9)
            self.assertEqual(set(receipt['archives']),{name+'.tar' for name in W['BASE_ROOT_DIRS']})
            with tarfile.open(base/'usr.tar','w') as archive:
                link=tarfile.TarInfo('lib/tool'); link.type=tarfile.SYMTYPE; link.linkname='/usr/lib/../bin/tool'
                archive.addfile(link)
            self.assertEqual(W['validate_tree'](base,1024*1024)['entries'],1)
            with tarfile.open(base/'usr.tar','w') as archive:
                link=tarfile.TarInfo('bin/tool'); link.type=tarfile.SYMTYPE; link.linkname='../../bin/tool'
                archive.addfile(link)
            self.assertEqual(W['validate_tree'](base,1024*1024)['entries'],1)
            with tarfile.open(base/'usr.tar','w') as archive:
                link=tarfile.TarInfo('alias'); link.type=tarfile.SYMTYPE; link.linkname='/tmp'
                archive.addfile(link)
                bad=tarfile.TarInfo('alias/marker'); bad.size=1
                archive.addfile(bad,io.BytesIO(b'x'))
            with self.assertRaises(ValueError): W['validate_tree'](base,1024*1024)

    def test_installer_script_does_not_copy_base_twice(self):
        imports={'debian':'20261215T204305Z','debian-security':'20261215T204305Z'}
        packages=[{'name':'gcc','version':'14.2.0-1','architecture':'amd64'}]
        command,_=W['installer_script']('amd64',packages,imports)
        self.assertNotIn('cp -a',command)
        self.assertIn('stat -f -c %T /usr',command)
        self.assertNotIn('16#',command)
        self.assertIn("grep -Eiq '^CapEff:[[:space:]]+0*db$' /proc/self/status",command)
        result=subprocess.run(['/bin/dash','-n'],input=command,text=True,capture_output=True,check=False)
        self.assertEqual(result.returncode,0,result.stderr)

    def test_workspace_bootstrap_build_uses_repository_root(self):
        self.assertEqual(W['ROOT'], Path(__file__).resolve().parents[1])

    def test_bootstrap_failure_class_is_allowlisted(self):
        classify=W['bootstrap_failure_class']
        self.assertEqual(classify(b'unsafe pinned base link\n'),'unsafe pinned base link')
        self.assertEqual(classify(b'/private/path denied\n'),'unclassified')
        self.assertEqual(classify(b'Docker daemon message\nunsafe pinned base link\n'), 'unsafe pinned base link')
        self.assertEqual(classify(b'cannot start bounded package transaction (permission-denied)'),
                         'cannot start bounded package transaction (permission-denied)')
        with self.assertRaises(ValueError): classify(b'x'*4097)

    def test_bootstrap_readiness_requires_one_exact_sentinel(self):
        ready=W['bootstrap_ready']
        self.assertTrue(ready(b'workspace-bootstrap-ready\n'))
        self.assertTrue(ready(b'workspace-bootstrap-ready\n'+b'x'*5000))
        self.assertFalse(ready(b'workspace-bootstrap-ready\nworkspace-bootstrap-ready\n'))
        self.assertFalse(ready(b'other output\n'))

    def test_installer_failure_class_reports_only_known_phase(self):
        classify=W['installer_failure_class']
        self.assertEqual(classify(b'workspace-phase-apt-install\n'), 'workspace-phase-apt-install')
        self.assertEqual(classify(b'/private/path denied\n'), 'unclassified')

    def test_installer_error_class_reduces_package_diagnostics(self):
        classify=W['installer_error_class']
        cases=((b"E: The repository 'file:/private/input' does not have a Release file",'release-metadata'),
               (b'NO_PUBKEY 0123456789ABCDEF','signature-key-unavailable'),
               (b'EXPKEYSIG 0123456789ABCDEF','signature-key-expired'),
               (b'BADSIG 0123456789ABCDEF','signature-invalid'),
               (b'signature verification failed','signature-check-failed'),
               (b'The Release file is not signed','release-not-signed'),
               (b"Signed file isn't valid, got 'NODATA'",'signed-release-missing'),
               (b'Hash Sum mismatch /private/file','index-hash'),
               (b'Could not resolve host','unexpected-network'),
               (b'Permission denied /private/input','file-permission'),
               (b'No space left on device','resource-exhausted'),
               (b'Unable to locate package synthetic','package-selection'),
               (b'Failed to fetch file:/private/package.deb','package-download-failed'),
               (b'Could not open lock file /private/lock','package-lock-failed'),
               (b"trying to overwrite '/usr/bin/synthetic', which is also in package fixture",'package-file-conflict'),
               (b'E: Sub-process /usr/bin/dpkg returned an error code (1)','package-script-or-configuration-failed'),
               (b'workspace-phase-apt-install\ndpkg: error processing package synthetic (--configure): post-installation script subprocess returned error exit status 1\nsystemctl failed\nE: Sub-process /usr/bin/dpkg returned an error code (1)',
                'package-script-or-configuration-failed;signals=postinst,service-manager'),
               (b'workspace-phase-apt-update\nsystemctl warning\nworkspace-phase-apt-install\nE: Sub-process /usr/bin/dpkg returned an error code (1)',
                'package-script-or-configuration-failed'),
               (b'workspace-phase-apt-install\ndpkg: error processing package synthetic (--configure): post-installation script subprocess returned error exit status 1\nsetcap: failed to set capabilities: Operation not permitted\nE: Sub-process /usr/bin/dpkg returned an error code (1)',
                'package-script-or-configuration-failed;signals=postinst,operation-not-permitted,capability-operation'),
               (b'workspace-phase-apt-install\ndpkg: error processing package synthetic (--configure): pre-installation script subprocess returned error exit status 1\nchown: changing ownership: Operation not permitted\nE: Sub-process /usr/bin/dpkg returned an error code (1)',
                'package-script-or-configuration-failed;signals=preinst,operation-not-permitted,ownership-operation'),
               (b'workspace-phase-apt-install\ndpkg: error processing package synthetic (--configure): pre-installation script subprocess returned error exit status 1\nPermission denied /tmp/synthetic\nE: Sub-process /usr/bin/dpkg returned an error code (1)',
                'package-script-or-configuration-failed;signals=preinst,permission-denied,temporary-path-reference'),
               (b'workspace-phase-apt-install\nCannot execute /tmp/synthetic: Permission denied\nE: Sub-process /usr/bin/dpkg returned an error code (1)',
                'package-script-or-configuration-failed;signals=permission-denied,execution-restriction,temporary-path-reference'),
               (b'Errors were encountered while processing: synthetic','package-script-or-configuration-failed'),
               (b'E: Internal error, No file name for synthetic:amd64','package-archive-selection-failed'),
               (b'E: Packages were downgraded and -y was used without --allow-downgrades.','package-downgrade-rejected'),
               (b'E: Packages need to be removed but removal is disabled.','package-removal-required'),
               (b'E: Unable to correct problems, you have held broken packages.','package-configuration-failed'),
               (b'E: Error, pkgProblemResolver::Resolve generated breaks', 'package-solver-conflict'),
               (b'E: Some packages could not be installed', 'package-configuration-failed'),
               (b'E: Dependency constraints could not install fixture', 'package-configuration-failed'),
               (b'E: Package fixture but it is not installable','package-dependency-unavailable'),
               (b"E: Version 'synthetic' for 'fixture' was not found",'package-version-unavailable'),
               (b'E: Cannot process archive /private/runner/path while staging fixture',
                'package-manager-rejected;signals=archive,operation-cannot'),
               (b'E: Could not find fixture package at /private/runner/path',
                'package-manager-rejected;signals=selection,package,operation-could-not'),
               (b'workspace-phase-apt-update\nworkspace-phase-apt-install\nE: unknown rejection',
                'package-manager-rejected'),
               (b'ordinary apt output','no-error-signal'))
        for output,expected in cases:
            with self.subTest(expected=expected):
                result=classify(output)
                self.assertEqual(result,expected)
                self.assertNotIn('/private',result)

    def test_exec_failures_are_safe_allowlisted_classes(self):
        classify=W['runtime_failure_category']
        docker=['/usr/bin/docker','exec','a'*64,'/bin/sh']
        cases=((b'container abc is not running','container-not-running'),
               (b'OCI runtime exec failed: unable to start container process: stat /private/bin/sh: no such file or directory: unknown',
                'exec-process-missing'),
               (b'OCI runtime exec failed: permission denied at /private/path','exec-permission-denied'),
               (b'OCI runtime exec failed: unable to start container process','exec-runtime-start-failed'),
               (b'/private/daemon/detail failed','unclassified'))
        for raw,expected in cases:
            with self.subTest(expected=expected):
                result=classify(docker,raw)
                self.assertEqual(result,expected)
                self.assertNotIn('/private',result)
        # Docker/OCI frontends have emitted the same fixed errors on either
        # stream; classification accepts the already bounded combined bytes.
        self.assertEqual(classify(docker,b'OCI runtime exec failed: unable to start container process'),
                         'exec-runtime-start-failed')

    def test_duplicate_json_rejected(self):
        with self.assertRaises(ValueError): W['decode'](b'{"a":1,"a":2}')

    def test_fixed_probe_args(self):
        args=W['probe_args'](IMAGE,'amd64',NAME,Path('/private/input'))
        self.assertIn('--read-only',args); self.assertIn('--pull',args); self.assertIn('never',args)
        self.assertNotIn('--privileged',args); self.assertNotIn('--cap-add',args)
        self.assertEqual(args[-3:], [IMAGE,'-ec',W['PROBE']])
        with self.assertRaises(ValueError): W['probe_args'](IMAGE,'amd64',NAME,Path('/input,readonly'))

    def test_installer_is_signed_offline_and_bounded(self):
        imports={'debian':'20261215T204305Z','debian-security':'20261215T204305Z'}
        packages=[{'name':'gcc','version':'14.2.0-1','architecture':'amd64'}]
        command,sources=W['installer_script']('amd64',packages,imports)
        self.assertIn('/usr/bin/apt-get -qq --no-install-recommends --no-remove -y install gcc=14.2.0-1',command)
        self.assertNotIn('--allow-unauthenticated',command)
        self.assertNotIn('--allow-downgrades',command)
        args,_,_=W['install_args'](IMAGE,'amd64','podcairn-installer-'+'0'*24,Path('/private/mirror'),Path('/private/control'),
                                   Path('/private/base'),Path('/private/bootstrap'),
                                   {'packages':packages},imports)
        self.assertIn('--network',args)
        self.assertEqual(args[args.index('--network')+1],'none')
        self.assertIn('NoNewPrivs',command)
        self.assertIn('CapBnd',command)
        self.assertIn("path=/usr",command)
        self.assertNotIn('TMPDIR=/var/tmp',command)
        self.assertIn('rw,exec,nosuid,nodev',W['INSTALL_TMPFS']['/usr'])
        self.assertIn('noexec',W['INSTALL_TMPFS']['/tmp'])
        self.assertNotIn('noexec',W['INSTALL_TMPFS']['/var'])
        self.assertIn('signed-by=/input/mirror/archive-keyring.gpg',sources)
        self.assertIn('file:/input/mirror/archive/debian/20261215T204305Z',sources)
        self.assertIn('policy_created=0',command)
        self.assertIn('cmp -s /input/control/policy-rc.d /usr/sbin/policy-rc.d',command)
        self.assertIn('install -m 0555 /input/control/policy-rc.d /usr/sbin/policy-rc.d',command)
        self.assertIn('workspace-phase-service-policy',command)
        self.assertIn('if [ "$policy_created" = 1 ]; then rm -f /usr/sbin/policy-rc.d; fi',command)
        self.assertEqual(len(sources.splitlines()),3)
        with self.assertRaises(ValueError):
            W['installer_script']('amd64',packages+packages,imports)
        with tempfile.TemporaryDirectory() as temp:
            root=Path(temp); control=root/'control'
            W['write_installer_control'](control,'amd64',sources,command)
            config=(control/'apt.conf').read_text()
            self.assertIn('AllowUnauthenticated "false"',config)
            self.assertIn('sourcelist "/input/control/sources.list"',config)
            self.assertEqual((control/'sources.list').read_text(),sources)
            self.assertEqual((control/'installer.sh').read_text(),command)
            self.assertEqual((control/'installer.sh').stat().st_mode & 0o777,0o400)
            self.assertEqual((control/'policy-rc.d').read_bytes(),b'#!/bin/sh\nexit 101\n')
            self.assertEqual((control/'policy-rc.d').stat().st_mode & 0o777,0o555)
            base=root/'base'; base.mkdir(); bootstrap=root/'bootstrap'; bootstrap.write_bytes(b'synthetic')
            args,_,container_script=W['install_args'](IMAGE,'amd64','podcairn-installer-'+'b'*24,
                                     root/'mirror',control,base,bootstrap,{'packages':packages},imports)
            self.assertEqual(container_script,command)
            self.assertEqual(args[-1],'install')
            self.assertIn('--network',args); self.assertIn('none',args)
            self.assertIn('--read-only',args); self.assertNotIn('--storage-opt',args)
            self.assertEqual(args[args.index('--workdir')+1], '/')
            self.assertEqual(W['INSTALL_TMPFS_BYTES'], sum(int(re.search(r'size=(\d+)m',x).group(1))*MIB
                                                            for x in W['INSTALL_TMPFS'].values()))
            self.assertLessEqual(W['INSTALL_TMPFS_BYTES'],3*1024*MIB)
            fixture=installer_fixture(root/'mirror',control,base,bootstrap)
            W['inspect_installer'](fixture,IMAGE,root/'mirror',control,base,bootstrap,'amd64')
            prefixed=copy.deepcopy(fixture)
            prefixed['HostConfig']['CapAdd']=['CAP_'+name.lower() for name in W['INSTALL_CAPS']]
            W['inspect_installer'](prefixed,IMAGE,root/'mirror',control,base,bootstrap,'amd64')
            created=copy.deepcopy(fixture); created['AppArmorProfile']=''
            W['inspect_installer'](created,IMAGE,root/'mirror',control,base,bootstrap,'amd64',check_apparmor=False)
            with self.assertRaises(ValueError):
                W['inspect_installer'](created,IMAGE,root/'mirror',control,base,bootstrap,'amd64',check_apparmor=True)
            for key,value in [('NetworkMode','host'),('Privileged',True),('Memory',0),('StorageOpt',{'size':'3G'}),
                              ('ReadonlyRootfs',False)]:
                row=copy.deepcopy(fixture); row['HostConfig'][key]=value
                with self.subTest(key=key),self.assertRaises(ValueError):
                    W['inspect_installer'](row,IMAGE,root/'mirror',control,base,bootstrap,'amd64')
            row=copy.deepcopy(fixture); row['HostConfig']['NetworkMode']='host'
            with self.assertRaisesRegex(ValueError,'isolation'):
                W['inspect_installer'](row,IMAGE,root/'mirror',control,base,bootstrap,'amd64')
            row=copy.deepcopy(fixture); row['AppArmorProfile']='unconfined'
            with self.assertRaises(ValueError): W['inspect_installer'](row,IMAGE,root/'mirror',control,base,bootstrap,'amd64')

    def test_exact_inspection(self):
        source=Path('/private/input'); W['inspect_probe'](inspect_fixture(source), IMAGE,source)
        created=inspect_fixture(source); created['AppArmorProfile']=''
        W['inspect_probe'](created,IMAGE,source,check_apparmor=False)
        with self.assertRaises(ValueError): W['inspect_probe'](created,IMAGE,source,check_apparmor=True)
        managed=inspect_fixture(source)
        managed['Mounts'].extend({'Type':'bind','Source':f'/var/lib/docker/containers/{"c"*64}/{name.lstrip("/")}',
                                  'Destination':name,'RW':False} for name in sorted(W['RUNTIME_MOUNTS']))
        managed['Mounts'].append({'Type':'tmpfs','Source':'shm','Destination':'/dev/shm','RW':True})
        W['inspect_probe'](managed, IMAGE, source)
        for field,value in [('NetworkMode','host'), ('IpcMode','host'), ('PidMode','host'), ('UsernsMode','host'),
                            ('Privileged',True), ('CapAdd',['SYS_ADMIN']), ('ReadonlyRootfs',False), ('Memory',0),
                            ('MemorySwap',-1), ('PidsLimit',-1), ('SecurityOpt',['seccomp=unconfined']), ('Tmpfs',{}),
                            ('Devices',[{}]), ('PortBindings',{'123':[]}), ('LogConfig',{'Type':'json-file'})]:
            with self.subTest(field=field):
                row=inspect_fixture(source); row['HostConfig'][field]=value
                with self.assertRaises(ValueError): W['inspect_probe'](row,IMAGE,source)
        for mutation in ('mount','socket','env','image','apparmor','user','cmd','limits'):
            with self.subTest(mutation=mutation):
                row=inspect_fixture(source)
                if mutation=='mount': row['Mounts'][0]['RW']=True
                if mutation=='socket': row['Mounts'].append({'Type':'bind','Source':'/var/run/docker.sock','Destination':'/var/run/docker.sock','RW':True})
                if mutation=='env': row['Config']['Env'].append('GITHUB_TOKEN=synthetic')
                if mutation=='image': row['Image']='sha256:'+'2'*64
                if mutation=='apparmor': row['AppArmorProfile']='unconfined'
                if mutation=='user': row['Config']['User']='0'
                if mutation=='cmd': row['Config']['Cmd']=['true']
                if mutation=='limits': row['HostConfig']['Ulimits'].pop()
                with self.assertRaises(ValueError): W['inspect_probe'](row,IMAGE,source)

    def test_probe_success_and_failure_cleanup(self):
        class Runtime:
            def __init__(self, path, fail): self.path=path; self.fail=fail; self.exists=False
            def docker(self,*args,**kwargs):
                if args[0]=='create': self.exists=True; return b'c'*64+b'\n'
                if args[0]=='start': return b'bad\n' if self.fail else b'normal-workspace-controls-ok\n'
                if args[0]=='rm': self.exists=False; return b''
                if args[:2]==('container','ls'): return b'' if not self.exists else b'c'*64
                raise AssertionError(args)
            def inspect(self,kind,value):
                row=inspect_fixture(self.path/'input'); row['State']={'Status':'exited','ExitCode':0,'OOMKilled':False}
                return row
            def command(self,args,**kwargs):
                if not self.exists: return 1,b''
                return 0,C([{'Image':IMAGE,'Id':'c'*64,'Config':{'Labels':{'org.podcairn.workspace':'synthetic'}}}])
        for fail in (True,False):
            with tempfile.TemporaryDirectory() as temp:
                r=Runtime(Path(temp),fail); receipt={}
                if fail:
                    with self.assertRaises(ValueError): W['probe'](r,'amd64',IMAGE,Path(temp),receipt)
                    self.assertNotIn('effective_controls',receipt)
                else:
                    W['probe'](r,'amd64',IMAGE,Path(temp),receipt)
                    self.assertTrue(receipt['effective_controls'])
                self.assertFalse(r.exists); self.assertTrue(receipt['teardown'])


class RefusalReason(unittest.TestCase):
    def test_only_bounded_checked_refusals_are_surfaced(self):
        reason = W['refusal_reason']
        self.assertEqual(reason(ValueError('build runtime outside the reviewed tool branches')), 'build runtime outside the reviewed tool branches')
        self.assertEqual(reason(ValueError('offline package transaction failed (status=exited,exit=100,oom=False,bootstrap=none,phase=solver,diagnostic=none)')),
                         'offline package transaction failed (status=exited,exit=100,oom=False,bootstrap=none,phase=solver,diagnostic=none)')
        self.assertIsNone(reason(OSError('/home/runner/secret path')))
        self.assertIsNone(reason(ValueError('bad /home/runner/path')))
        self.assertIsNone(reason(ValueError('x' * 401)))
        self.assertIsNone(reason(ValueError(b'bytes')))
        self.assertIsNone(reason(KeyError('token')))
        # Allowed characters alone are not enough: the text must be written in the tool.
        self.assertIsNone(reason(ValueError('SYNTHETICtoken123')))
        self.assertIsNone(reason(ValueError('build runtime outside the reviewed tool branches SYNTHETICtoken123')))
        self.assertIsNone(reason(ValueError('unexpected actual workspace configuration: a b')))
        self.assertEqual(reason(ValueError('unexpected actual workspace configuration: user,cmd')),
                         'unexpected actual workspace configuration: user,cmd')
        self.assertTrue(all(p.pattern not in (W['SLOT'], W['LIST_SLOT']) for p in W['REFUSALS']))


class ImageStore(unittest.TestCase):
    RECEIPT = {'config': 'sha256:' + 'a' * 64, 'diff_ids': ['sha256:' + 'b' * 64],
               'runtime_config': {'Env': ['PATH=/usr/bin:/bin'], 'Cmd': ['bash'], 'Entrypoint': None,
                                  'User': None, 'WorkingDir': None}}
    IMAGE = {'Id': 'sha256:' + 'a' * 64, 'Os': 'linux', 'Architecture': 'amd64',
             'RootFS': {'Layers': ['sha256:' + 'b' * 64]},
             'Config': {'Env': ['PATH=/usr/bin:/bin'], 'Cmd': ['bash'], 'User': '', 'WorkingDir': ''}}

    def test_store_classification(self):
        store = W['image_store']
        self.assertEqual(store({'Driver': 'overlayfs',
                                'DriverStatus': [['driver-type', 'io.containerd.snapshotter.v1']]}), 'containerd')
        self.assertEqual(store({'Driver': 'overlay2', 'DriverStatus': [['Backing Filesystem', 'extfs']]}), 'classic')
        for info in ({}, {'Driver': 'overlay2', 'DriverStatus': 'driver-type'}, {'Driver': 'btrfs'}):
            with self.subTest(info=info), self.assertRaises(ValueError):
                store(info)

    def test_classic_store_binds_config_digest(self):
        verify = W['loaded_base_identity']
        self.assertEqual(verify(self.IMAGE, self.RECEIPT, 'amd64', 'classic'), self.IMAGE['Id'])
        with self.assertRaises(ValueError):
            verify(dict(self.IMAGE, Id='sha256:' + 'c' * 64), self.RECEIPT, 'amd64', 'classic')

    def test_containerd_store_binds_exact_content(self):
        verify = W['loaded_base_identity']
        manifest = dict(self.IMAGE, Id='sha256:' + 'c' * 64)
        self.assertEqual(verify(manifest, self.RECEIPT, 'amd64', 'containerd'), manifest['Id'])
        for variant in (dict(manifest, Architecture='arm64'), dict(manifest, Os='windows'),
                        dict(manifest, RootFS={'Layers': ['sha256:' + 'd' * 64]}),
                        dict(manifest, Config=dict(manifest['Config'], Cmd=['sh'])),
                        dict(manifest, Config=dict(manifest['Config'], Env=['PATH=/tmp'])),
                        dict(manifest, Id='not-a-digest')):
            with self.subTest(variant=variant), self.assertRaises(ValueError):
                verify(variant, self.RECEIPT, 'amd64', 'containerd')
        with self.assertRaises(ValueError):
            verify(manifest, self.RECEIPT, 'amd64', 'unknown')

    def test_unset_base_fields_cannot_be_injected(self):
        verify = W['loaded_base_identity']
        for store, image in (('classic', self.IMAGE), ('containerd', dict(self.IMAGE, Id='sha256:' + 'c' * 64))):
            for key, value in (('User', 'root'), ('Entrypoint', ['/bin/sh']), ('Healthcheck', {'Test': ['CMD']}),
                               ('Volumes', {'/v': {}})):
                with self.subTest(store=store, key=key), self.assertRaises(ValueError) as caught:
                    verify(dict(image, Config=dict(image['Config'], **{key: value})), self.RECEIPT, 'amd64', store)
                self.assertEqual(W['refusal_reason'](caught.exception), 'loaded base config differs: ' + key)

class OwnTag(unittest.TestCase):
    class Runtime:
        def __init__(self, image_id):
            self.image_id, self.removed = image_id, []

        def command(self, args, check=True):
            if self.image_id is None:
                return 1, b''
            return 0, json.dumps([{'Id': self.image_id}]).encode()

        def docker(self, *args, **kwargs):
            self.removed.append(args)
            return b''

    def test_only_a_tag_naming_the_verified_image_is_removed(self):
        bound = 'sha256:' + 'a' * 64
        for image_id, expected_bound, result, removed in (
                (None, bound, None, []),
                ('sha256:' + 'b' * 64, bound, False, []),
                (bound, None, False, []),
                (bound, bound, True, [('image', 'rm', 'podcairn-workspace:own')])):
            runtime = self.Runtime(image_id)
            with self.subTest(image_id=image_id, bound=expected_bound):
                self.assertIs(W['remove_own_tag'](runtime, 'podcairn-workspace:own', expected_bound), result)
                self.assertEqual(runtime.removed, removed)


class ReviewedBranches(unittest.TestCase):
    REVIEW = {'branches': {'docker': '29', 'containerd': '2.4', 'runc': '1.5'}}

    def observed(self, **changes):
        versions = {'client': '29.4.2', 'server': '29.4.2', 'containerd': 'v2.4.3', 'runc': '1.5.3'}
        versions.update(changes)
        return {'versions': versions}

    def test_patch_updates_within_reviewed_branches_pass(self):
        self.assertTrue(W['maintained_runtime'](self.observed(), self.REVIEW))
        self.assertTrue(W['maintained_runtime'](self.observed(server='29.5.0', containerd='2.4.9', runc='1.5.10'), self.REVIEW))

    def test_branch_changes_need_a_new_review(self):
        for change in ({'containerd': '3.0.0'}, {'containerd': 'v2.5.0'}, {'runc': '2.0.0'}, {'runc': '1.6.0'},
                       {'client': '30.0.0'}, {'server': '28.5.1'}, {'runc': None}, {'containerd': 'v2.4'}):
            with self.subTest(change=change):
                self.assertFalse(W['maintained_runtime'](self.observed(**change), self.REVIEW))

    def test_tracked_review_names_the_branches(self):
        self.assertTrue(W['maintained_runtime'](self.observed()))


if __name__ == '__main__': unittest.main()
