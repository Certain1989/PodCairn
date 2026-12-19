#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Exercise local build control flow with simulated native tools, not native proof."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
# The actual shell entrypoints run. A fixture replaces the external Docker,
# Git, compiler, fetch and validator execution boundaries.
MOCK = '''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
root = Path(__file__).resolve().parent.parent
state = root / 'state.json'
s = json.loads(state.read_text())
a = sys.argv[1:]
name = Path(sys.argv[0]).name
image = 'sha256:' + 'a'*64
foreign = 'sha256:' + 'b'*64
def save(): state.write_text(json.dumps(s))
def output(text): print(text)
def arg(prefix): return next(x[len(prefix):] for x in a if x.startswith(prefix))
if name == 'git':
    if a[:1] == ['rev-parse']: output('1'*40)
    elif a[:1] == ['remote']: output('https://github.com/example/example.git')
    elif a[:1] != ['status']: sys.exit(2)
elif name == 'docker':
    if a[:2] == ['image','inspect']:
        tag = a[-1]
        if tag not in s['tags'] and tag not in s['tags'].values(): sys.exit(1)
        if '{{.Architecture}} {{.Config.User}}' in a: output('amd64 nobody')
        elif '--format' in a: output(s['tags'][tag])
    elif a[:2] == ['buildx','create'] or a[:2] == ['buildx','rm']: pass
    elif a[:2] == ['buildx','build']:
        assert any(x.startswith('debian-inputs=') for x in a) and '--secret' in a
        if 'debian-decoder-artifacts' in a:
            export = Path(arg('type=local,dest=')); export.mkdir()
            for f in ('podcairn-ffmpeg','sandbox-test','descriptor-test'): (export/f).write_bytes(b'synthetic')
            (export/'notices').mkdir(); (export/'notices'/'LICENSE.md').write_bytes(b'synthetic')
        else:
            assert 'DECODER_IMAGE=native-decoder' in a and '--load' in a
            if s['case'] == 'load-failure': sys.exit(1)
            tag = a[a.index('--tag')+1]
            if s['case'] == 'load-collision': s['tags'][tag] = foreign
            else: s['tags'][tag] = image
            save()
            Path(a[a.index('--metadata-file')+1]).write_text(json.dumps({'containerimage.config.digest': image}))
    elif a[:1] == ['create']: assert a[-1] == image; output('container')
    elif a[:1] == ['cp']:
        if a[1].endswith(':/licenses/ffmpeg'):
            Path(a[-1]).mkdir(); (Path(a[-1])/'LICENSE.md').write_bytes(b'synthetic')
        else: Path(a[-1]).write_bytes(b'synthetic')
    elif a[:1] == ['rm']: pass
    elif a[:1] == ['run']:
        assert image in a
        if '--version' in a: output('PodCairn 1.2.3')
        elif '/fixture' not in a:
            fixture = next(x for x in a if 'dst=/fixture,' in x).split('src=')[1].split(',')[0]
            if Path(fixture).read_bytes() == b'negative': sys.exit(1)
    elif a[:1] == ['tag']:
        assert a[1] == image; s['tags'][a[-1]] = image; save()
    elif a[:2] == ['image','rm']:
        assert s['tags'][a[-1]] == image
        s['removed'].append(a[-1]); del s['tags'][a[-1]]; save()
    else: raise AssertionError(a)
elif name == 'python3':
    if 'tools/debian-inputs.py' in a:
        assert a[2:4] == ['materialize', 'tools/debian-inputs.json'] and '--verify-https' in a
        context = Path(a[5]); context.mkdir()
        (context/'native-base').write_text('debian@sha256:'+'e'*64); (context/'go-base').write_text('golang@sha256:'+'f'*64)
    elif 'tools/debian-inventory.py' in a: Path(a[-1]).write_text('{}')
    elif 'tools/debian-proof.py' in a: pass
    elif 'tools/decoder/container-fixtures.py' in a:
        for kind in ('positive','negative'):
            p = Path(a[-1])/kind; p.mkdir(parents=True); (p/'audio').write_bytes(kind.encode())
    elif 'tools/decoder/test-decoder.py' in a:
        if s['case'] == 'changed-tag':
            tag = next(t for t in s['tags'] if t.startswith('podcairn:qualification-'))
            s['tags'][tag] = foreign; save(); sys.exit(1)
        if s['case'] == 'target-appeared': s['tags']['example:local'] = foreign; save()
elif name == 'go': pass
elif name == 'ffmpeg': pass
else: raise AssertionError(name)
'''


class LocalBuild(unittest.TestCase):
    def run_case(self, case, target='example:local'):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            scripts = root/'tools/decoder'; scripts.mkdir(parents=True)
            for name in ('build-local.sh', 'qualify-native.sh', 'qualify-decoder.sh'):
                shutil.copyfile(HERE/name, scripts/name)
            (scripts/'fetch-source.sh').write_text('set -eu\nmkdir "$1"\nfor f in ffmpeg-9.1.tar.xz ffmpeg-9.1.tar.xz.asc ffmpeg-devel.asc; do touch "$1/$f"; done\n')
            pkg = root/'pkg/podcairn'; (pkg/'testdata').mkdir(parents=True)
            (pkg/'VERSION').write_text('1.2.3\n'); (pkg/'testdata/episode.mp3').write_bytes(b'synthetic')
            bindir = root/'bin'; bindir.mkdir()
            for name in ('git','docker','python3','go','ffmpeg'):
                script = bindir/name
                # Use the real interpreter directly; avoid recursive PATH lookup.
                import sys
                script.write_text(MOCK.replace('#!/usr/bin/env python3', '#!'+sys.executable, 1)); script.chmod(0o755)
            foreign = 'sha256:'+'b'*64
            initial = {'podcairn:candidate': foreign}
            if case == 'existing': initial[target] = foreign
            state = root/'state.json'; state.write_text(json.dumps(dict(tags=initial, case=case, removed=[])))
            env = dict(os.environ, PATH=str(bindir)+':'+os.environ['PATH'], TMPDIR=directory, RUNNER_TEMP=directory)
            for key in ('GITHUB_ACTIONS','GITHUB_RUN_ID','GITHUB_RUN_ATTEMPT'): env.pop(key, None)
            result = subprocess.run(['bash', str(scripts/'build-local.sh'), target], env=env, capture_output=True, text=True, timeout=90)
            final = json.loads(state.read_text())
            self.assertEqual(final['tags']['podcairn:candidate'], foreign)
            self.assertNotIn('podcairn:candidate', final['removed'])
            self.assertFalse(list(root.glob('podcairn-local.*')))
            self.assertFalse(list(root.glob('podcairn-native-decoder.*')))
            self.assertFalse(list(root.glob('podcairn-decoder-tests.*')))
            return result, final

    def test_local_success_without_actions_identity(self):
        result, final = self.run_case('success')
        self.assertEqual(result.returncode, 0, result.stdout+result.stderr)
        self.assertEqual(final['tags']['example:local'], 'sha256:'+'a'*64)
        self.assertEqual(len(final['removed']), 1)
        self.assertIn('not a CI release candidate', result.stdout)

    def test_refusals_and_owned_cleanup(self):
        for case in ('existing', 'load-collision', 'load-failure', 'changed-tag', 'target-appeared'):
            with self.subTest(case=case):
                result, final = self.run_case(case)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                if case in ('existing','target-appeared'):
                    self.assertEqual(final['tags']['example:local'], 'sha256:'+'b'*64)
                self.assertEqual(len(final['removed']), int(case == 'target-appeared'))
        result, final = self.run_case('reserved', 'podcairn:candidate')
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(final['removed'])


if __name__ == '__main__':
    unittest.main()
