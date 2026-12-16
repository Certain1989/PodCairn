#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Local boundary tests for candidate Debian input resolution."""
import importlib.util
import json
import os
import platform
import shutil
from pathlib import Path
import unittest
import subprocess
import tempfile
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('debian_inputs', Path(__file__).with_name('debian-inputs.py'))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Inputs(unittest.TestCase):
    def test_production_and_recipient_package_roots(self):
        script = Path(__file__).with_name('debian-provision.sh')
        def roots(role, arch, profile):
            return subprocess.run(['bash', '-c', 'source "$1"; package_roots "$2" "$3" "$4"',
                                   'roots', str(script), role, arch, profile],
                                  capture_output=True, text=True, timeout=5)
        extra = {'dpkg-dev', 'bison', 'gawk', 'texinfo'}
        native = {'ca-certificates', 'gcc', 'libc6-dev', 'make', 'binutils', 'linux-libc-dev',
                  'patch', 'xz-utils', 'gpg', 'gpg-agent', 'gnupg-utils', 'python3'}
        for arch in ('amd64', 'arm64'):
            with self.subTest(arch=arch):
                expected = native | ({'nasm'} if arch == 'amd64' else set())
                for role, profile, wanted in (('native', 'build', expected),
                        ('native', 'recipient', expected | extra), ('go', 'build', {'ca-certificates'})):
                    r = roots(role, arch, profile)
                    self.assertEqual(r.returncode, 0, r.stderr)
                    self.assertEqual(set(r.stdout.splitlines()), wanted)
                    self.assertEqual(len(r.stdout.splitlines()), len(wanted))
        for role, arch, profile in (('go', 'amd64', 'recipient'), ('native', 'i386', 'build'),
                                    ('native', 'amd64', 'other'), ('other', 'arm64', 'build')):
            r = roots(role, arch, profile)
            self.assertNotEqual(r.returncode, 0)
            self.assertEqual(r.stdout, '')

    def test_select_exact_import(self):
        cutoff = m.stamp('20261215T235959Z')
        def listing(archive, *values):
            return json.dumps({'_comment': 'fixture', 'result': {archive: list(values)}}).encode()
        self.assertEqual(m.resolve_import(listing('debian', '20261215T021504Z',
                         '20261215T190034Z', '20261216T014301Z'), 'debian', cutoff), '20261215T190034Z')
        for bad in (b'', listing('debian', '20261210T235959Z'),
                    listing('debian-security', '20261215T190034Z'),
                    listing('debian', '20261216T000000Z'), listing('debian', 123),
                    listing('debian', '20261299T000000Z'), b'{"result":{"debian":"not a list"}}'):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                m.resolve_import(bad, 'debian', cutoff)

    def test_exact_timestamp_api(self):
        self.assertEqual(m.timestamp_url('debian'), 'https://snapshot.debian.org/mr/timestamp/?archive=debian')
        self.assertEqual(m.timestamp_url('debian-security'),
                         'https://snapshot.debian.org/mr/timestamp/?archive=debian-security')
        with self.assertRaises(ValueError):
            m.timestamp_url('other')

    def index(self):
        return {'schemaVersion': 2, 'mediaType': 'application/vnd.oci.image.index.v1+json',
                'manifests': [{'digest': 'sha256:' + '1'*64, 'platform': {'os': 'linux', 'architecture': 'amd64'}},
                              {'digest': 'sha256:' + '2'*64, 'platform': {'os': 'linux', 'architecture': 'arm64', 'variant': 'v8'}},
                              {'digest': 'sha256:' + '3'*64, 'platform': {'os': 'unknown', 'architecture': 'unknown'}}]}

    def test_materialize_frozen_snapshot(self):
        lock = Path(__file__).with_name('debian-inputs.json')
        data = json.loads(lock.read_text())
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for arch in m.ARCHES:
                output = root / arch
                m.materialize(lock, arch, output)
                self.assertEqual((output/'snapshot.sources').read_text().count('Check-Valid-Until: no'), 3)
                self.assertEqual((output/'snapshot.sources').read_text().count('Architectures: '+arch), 3)
                self.assertEqual((output/'inrelease.sha256').read_text().count('InRelease'), 3)
                self.assertIn(data['images'][m.IMAGES[0]]['platforms'][arch], (output/'native-base').read_text())
                self.assertIn(data['keyring']['sha256'], (output/'keyring.sha256').read_text())
            for change in (lambda d: d['releases']['trixie'].update(url='https://invalid.example/'),
                           lambda d: d['imports'].update(debian='20261216T000000Z'),
                           lambda d: d['keyring'].update(sha256='invalid'),
                           lambda d: d['images'][m.IMAGES[0]]['platforms'].pop('arm64'),
                           lambda d: d['releases']['trixie']['indexes'].pop('main/source/Sources.xz')):
                invalid = json.loads(lock.read_text())
                change(invalid)
                bad = root/'bad.json'; bad.write_text(json.dumps(invalid))
                with self.assertRaises(ValueError):
                    m.materialize(bad, 'amd64', root/'refused')
                self.assertFalse((root/'refused').exists())

    def test_transport_checks_every_frozen_release_before_context_creation(self):
        lock = Path(__file__).with_name('debian-inputs.json')
        data = json.loads(lock.read_text())
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ca = root / 'ca.pem'; ca.write_text('synthetic CA input')
            spec = root / 'lock.json'
            payloads = {row['url']: suite.encode() for suite, row in data['releases'].items()}
            for row in data['releases'].values():
                row['sha256'] = m.sha(payloads[row['url']])
            spec.write_text(json.dumps(data))
            def fetch(url, dest, limit, *, ca):
                self.assertEqual(ca, root / 'ca.pem')
                self.assertEqual(limit, 2 * 1024 * 1024)
                return payloads[url]
            with patch.object(m, 'TRANSPORT_CA', ca), patch.object(m, 'fetch', side_effect=fetch) as get:
                output = root / 'good'
                m.materialize(spec, 'amd64', output, verify_https=True)
                self.assertEqual({c.args[0] for c in get.call_args_list}, set(payloads))
                self.assertEqual(get.call_count, 3)
                self.assertEqual({p.name for p in output.iterdir()}, {'snapshot.sources', 'inrelease.sha256',
                                 'keyring.sha256', 'native-base', 'go-base'})
            for bad in (b'changed signed bytes', subprocess.CalledProcessError(60, ['curl'])):
                with patch.object(m, 'TRANSPORT_CA', ca), patch.object(m, 'fetch', side_effect=[bad]):
                    # A TLS rejection or changed signed bytes must not produce a usable context.
                    with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                        m.materialize(spec, 'amd64', root / 'bad', verify_https=True)
                self.assertFalse((root / 'bad').exists())
            with patch.object(m, 'TRANSPORT_CA', root / 'missing'), patch.object(m, 'fetch') as get:
                with self.assertRaises(ValueError):
                    m.materialize(spec, 'amd64', root / 'bad', verify_https=True)
                get.assert_not_called()

    def test_explicit_curl_ca_does_not_change_https_checks(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            dest = root / 'body'; dest.write_bytes(b'fixture')
            ca = root / 'ca.pem'
            with patch.object(m.subprocess, 'run') as run:
                self.assertEqual(m.fetch(m.SNAPSHOT + 'fixture', dest, 1024, ca=ca), b'fixture')
                args = run.call_args.args[0]
                self.assertEqual(args[args.index('--cacert')+1], str(ca))
                self.assertEqual(args[args.index('--proto')+1], '=https')
                self.assertEqual(args[args.index('--proto-redir')+1], '=https')
                self.assertNotIn('--insecure', args)
                self.assertTrue(run.call_args.kwargs['check'])

    def test_probe_mount_is_acquisition_only_and_refuses_transport_failure(self):
        # Execute the real probe entrypoint, with only external Docker and HTTPS
        # operations replaced. A synthetic TLS failure must precede any build.
        arch = {'x86_64': 'amd64', 'aarch64': 'arm64'}[platform.machine()]
        here = Path(__file__).parent
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp); tools = root / 'tools'; tools.mkdir()
            for name in ('debian-inputs.py', 'debian-probe.sh', 'debian-provision.sh', 'debian-link-inputs.sh', 'debian-inventory.py', 'debian-source-material.sh'):
                shutil.copyfile(here / name, tools / name)
            (root/'LICENSE').write_text('synthetic licence')
            decoder = tools/'decoder'; decoder.mkdir()
            for name in ('build.sh', 'ffmpeg.patch', 'sandbox.h', 'sandbox-test.c', 'descriptor-test.c', 'relink-glibc.sh', 'RECIPIENT-REBUILD.md'):
                (decoder/name).write_text('synthetic input')
            source = root/'source'; source.mkdir()
            for name in ('ffmpeg-9.1.tar.xz', 'ffmpeg-9.1.tar.xz.asc', 'ffmpeg-devel.asc'):
                (source/name).write_text('synthetic input')
            lock = json.loads((here / 'debian-inputs.json').read_text())
            for suite, release in lock['releases'].items():
                release['sha256'] = m.sha(suite.encode())
            (tools / 'debian-inputs.json').write_text(json.dumps(lock))
            bin_dir = root / 'bin'; bin_dir.mkdir()
            curl = bin_dir / 'curl'
            curl.write_text('''#!/usr/bin/env python3
import pathlib, sys
args = sys.argv[1:]
assert args[args.index('--cacert')+1] == '/etc/ssl/certs/ca-certificates.crt'
assert '--insecure' not in args
assert args[args.index('--proto-redir')+1] == '=https'
if pathlib.Path(__file__).with_name('tls-failure').exists(): sys.exit(60)
pathlib.Path(args[args.index('--output')+1]).write_text(args[-1].split('/')[-2])
''')
            docker = bin_dir / 'docker'
            docker.write_text(r'''#!/usr/bin/env python3
import pathlib, sys
args = sys.argv[1:]
if args[:2] == ['image', 'inspect']:
    sys.exit(1) # no pre-existing local image
with pathlib.Path(__file__).with_name('calls').open('a') as out:
    out.write(args[1] + '\n')
assert args[0] == 'buildx'
if args[1] == 'build':
    assert args[args.index('--secret')+1] == 'id=snapshot-ca,src=/etc/ssl/certs/ca-certificates.crt'
    contexts = [args[i+1] for i, arg in enumerate(args) if arg == '--build-context']
    frozen = pathlib.Path(next(c.split('=', 1)[1] for c in contexts if c.startswith('debian-inputs=')))
    assert set(p.name for p in frozen.iterdir()) == {
        'snapshot.sources', 'inrelease.sha256', 'keyring.sha256', 'native-base', 'go-base'}
    source = pathlib.Path(next(c.split('=', 1)[1] for c in contexts if c.startswith('ffmpeg-source=')))
    assert set(p.name for p in source.iterdir()) == {'ffmpeg-9.1.tar.xz', 'ffmpeg-9.1.tar.xz.asc', 'ffmpeg-devel.asc'}
    assert args[args.index('--file')+1] == 'tools/decoder/Dockerfile.native'
    assert args[args.index('--target')+1] == 'debian-native-builder'
    assert '--push' not in args and '--load' in args
    assert args[-1] == '.'
    sys.exit(73) # refuse to fabricate any package or build evidence
assert args[1] in ('create', 'rm')
''')
            for tool in (curl, docker):
                tool.chmod(0o700)
            env = dict(os.environ, PATH=str(bin_dir) + os.pathsep + os.environ['PATH'], RUNNER_TEMP=str(root))
            def probe():
                return subprocess.run(['bash', str(tools/'debian-probe.sh'), arch, str(source)],
                                      env=env, capture_output=True, timeout=15)
            (bin_dir/'tls-failure').touch()
            self.assertNotEqual(probe().returncode, 0)
            self.assertFalse((bin_dir/'calls').exists())
            (bin_dir/'tls-failure').unlink()
            result = probe()
            self.assertEqual(result.returncode, 73, result.stderr.decode())
            self.assertEqual((bin_dir/'calls').read_text().splitlines(), ['create', 'build', 'rm'])
            self.assertFalse(list(root.glob('podcairn-debian.*')))

    def test_exact_native_platforms(self):
        index = self.index()
        self.assertEqual(m.platform_digests(index), {'amd64': 'sha256:'+'1'*64, 'arm64': 'sha256:'+'2'*64})
        for change in (lambda i: i['manifests'].pop(1),
                       lambda i: i['manifests'].append(i['manifests'][0]),
                       lambda i: i['manifests'][0].update(digest='bogus'),
                       lambda i: i.update(mediaType='not-index')):
            index = self.index()
            change(index)
            with self.assertRaises(ValueError):
                m.platform_digests(index)

    def test_registry_bytes_bound_to_digest(self):
        raw = json.dumps(self.index()).encode()
        digest = 'sha256:' + m.sha(raw)
        with patch.object(m, 'run', side_effect=[digest.encode(), raw+b'\n']) as run:
            resolved = m.image(m.IMAGES[0])
            self.assertEqual(resolved['index'], digest)
            self.assertEqual(run.call_args.args[-1], m.IMAGES[0]+'@'+digest)
        with patch.object(m, 'run', side_effect=[digest.encode(), raw+b' ']), self.assertRaises(ValueError):
            m.image(m.IMAGES[0])

    def release(self):
        return ('Origin: Debian\nCodename: trixie-security\nDate: Tue, 15 Dec 2026 12:00:00 UTC\nSHA256:\n' +
                ''.join(f' {"a"*64} 100 {p}\n' for p in
                        ('main/binary-amd64/Packages.xz', 'main/binary-arm64/Packages.xz', 'main/source/Sources.xz'))).encode()

    def test_signed_metadata_fields(self):
        data = self.release()
        self.assertEqual(len(m.release_indexes(data, 'trixie-security', '20261215T190034Z')['indexes']), 3)
        self.assertIn('main/source/Sources.gz', m.release_indexes(data.replace(b'Sources.xz', b'Sources.gz'), 'trixie-security', '20261215T190034Z')['indexes'])
        for bad in (data.replace(b'Origin: Debian', b'Origin: other'),
                    data.replace(b'trixie-security', b'trixie'),
                    data.replace(b'12:00:00', b'22:00:00'),
                    data.replace(b'binary-arm64', b'binary-amd64'),
                    data.replace(b'Sources.xz', b'Sources.unknown'),
                    data.replace(b' 100 ', b' 0 ')):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                m.release_indexes(bad, 'trixie-security', '20261215T190034Z')

    def test_real_signature_and_wrong_key(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            signing = root / 'signing'; signing.mkdir(mode=0o700)
            checking = root / 'checking'; checking.mkdir(mode=0o700)
            def gpg(*args):
                return subprocess.check_output(['gpg', '--homedir', str(signing), '--batch',
                    '--pinentry-mode', 'loopback', '--passphrase', '', *args], stderr=subprocess.DEVNULL, timeout=30)
            gpg('--quick-generate-key', 'Synthetic fixture <fixture@example.invalid>', 'ed25519', 'sign', '0')
            key = root / 'keyring.gpg'; key.write_bytes(gpg('--export'))
            release = root / 'fixture.txt'; release.write_bytes(self.release())
            signed = root / 'fixture.InRelease'
            gpg('--output', str(signed), '--clearsign', str(release))
            self.assertEqual(len(m.verify_release(signed, key, checking, 'trixie-security', '20261215T190034Z')['indexes']), 3)
            changed = root / 'changed.InRelease'; changed.write_bytes(signed.read_bytes().replace(b'Origin: Debian', b'Origin: altered'))
            with self.assertRaises(subprocess.CalledProcessError):
                m.verify_release(changed, key, checking, 'trixie-security', '20261215T190034Z')
            wrong = root / 'wrong.gpg'; wrong.touch()
            other = root / 'other.InRelease'; other.write_bytes(signed.read_bytes())
            with self.assertRaises(subprocess.CalledProcessError):
                m.verify_release(other, wrong, checking, 'trixie-security', '20261215T190034Z')


if __name__ == '__main__':
    unittest.main()
