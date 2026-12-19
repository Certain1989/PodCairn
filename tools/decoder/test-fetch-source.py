#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic transport faults; no network, signature, or checksum bypass."""
import hashlib
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent


class Acquisition(unittest.TestCase):
    def run_fetch(self, failures=(), corrupt='', oversized=False, version='8.5.0'):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scripts = root / 'scripts'
            scripts.mkdir()
            source_digest = hashlib.sha256(b'synthetic source\n').hexdigest()
            fetch_script = (ROOT / 'fetch-source.sh').read_text()
            for pinned in ('1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433',
                           '8c0bf6017492434e11766c6cc841b30e4a6b31e896eaf813de0acd05757fd50e',
                           '397b3becedcd5a98769967ff1ff8501ddc89f8368b8f766e4701377d7dbaabe5'):
                fetch_script = fetch_script.replace(pinned, source_digest)
            (scripts / 'fetch-source.sh').write_text(fetch_script)
            digest = hashlib.sha256(b'synthetic notice\n').hexdigest()
            (scripts / 'native-notices.lock').write_text(''.join(f'{digest} {origin} {name} {"a"*40}\n'
                for origin, name in [('musl','COPYRIGHT'), *[('gcc',n) for n in ('COPYING','COPYING3','COPYING.LIB','COPYING3.LIB','COPYING.RUNTIME')]]))
            commands = root / 'bin'
            commands.mkdir()
            curl = commands / 'curl'
            curl.write_text('''#!/bin/sh
set -eu
if [ "$*" = '--disable --version' ]; then printf 'curl %s synthetic\\n' "$VERSION"; exit 0; fi
[ "$1 $2 $3 $4 $5 $6 $7 $8 $9 ${10} ${11}" = '--disable --fail --silent --show-error --location --proto =https --proto-redir =https --max-redirs 4' ]
shift 11
[ "$1 $2 $3 $5 $7" = '--connect-timeout 10 --max-time --max-filesize --output' ]
seconds=$4; limit=$6; dest=$8; url=$9
case "$url" in
    */ffmpeg-9.1.tar.xz) [ "$seconds:$limit" = '60:67108864' ];;
    *.asc) [ "$seconds:$limit" = '20:1048576' ];;
    https://raw.githubusercontent.com/*) [ "$seconds:$limit" = '20:131072' ];;
    *) exit 99;;
esac
printf '%s\\n' "$dest" >> "$CALLS"
count=$(wc -l < "$CALLS")
error=$(sed -n "${count}p" "$FAILURES")
if [ -n "$error" ]; then
    printf 'partial bytes' > "$dest"; exit "$error"
fi
case "$url" in
    */"$CORRUPT") printf 'corrupt\\n' > "$dest";;
    https://raw.githubusercontent.com/*) printf 'synthetic notice\\n' > "$dest";;
    *) printf 'synthetic source\\n' > "$dest";;
esac
if [ "$OVERSIZED" = yes ]; then truncate -s "$((limit + 1))" "$dest"; fi
''')
            curl.chmod(0o700)
            sleep = commands / 'sleep'
            sleep.write_text('#!/bin/sh\n[ "$1" = 2 ]\n')
            sleep.chmod(0o700)
            calls = root / 'calls'; calls.touch()
            fail = root / 'failures'; fail.write_text('\n'.join(map(str, failures)) + '\n')
            out = root / 'output'
            env = dict(os.environ, PATH=f'{commands}:{os.environ["PATH"]}', CALLS=str(calls),
                       FAILURES=str(fail), CORRUPT=corrupt, OVERSIZED='yes' if oversized else 'no', VERSION=version)
            result = subprocess.run(['sh', str(scripts / 'fetch-source.sh'), str(out)],
                                    env=env, capture_output=True, text=True, timeout=10)
            self.assertEqual(list(out.glob('download.*')), [])
            paths = calls.read_text().splitlines()
            self.assertEqual(len(paths), len(set(paths)))
            return result, paths, {p.name: p.read_bytes() for p in out.iterdir() if p.is_file()}

    def test_explicit_transport_failures_retry_fresh(self):
        for code in (6, 7, 18, 28, 52, 55, 56):
            result, paths, files = self.run_fetch([code])
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(len(paths), 10)
            self.assertEqual(files['ffmpeg-9.1.tar.xz'], b'synthetic source\n')
            self.assertIn('retrying once', result.stderr)

    def test_permanent_or_unknown_error_and_retry_exhaustion(self):
        for codes, expected in (([28, 28], 2), ([22], 1), ([35], 1), ([60], 1), ([63], 1), ([99], 1)):
            result, paths, files = self.run_fetch(codes)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(len(paths), expected)
            self.assertEqual(files, {})
            self.assertIn('Source acquisition failed', result.stderr)

    def test_integrity_failure_never_retried(self):
        for name, calls in (('ffmpeg-9.1.tar.xz', 1), ('COPYRIGHT', 4)):
            result, paths, _ = self.run_fetch(corrupt=name)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(len(paths), calls)
            self.assertNotIn('retrying once', result.stderr)

    def test_size_and_client_version_limits(self):
        result, paths, files = self.run_fetch(oversized=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(paths), 1)
        self.assertEqual(files, {})
        result, paths, files = self.run_fetch(version='8.3.0')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(paths, [])
        self.assertEqual(files, {})


if __name__ == '__main__':
    unittest.main()
