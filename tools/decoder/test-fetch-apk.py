#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic package retrieval tests; no network or trust bypass."""
import hashlib
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
CONTENT = b"synthetic pinned package bytes\n"


class FetchAPK(unittest.TestCase):
    def run_fetch(self, outcomes, corrupt=False):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            commands = root / "bin"
            commands.mkdir()
            calls = root / "calls"
            failures = root / "outcomes"
            calls.touch()
            failures.write_text("\n".join(outcomes) + "\n")
            wget = commands / "wget"
            wget.write_text('''#!/bin/sh
set -eu
[ "$1 $2 $3 $4" = '-q -T 60 -O' ]
printf '%s\\n' "$6" >> "$CALLS"
count=$(wc -l < "$CALLS")
outcome=$(sed -n "${count}p" "$OUTCOMES")
case "$outcome" in
  missing) echo 'wget: server returned error: HTTP/1.1 404 Not Found' >&2; exit 1;;
  timeout) echo 'wget: download timed out' >&2; printf partial > "$5"; exit 1;;
  dns) echo "wget: bad address 'dl-cdn.alpinelinux.org'" >&2; exit 1;;
  tls) echo 'wget: TLS error from peer' >&2; exit 1;;
esac
if [ "$CORRUPT" = yes ]; then printf 'tampered package\\n' > "$5"; else printf 'synthetic pinned package bytes\\n' > "$5"; fi
''')
            wget.chmod(0o700)
            sleep = commands / "sleep"
            sleep.write_text('#!/bin/sh\n[ "$1" = 2 ]\n')
            sleep.chmod(0o700)
            dest = root / "package.apk"
            digest = hashlib.sha256(CONTENT).hexdigest()
            result = subprocess.run(
                ["sh", str(HERE / "fetch-apk.sh"), "x86_64", "test-1-r0.apk", digest, str(dest)],
                env=dict(os.environ, PATH=f"{commands}:{os.environ['PATH']}", CALLS=str(calls),
                         OUTCOMES=str(failures), CORRUPT="yes" if corrupt else "no"),
                capture_output=True, text=True, timeout=10)
            return result, calls.read_text().splitlines(), dest.read_bytes() if dest.exists() else None, list(root.glob(".apk-*"))

    def test_primary_success_verifies_and_publishes_atomically(self):
        result, calls, body, scratch = self.run_fetch([])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 1)
        self.assertEqual(body, CONTENT)
        self.assertEqual(scratch, [])
        self.assertIn("SHA-256 verified", result.stderr)

    def test_missing_and_transient_primary_use_official_mirrors(self):
        result, calls, body, scratch = self.run_fetch(["missing", ""])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("dl-cdn.alpinelinux.org", calls[0])
        self.assertIn("ftp.halifax.rwth-aachen.de", calls[1])
        self.assertEqual(body, CONTENT)
        self.assertEqual(scratch, [])

        result, calls, body, scratch = self.run_fetch(["missing", "missing", "missing", ""])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 4)
        self.assertIn("mirror.fel.cvut.cz", calls[2])
        self.assertIn("mirror.latigo.net", calls[3])
        self.assertEqual(body, CONTENT)
        self.assertEqual(scratch, [])

        result, calls, body, _ = self.run_fetch(["timeout", "timeout", ""])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 3)
        self.assertIn("retrying once", result.stderr)
        self.assertIn("ftp.halifax.rwth-aachen.de", calls[-1])
        self.assertEqual(body, CONTENT)

        result, calls, body, _ = self.run_fetch(["dns", ""])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 2)
        self.assertIn("retrying once", result.stderr)
        self.assertEqual(body, CONTENT)

    def test_integrity_tls_and_exhaustion_fail_closed(self):
        result, calls, body, scratch = self.run_fetch([], corrupt=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(calls), 1)
        self.assertIsNone(body)
        self.assertEqual(scratch, [])
        self.assertIn("integrity mismatch", result.stderr)

        result, calls, body, _ = self.run_fetch(["tls"])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(calls), 1)
        self.assertIsNone(body)
        self.assertIn("refusing fallback", result.stderr)

        result, calls, body, scratch = self.run_fetch(["missing", "missing", "missing", "missing"])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(calls), 4)
        self.assertIsNone(body)
        self.assertEqual(scratch, [])
        self.assertIn("all approved endpoints failed", result.stderr)


if __name__ == "__main__":
    unittest.main()
