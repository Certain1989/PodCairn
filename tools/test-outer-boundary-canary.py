#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import runpy
import unittest
from pathlib import Path

HERE=Path(__file__).resolve().parent
canary=runpy.run_path(str(HERE/'outer-boundary-canary.py'))
packages=runpy.run_path(str(HERE/'outer-boundary-packages.py'))


class Boundary(unittest.TestCase):
    def test_exact_package_and_ambiguity(self):
        record=('Package: qemu-system-x86\nVersion: 1:8.2.2-1\nArchitecture: amd64\nSource: qemu\n'
                'Filename: pool/main/q/qemu/qemu.deb\nSize: 123\nSHA256: '+'a'*64+'\n')
        args=('qemu-system-x86','1:8.2.2-1','amd64')
        self.assertEqual(packages['package_metadata'](record,*args)['sha256'],'a'*64)
        for invalid in (record.replace('amd64','arm64'),record.replace('pool/main/','pool/universe/'),
                        record.replace('Source: qemu','Source: other'),record+'\n'+record.replace('a'*64,'b'*64),
                        record.replace('Size: 123','Size: 9999999999')):
            with self.assertRaises(ValueError): packages['package_metadata'](invalid,*args)

    def test_archive_signers(self):
        key=sorted(packages['KEYS'])[0]
        status='[GNUPG:] VALIDSIG '+key+' 2026-12-17 1 0 4 0 1 10 01 '+key+'\n'
        self.assertEqual(packages['signers'](status),[key])
        for invalid in (status.replace(key,'0'*40),status+'[GNUPG:] BADSIG invalid\n',''):
            with self.assertRaises(ValueError): packages['signers'](invalid)

    def test_limit_observations_are_individual_and_fail_closed(self):
        valid=['134217728','32',['50000','100000'],'17:123','17:123','17:124','17:124','net:[1]','net:[2]']
        observe=canary['limit_observations']
        self.assertTrue(all(observe(*valid).values()))
        for index,bad,field in ((0,'max','memory_limit'),(1,'max','process_limit'),
                                (2,['max','100000'],'cpu_limit'),(3,'17:125','separate_root'),
                                (5,'17:125','exact_canary_executable'),(8,'net:[1]','separate_network_namespace')):
            args=valid.copy(); args[index]=bad
            result=observe(*args)
            self.assertFalse(result[field]); self.assertEqual(sum(result.values()),5)
        for malformed in ('','0:0','/var/tmp/root','17:','17:123\n17:123'):
            self.assertFalse(canary['same_file_identity'](malformed,malformed))

    def test_benign_service_arguments(self):
        root=Path('/var/tmp/fixture/root'); unit='podcairn-boundary-'+'a'*32+'.service'
        command=canary['properties'](root,unit,20,'/var/tmp/fixture/marker','42')
        for prop in ('RootDirectory='+str(root),'DynamicUser=yes','PrivateNetwork=yes','ProtectSystem=strict',
                     'NoNewPrivileges=yes','RestrictAddressFamilies=AF_UNIX','MemoryMax=134217728',
                     'TasksMax=32','RuntimeMaxSec=20s'):
            self.assertIn('--property='+prop,command)
        self.assertEqual(command[-3:],['/canary','/var/tmp/fixture/marker','42'])
        for bad in (('other.service',20),(unit,1000)):
            with self.assertRaises(ValueError): canary['properties'](root,*bad)


if __name__=='__main__': unittest.main()
