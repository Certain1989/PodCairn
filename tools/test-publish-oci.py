"""Exercise read-only verification and recovery with synthetic transport boundaries."""
import hashlib
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name('publish-oci.sh').resolve()
REV = '1' * 40
INDEX = 'sha256:' + hashlib.sha256(b'synthetic index').hexdigest()
MOCK = r'''
import os, sys
from pathlib import Path
root = Path(os.environ['MOCK_ROOT'])
scenario = os.environ['MOCK_SCENARIO']
args = sys.argv[1:]
tool = Path(sys.argv[0]).name
with (root/'calls').open('a') as log: print(tool, *args, file=log)
if tool == 'git':
    if args[0] == 'rev-parse': print('2'*40 if scenario == 'revision' else '1'*40)
    elif args[0] == 'status':
        if scenario == 'dirty': print(' M synthetic')
    elif args[0] == 'remote': print('https://github.com/example/example' if scenario == 'origin' else 'https://github.com/Certain1989/PodCairn')
    else: raise AssertionError(args)
elif tool == 'python3':
    if args[1] == 'tools/inspect-oci.py':
        assert Path(args[2]).read_bytes() == b'synthetic archive'
        if '--layout-directory' in args:
            d = Path(args[args.index('--layout-directory')+1]); d.mkdir(); (d/'synthetic').write_bytes(Path(args[2]).read_bytes())
    elif args[1] == 'tools/compare-layout.py':
        assert Path(args[2]).read_bytes() == b'synthetic archive'
        if scenario == 'roundtrip' and 'roundtrip' in args[3]: sys.exit(1)
    else: raise AssertionError(args)
elif tool == 'skopeo':
    if args == ['--version']:
        print('skopeo version 1.12.0' if scenario == 'transport' else 'skopeo version 1.18.0')
    elif args[0] == 'inspect':
        target = args[-1]
        if target.startswith('docker://'):
            assert '--no-creds' in args and target == 'docker://ghcr.io/certain1989/podcairn:' + os.environ['MOCK_VERSION']
            if scenario == 'private': sys.exit(1)
            if scenario == 'remote-index': sys.stdout.buffer.write(b'other index'); sys.exit(0)
        elif target.endswith(':candidate'):
            assert (Path(target.removeprefix('oci:').removesuffix(':candidate'))/'synthetic').read_bytes() == b'synthetic archive'
            if scenario == 'replace': (root/'input.tar').write_bytes(b'replaced')
            if scenario == 'local-index': sys.stdout.buffer.write(b'other index'); sys.exit(0)
        sys.stdout.buffer.write(b'synthetic index')
    elif args[0] == 'copy':
        src, dst = args[-2:]
        assert '--preserve-digests' in args and '--all' in args and dst.startswith('oci:')
        if src.startswith('docker://'):
            assert '--src-no-creds' in args
            (root/'roundtrip').touch()
        else:
            assert src.endswith('/source-layout:candidate')
            assert (Path(src.removeprefix('oci:').removesuffix(':candidate'))/'synthetic').read_bytes() == b'synthetic archive'
        Path(dst.removeprefix('oci:').removesuffix(':verified')).mkdir()
    else: raise AssertionError(args)
else: raise AssertionError(tool)
'''


class Verification(unittest.TestCase):
    def run_case(self, scenario='normal', mode='verify-published', ok=True, reason='', tag='v1.0.0'):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            checkout = root / 'checkout'
            (checkout / 'pkg/podcairn').mkdir(parents=True)
            (checkout / 'pkg/podcairn/VERSION').write_text('1.0.1\n' if scenario == 'version' else tag[1:] + '\n' if tag and tag.startswith('v1.0.0-') else '1.0.0\n')
            bindir = root / 'bin'; bindir.mkdir()
            for name in ('git', 'skopeo', 'python3'):
                exe = bindir / name
                exe.write_text('#!' + sys.executable + '\n' + MOCK)
                exe.chmod(0o700)
            archive = root / 'input.tar'; archive.write_bytes(b'synthetic archive')
            checksum = hashlib.sha256(archive.read_bytes()).hexdigest()
            if scenario == 'checksum': checksum = '0'*64
            env = dict(os.environ, PATH=str(bindir)+':'+os.environ['PATH'], MOCK_ROOT=tmp, MOCK_SCENARIO=scenario,
                       MOCK_VERSION=tag[1:] if tag and tag.startswith('v') else '1.0.0')
            args = ['bash', str(SCRIPT), mode, str(archive), checksum, INDEX, REV]
            if tag is not None: args.append(tag)
            r = subprocess.run(args, cwd=checkout, env=env, capture_output=True, text=True, timeout=20)
            self.assertEqual(r.returncode == 0, ok, r.stdout+r.stderr)
            self.assertIn(reason, r.stdout+r.stderr)
            calls = (root/'calls').read_text() if (root/'calls').exists() else ''
            self.assertNotIn('skopeo login', calls)
            self.assertNotIn('--dest-authfile', calls)
            self.assertNotIn('tools/prepare-release.py', calls)
            if mode == 'verify': self.assertNotIn('docker://', calls)
            if mode == 'publish': self.assertEqual(calls, '')
            if ok and mode == 'verify-published': self.assertTrue((root/'roundtrip').exists())
            if scenario == 'replace': self.assertEqual(archive.read_bytes(), b'replaced')

    def test_local_and_public_readback(self):
        self.run_case(mode='verify', tag=None, reason='no registry write')
        self.run_case(reason='no writes performed')
        self.run_case('replace', reason='no writes performed')
        self.run_case(tag='v1.0.0-beta.1', reason='no writes performed')

    def test_removed_write_route(self):
        self.run_case(mode='publish', ok=False, reason='invalid mode')

    def test_refusals(self):
        for scenario, reason in (('transport','Skopeo below qualified feature floor'), ('private','Anonymous registry inspection failed'),
                                 ('remote-index','Published index differs'), ('local-index','Transfer index mismatch'),
                                 ('roundtrip',''), ('version','version tag does not match'), ('checksum','archive checksum mismatch'),
                                 ('revision','checkout is not the exact clean source revision'), ('dirty','checkout is not the exact clean source revision'),
                                 ('origin','published verification requires canonical source origin')):
            with self.subTest(scenario=scenario): self.run_case(scenario, ok=False, reason=reason)
        self.run_case(tag='latest', ok=False, reason='only an explicit release or pre-release version tag')
        for tag in ('v1.0.0-beta', 'v1.0.0-preview.1', 'v1.0.0+build.1'):
            self.run_case(tag=tag, ok=False, reason='only an explicit release or pre-release version tag')
        self.run_case(tag=None, ok=False, reason='an explicit version tag is required')
        self.run_case(mode='verify', ok=False, reason='verify does not take a tag')


if __name__ == '__main__':
    unittest.main()
