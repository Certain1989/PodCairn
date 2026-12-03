#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Validate the complete decoder APK lock, including the base overlay."""
import pathlib
import subprocess
import unittest

ROOT = pathlib.Path(__file__).resolve().parent
LOCK = (ROOT / 'apks.lock').read_text()


def manifest(arch, lock=LOCK):
    return subprocess.run(['awk', '-v', f'arch={arch}', '-f', str(ROOT / 'lock.awk')],
                          input=lock, text=True, capture_output=True, check=True).stdout


class Lock(unittest.TestCase):
    def test_exact_native_manifest(self):
        rows = [line.split() for line in LOCK.splitlines()]
        for arch in ('x86_64', 'aarch64'):
            self.assertEqual(manifest(arch), ''.join(f'{h}  {n}-{v}.apk\n'
                            for a, h, n, v in rows if a == arch))
        self.assertIn('nasm-', manifest('x86_64'))
        self.assertNotIn('nasm-', manifest('aarch64'))

    def test_overlay_agreement(self):
        pins = {(a, n): (h, v) for a, h, n, v in map(str.split, LOCK.splitlines())}
        for a, h, n, v in map(str.split, (ROOT.parent / 'builder-apks.lock').read_text().splitlines()):
            self.assertEqual(pins[a, n], (h, v))

    def test_invalid_lock(self):
        first = LOCK.splitlines()[0] + '\n'
        for invalid in ('', LOCK + first, LOCK.replace(first, '', 1),
                        LOCK.replace('x86_64', '../x86_64', 1),
                        LOCK.replace('nasm 3.', 'nasm 4.', 1).replace('x86_64', 'aarch64', 1),
                        LOCK.replace(' binutils ', ' ../../binutils ', 1),
                        LOCK.replace('2.45.1-r1', '2.45.2-r1', 1),
                        '\n'.join(line for line in LOCK.splitlines() if ' nasm ' not in line) + '\n'):
            with self.subTest(invalid=invalid[:80]):
                with self.assertRaises(subprocess.CalledProcessError):
                    manifest('x86_64', invalid)
        with self.assertRaises(subprocess.CalledProcessError):
            manifest('riscv64')


if __name__ == '__main__':
    unittest.main()
