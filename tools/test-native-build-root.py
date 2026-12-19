#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Tests of ephemeral provisioning admission and public evidence."""
import subprocess
import tempfile
from pathlib import Path
import runpy
import unittest
from unittest.mock import Mock, patch

ROOT = runpy.run_path(str(Path(__file__).with_name('native-build-root.py')))
BASE = {'config': 'sha256:' + 'a'*64, 'image': 'sha256:' + 'a'*64, 'diff_ids': ['sha256:' + 'b'*64]}
PREPARED = 'sha256:' + 'c'*64
PLAN = {'packages': [{'name': 'gcc', 'architecture': 'amd64', 'version': '4:14.2.0',
                      'source': 'gcc-defaults', 'source_version': '1.220'}]}
INVENTORY = b'package-inventory-begin\nii \tgcc\tamd64\t4:14.2.0\tgcc-defaults\t1.220\npackage-inventory-end\n'


class Provisioning(unittest.TestCase):
    def test_inventory_is_exact_and_fully_configured(self):
        inventory = ROOT['inventory']
        self.assertRegex(inventory(INVENTORY, PLAN), r'^[0-9a-f]{64}$')
        for wrong in (b'', INVENTORY + INVENTORY, INVENTORY.replace(b'ii ', b'iU '),
                      INVENTORY.replace(b'1.220', b'1.221'), INVENTORY.replace(b'amd64', b'arm64'),
                      INVENTORY.replace(b'gcc\t', b'clang\t')):
            with self.subTest(wrong=wrong), self.assertRaises(ValueError):
                inventory(wrong, PLAN)

    def test_failure_retains_only_plan_bound_identity_phase_and_errno(self):
        output = (b'phase:controls\nphase:apt-install\n'
                  b'dpkg: error processing package gcc:amd64 (--configure):\n'
                  b' installed gcc package post-installation script subprocess returned error exit status 2\n'
                  b'dpkg: error processing package private-package (--configure):\n'
                  b'/private/path Permission denied\nphase:unknown\n')
        self.assertEqual(ROOT['public_failure'](output, PLAN), {
            'phase': 'apt-install',
            'facts': ['EACCES', 'gcc=4:14.2.0:configure', 'gcc=4:14.2.0:post-installation:exit-2'],
        })

    def test_snapshot_identity_requires_config_base_and_an_added_layer(self):
        record = {'Id': PREPARED, 'Architecture': 'amd64', 'Os': 'linux',
                  'RootFS': {'Layers': [*BASE['diff_ids'], 'sha256:' + 'd'*64]}, 'Size': 100000000,
                  'Config': {'User': '65534:65534', 'WorkingDir': '/', 'Env': [ROOT['PATH_ENV']],
                             'Entrypoint': ['/usr/bin/false'], 'Cmd': ['--'],
                             'Labels': {ROOT['LABEL']: ROOT['ROLE']}}}
        verify = ROOT['prepared_identity']
        self.assertEqual(verify(record, BASE, 'amd64', PREPARED)['image'], PREPARED)
        for variant in (dict(record, Id=BASE['image']), dict(record, Architecture='arm64'),
                        dict(record, RootFS={'Layers': BASE['diff_ids']}),
                        dict(record, Config=dict(record['Config'], Volumes={'/input': {}})),
                        dict(record, Config=dict(record['Config'], Env=[ROOT['PATH_ENV'], 'EXTRA=1'])),
                        dict(record, Size=2*ROOT['LAYER_LIMIT'])):
            with self.subTest(variant=variant), self.assertRaises(ValueError):
                verify(variant, BASE, 'amd64', PREPARED)

    def test_storage_requires_telemetry_and_records_thresholds(self):
        stats = {}
        layer_limit, reserve = ROOT['LAYER_LIMIT'], ROOT['FREE_RESERVE']
        sample = ROOT['record_sample']
        sample(stats, 0, {'docker': reserve+layer_limit, 'runner_temp': reserve+layer_limit}, initial=True)
        sample(stats, 100, {'docker': reserve+1})
        self.assertEqual(stats['peak_layer_bytes'], 100)
        self.assertEqual(stats['min_free_bytes'], reserve+1)
        for layer, free in ((-1, {'docker': reserve}), (0, {}), (layer_limit, {'docker': reserve}),
                            (80, {'docker': reserve - 1})):
            with self.subTest(layer=layer, free=free), self.assertRaises(ValueError):
                sample(stats, layer, free)

    def test_monitor_samples_before_while_running_and_after_exit(self):
        process = Mock()
        process.wait.side_effect = [subprocess.TimeoutExpired('start', 1), 0]
        sample = Mock()
        self.assertEqual(ROOT['monitor'](process, sample, 60), 0)
        self.assertEqual(sample.call_count, 3)
        self.assertEqual(sample.call_args_list[-1].kwargs, {'terminal': True})

    def test_monitor_fails_on_missing_telemetry_and_deadline(self):
        process = Mock()
        process.wait.side_effect = subprocess.TimeoutExpired('start', 1)
        sample = Mock(side_effect=[None, ValueError('missing telemetry')])
        with self.assertRaisesRegex(ValueError, 'missing telemetry'):
            ROOT['monitor'](process, sample, 60)
        with patch.object(ROOT['time'], 'monotonic', side_effect=[100, 101]):
            with self.assertRaisesRegex(ValueError, 'deadline'):
                ROOT['monitor'](process, Mock(), 1)

    def test_failed_monitor_terminates_docker_client(self):
        process = Mock()
        process.__enter__ = Mock(return_value=process)
        process.__exit__ = Mock(return_value=False)
        process.poll.return_value = None
        runtime = Mock(work=None, env={})
        with patch.object(ROOT['subprocess'], 'Popen', return_value=process):
            with self.assertRaisesRegex(ValueError, 'missing telemetry'):
                ROOT['run_monitored'](runtime, ['start', '--attach', 'test'],
                                      Mock(side_effect=ValueError('missing telemetry')), 60)
        process.kill.assert_called_once()
        process.wait.assert_called_once_with(timeout=5)

    def test_recursive_readonly_bind_requests_private_propagation(self):
        make_bind = ROOT['readonly_bind']
        self.assertEqual(make_bind(Path('/private/inputs'), '/input/control'),
                         'type=bind,src=/private/inputs,dst=/input/control,readonly,'
                         'bind-propagation=rprivate,bind-recursive=readonly')
        with self.assertRaises(ValueError):
            make_bind(Path('/invalid,path'), '/input/control')

    def test_installer_is_fixed_shell_with_one_offline_transaction(self):
        script = ROOT['installer_script']()
        subprocess.run(['/bin/bash', '-n'], input=script, text=True, check=True, timeout=5)
        self.assertEqual(script.count(' install "$@"'), 1)
        self.assertIn('--no-remove', script)
        self.assertNotIn('--allow-unauthenticated', script)
        self.assertNotIn('--allow-downgrades', script)



class Telemetry(unittest.TestCase):
    class Runtime:
        def __init__(self, results):
            self.results = list(results)

        def docker(self, *args, timeout=None):
            value = self.results.pop(0)
            if isinstance(value, Exception):
                raise value
            return value

    def devices(self, temp):
        return {'docker': Path(temp)}

    def test_brief_layer_misses_are_tolerated_but_bounded(self):
        sample = ROOT['sample_storage']
        with tempfile.TemporaryDirectory() as temp:
            stats = {}
            runtime = self.Runtime([b'10\n', subprocess.TimeoutExpired('docker', 20), b'20\n',
                                    subprocess.TimeoutExpired('docker', 20), subprocess.TimeoutExpired('docker', 20),
                                    subprocess.TimeoutExpired('docker', 20)])
            with patch.object(ROOT['shutil'], 'disk_usage', return_value=type('U', (), {'free': 10**15})()):
                sample(runtime, 'c', self.devices(temp), stats, initial=True)
                sample(runtime, 'c', self.devices(temp), stats)
                self.assertEqual(stats['last']['layer_bytes'], 10)
                sample(runtime, 'c', self.devices(temp), stats)
                self.assertEqual((stats['peak_layer_bytes'], stats['consecutive_misses']), (20, 0))
                sample(runtime, 'c', self.devices(temp), stats)
                sample(runtime, 'c', self.devices(temp), stats)
                with self.assertRaisesRegex(ValueError, 'unavailable provisioning storage telemetry'):
                    sample(runtime, 'c', self.devices(temp), stats)
            self.assertEqual(stats['telemetry_misses'], 4)

    def usage(self, *values):
        return patch.object(ROOT['shutil'], 'disk_usage',
                            side_effect=[type('U', (), {'free': v})() for v in values])

    def test_stale_layer_is_marked_and_terminal_must_measure(self):
        sample = ROOT['sample_storage']
        big = 10**15
        with tempfile.TemporaryDirectory() as temp:
            stats = {}
            timeout = subprocess.TimeoutExpired('docker', 20)
            runtime = self.Runtime([b'10\n', timeout, timeout, timeout, timeout])
            with self.usage(*[big] * 6):
                sample(runtime, 'c', self.devices(temp), stats, initial=True)
                sample(runtime, 'c', self.devices(temp), stats)
                self.assertFalse(stats['last']['measured'])
                with self.assertRaisesRegex(ValueError, 'unavailable provisioning storage telemetry'):
                    sample(runtime, 'c', self.devices(temp), stats, terminal=True)
            self.assertEqual((stats['samples'], stats['measured_samples'], stats['telemetry_misses']), (2, 1, 4))

    def test_terminal_measurement_retries_within_bound(self):
        with tempfile.TemporaryDirectory() as temp:
            stats = {}
            runtime = self.Runtime([b'10\n', subprocess.TimeoutExpired('docker', 20), b'30\n'])
            with self.usage(*[10**15] * 4):
                ROOT['sample_storage'](runtime, 'c', self.devices(temp), stats, initial=True)
                ROOT['sample_storage'](runtime, 'c', self.devices(temp), stats, terminal=True)
            self.assertEqual((stats['last']['layer_bytes'], stats['last']['measured']), (30, True))

    def test_reserve_drop_during_slow_query_refuses(self):
        reserve = ROOT['FREE_RESERVE']
        with tempfile.TemporaryDirectory() as temp:
            stats = {}
            runtime = self.Runtime([b'10\n', b'20\n'])
            with self.usage(10**15, 10**15, 10**15, reserve - 1):
                ROOT['sample_storage'](runtime, 'c', self.devices(temp), stats, initial=True)
                with self.assertRaisesRegex(ValueError, 'device reserve'):
                    ROOT['sample_storage'](runtime, 'c', self.devices(temp), stats)

    def test_true_layer_over_budget_refuses(self):
        with tempfile.TemporaryDirectory() as temp:
            stats = {}
            runtime = self.Runtime([b'10\n', str(ROOT['LAYER_LIMIT']).encode()])
            with self.usage(*[10**15] * 4):
                ROOT['sample_storage'](runtime, 'c', self.devices(temp), stats, initial=True)
                with self.assertRaisesRegex(ValueError, 'writable-layer threshold'):
                    ROOT['sample_storage'](runtime, 'c', self.devices(temp), stats, terminal=True)

    def test_initial_layer_measurement_is_required(self):
        with tempfile.TemporaryDirectory() as temp:
            runtime = self.Runtime([subprocess.TimeoutExpired('docker', 20)])
            with self.assertRaisesRegex(ValueError, 'unavailable provisioning storage telemetry'):
                ROOT['sample_storage'](runtime, 'c', self.devices(temp), {}, initial=True)

if __name__ == '__main__':
    unittest.main()
