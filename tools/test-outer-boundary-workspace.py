#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import runpy
from pathlib import Path
import unittest
from unittest.mock import Mock, patch

W=runpy.run_path(str(Path(__file__).with_name('outer-boundary-workspace.py')))
MOUNT=('1 0 8:1 / / ro - ext4 /dev/example rw\n'
       '2 1 8:1 /input /input ro - ext4 /dev/example rw\n'
       '3 1 0:10 / /work rw,nosuid,nodev - tmpfs tmpfs rw,size=1024k,nr_inodes=128\n')


class Workspace(unittest.TestCase):
    def test_exact_mounts_and_limits(self):
        observe=W['mount_observations']
        capacity='4096:256:128:tmpfs'
        self.assertTrue(all(observe(MOUNT,capacity).values()))
        for bad,field in ((MOUNT.replace('/ / ro','/ / rw'),'readonly_root'),(MOUNT.replace('rw,nosuid,nodev','rw,nodev'),'private_workspace'),(MOUNT.replace('tmpfs tmpfs','ext4 tmpfs'),'private_workspace'),(MOUNT+MOUNT.splitlines()[2]+'\n','private_workspace')):
            self.assertFalse(observe(bad,capacity)[field])
        for bad in ('4096:257:128:tmpfs','4096:256:129:tmpfs','4096:256:128:ext4','bad'):
            self.assertFalse(observe(MOUNT,bad)['workspace_capacity'])
        with self.assertRaises(ValueError):observe('invalid',capacity)

    def test_effective_input_mount_and_identity(self):
        observe=W['input_observations']
        self.assertEqual(observe('8:123','8:123','1'),{'exact_input':True,'readonly_input':True})
        self.assertFalse(observe('8:123','8:123','0')['readonly_input'])
        self.assertFalse(observe('8:123','8:124','1')['exact_input'])
        self.assertFalse(observe('unknown','unknown','1')['exact_input'])
        self.assertFalse(observe('8:123','8:123','unknown')['readonly_input'])
        # No separate mount is necessary when the actual file resides on the
        # read-only root. The independent kernel/path check is still required.
        self.assertTrue(all(W['mount_observations'](MOUNT.replace(MOUNT.splitlines()[1]+'\n',''),'4096:256:128:tmpfs').values()))

    def test_fixed_service(self):
        root=Path('/var/tmp/fixture/root');unit='podcairn-workspace-'+'a'*32+'.service'
        for mode in ('normal','overflow','timeout'):
            args=W['service'](root,unit,mode,root/'marker')
            for prop in ('DynamicUser=yes','PrivateNetwork=yes','ProtectSystem=strict','NoNewPrivileges=yes','RestrictAddressFamilies=AF_UNIX','MemoryMax=134217728','TasksMax=32','PrivateTmp=yes','InaccessiblePaths=/tmp /var/tmp -/dev/shm -/dev/mqueue','KillMode=control-group','ReadWritePaths=/work','ReadOnlyPaths=/input','TemporaryFileSystem=/work:rw,nosuid,nodev,size=1048576,nr_inodes=128,mode=1777'):
                self.assertIn('--property='+prop,args)
            self.assertNotIn('--property=PrivateTmp=no',args)
            self.assertEqual(args[-3:],['/canary',mode,str(root/'marker')])
        for bad in ('other','../canary'):
            with self.assertRaises(ValueError):W['service'](root,unit,bad,root/'marker')

    def test_bounded_failure_observation(self):
        capture=Mock()
        capture.snapshot.return_value=(b'workspace-canary-fail:13\n',b'synthetic stderr')
        capture.overflow.is_set.return_value=False
        process=Mock();process.poll.return_value=1
        with patch.dict(W['guest'],{'service_exit':lambda _: {'ExecMainStatus':1,'Result':'exit-code'}}):
            info=W['failure_observations']('synthetic.service',process,capture)
            self.assertEqual(info['canary_check'],13)
            self.assertEqual(info['service_exit']['ExecMainStatus'],1)
            self.assertNotIn('synthetic stderr',str(info))
            for bad in (b'workspace-canary-fail:0\n',b'workspace-canary-fail:1234\n',b'raw workspace-canary-fail:13\n'):
                capture.snapshot.return_value=(bad,b'')
                self.assertNotIn('canary_check',W['failure_observations']('synthetic.service',process,capture))


if __name__=='__main__': unittest.main()
