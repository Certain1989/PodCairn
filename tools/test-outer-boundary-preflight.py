#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import runpy
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

probe = runpy.run_path(str(Path(__file__).with_name('outer-boundary-preflight.py')))


class Preflight(unittest.TestCase):
    def test_device_absence_and_no_regular_file_open(self):
        with tempfile.TemporaryDirectory() as work:
            p = Path(work) / 'device'
            self.assertEqual(probe['kvm_status'](p), 'absent')
            p.write_text('fixture')
            self.assertEqual(probe['kvm_status'](p), 'unexpected-device')

    def test_receipt_is_never_admission(self):
        with patch.dict(probe['collect'].__globals__, {'kvm_status': lambda: 'api-12',
                'installed': lambda p: '1.0-1'}), patch('platform.machine', return_value='x86_64'), \
                patch('shutil.which', return_value='/usr/bin/fixture'):
            receipt = probe['collect']('amd64', 'a'*40, 'b'*40, '1', '1')
            self.assertEqual(receipt['admission'], 'not-qualified')
            self.assertEqual(receipt['containment'], 'unverified')
            self.assertEqual(receipt['candidate_execution'], 'not-run')
            for args in [('arm64', 'a'*40, 'b'*40, '1', '1'), ('amd64', 'x', 'b'*40, '1', '1'),
                         ('amd64', 'a'*40, 'b'*40, '0', '1')]:
                with self.assertRaises(ValueError): probe['collect'](*args)


if __name__ == '__main__':
    unittest.main()
