#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic transport faults; no network, signature, or checksum bypass."""
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent


class Acquisition(unittest.TestCase):
    def run_fetch(self, failures=(), corrupt=False):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scripts = root / "scripts"
            scripts.mkdir()
            shutil.copyfile(ROOT / "fetch-source.sh", scripts / "fetch-source.sh")
            notice = b"synthetic notice\n"
            digest = hashlib.sha256(notice).hexdigest()
            (scripts / "native-notices.lock").write_text(f"{digest} musl COPYRIGHT {'a' * 40}\n")
            commands = root / "bin"
            commands.mkdir()
            wget = commands / "wget"
            wget.write_text('''#!/bin/sh
set -eu
[ "$1 $2 $3 $4" = '-q -T 60 -O' ]
printf '%s\\n' "$5" >> "$CALLS"
count=$(wc -l < "$CALLS")
error=$(sed -n "${count}p" "$FAILURES")
if [ -n "$error" ]; then
    printf 'partial bytes' > "$5"
    printf '%s\\n' "$error" >&2
    exit 1
fi
case "$6" in
    */COPYRIGHT) if [ "$CORRUPT" = yes ]; then printf 'corrupt\\n'; else printf 'synthetic notice\\n'; fi;;
    *) printf 'synthetic source\\n';;
esac > "$5"
''')
            wget.chmod(0o700)
            sleep = commands / "sleep"
            sleep.write_text("#!/bin/sh\n[ \"$1\" = 2 ]\n")
            sleep.chmod(0o700)
            calls = root / "calls"
            calls.touch()
            fail = root / "failures"
            fail.write_text("\n".join(failures) + "\n")
            out = root / "output"
            env = dict(os.environ, PATH=f"{commands}:{os.environ['PATH']}", CALLS=str(calls),
                       FAILURES=str(fail), CORRUPT="yes" if corrupt else "no")
            result = subprocess.run(["sh", str(scripts / "fetch-source.sh"), str(out)],
                                    env=env, capture_output=True, text=True, timeout=10)
            self.assertEqual(list(out.glob("download.*")), [])
            paths = calls.read_text().splitlines()
            self.assertEqual(len(paths), len(set(paths)))
            return result, paths, {p.name: p.read_bytes() for p in out.iterdir() if p.is_file()}

    def test_explicit_transport_failures_retry_fresh(self):
        for message in ("wget: download timed out", "wget: can't connect to remote host (192.0.2.1): Connection refused",
                        "wget: error getting response: Connection reset by peer"):
            result, paths, files = self.run_fetch([message])
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(len(paths), 5)
            self.assertEqual(files["ffmpeg-9.1.tar.xz"], b"synthetic source\n")
            self.assertIn("retrying once", result.stderr)

    def test_permanent_or_unknown_error_and_retry_exhaustion(self):
        for messages, expected in ((["wget: download timed out"] * 2, 2),
                                   (["wget: server returned error: HTTP/1.1 404 Not Found"], 1),
                                   (["wget: TLS error from peer"], 1),
                                   (["wget: unknown error"], 1)):
            result, paths, files = self.run_fetch(messages)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(len(paths), expected)
            self.assertEqual(files, {})
            self.assertIn("Source acquisition failed", result.stderr)

    def test_notice_integrity_failure_never_retried(self):
        result, paths, _ = self.run_fetch(corrupt=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(paths), 4)
        self.assertNotIn("retrying once", result.stderr)

    def test_bundle_notice_copy_normalizes_private_staging_mode(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scripts = root / "scripts"
            scripts.mkdir()
            shutil.copyfile(ROOT / "fetch-source.sh", scripts / "fetch-source.sh")
            notice = b"synthetic notice\n"
            digest = hashlib.sha256(notice).hexdigest()
            (scripts / "native-notices.lock").write_text(f"{digest} musl COPYRIGHT {'a' * 40}\n")
            inputs = root / "inputs" / "ffmpeg"
            notices = inputs / "native-notices"
            notices.mkdir(parents=True)
            for name in ("ffmpeg-9.1.tar.xz", "ffmpeg-9.1.tar.xz.asc", "ffmpeg-devel.asc"):
                path = inputs / name
                path.write_bytes(b"synthetic locked source\n")
                path.chmod(0o600)
            source_notice = notices / "musl-COPYRIGHT"
            source_notice.write_bytes(notice)
            source_notice.chmod(0o600)
            output = root / "output"
            result = subprocess.run(["sh", str(scripts / "fetch-source.sh"), str(output)],
                env=dict(os.environ, PODCAIRN_BUILD_INPUTS=str(root / "inputs")),
                capture_output=True, text=True, timeout=10)
            self.assertEqual(result.returncode, 0, result.stderr)
            copied = output / "native-notices" / "musl-COPYRIGHT"
            self.assertEqual(copied.read_bytes(), notice)
            self.assertEqual(copied.stat().st_mode & 0o777, 0o644)
            self.assertIn("Using lock-verified FFmpeg source and notices", result.stderr)


if __name__ == "__main__":
    unittest.main()
