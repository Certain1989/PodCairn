#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic negative controls for vendor acquisition and static staging."""
import datetime as dt
import io
from pathlib import Path
import runpy
import struct
import tarfile
import tempfile
import unittest

R = runpy.run_path(str(Path(__file__).with_name('runtime-vendor-inputs.py')))
ARCH = 'amd64'
NOW = dt.datetime(2026, 12, 17, tzinfo=dt.timezone.utc)
INDEX = 'stable/binary-amd64/Packages.gz'
RELEASE = ('Origin: Docker\nSuite: noble\nCodename: noble\nDate: Wed, 16 Dec 2026 00:00:00 +0000\n'
           'Architectures: amd64 arm64\nComponents: stable test\nSHA256:\n ' + '1'*64 + ' 64 ' + INDEX + '\n')


def package(name, version):
    return (f'Package: {name}\nVersion: {version}\nArchitecture: amd64\n'
            f'Filename: dists/noble/pool/stable/amd64/{name}_1_amd64.deb\n'
            f'Size: 64\nSHA256: {"2"*64}\nDescription: synthetic\n')


class VendorInputs(unittest.TestCase):
    def test_primary_key_and_signature(self):
        key = R['KEY']
        row = 'fpr:::::::::' + key + ':\n'
        R['key_identity'](('pub::::::::::\n' + row + 'sub::::::::::\n' + row).encode())
        for bad in (row, 'pub::::::::::\n'+row+'pub::::::::::\n'+row, 'pub::::::::::\n'+row.replace(key,'0'*40)):
            with self.assertRaises(ValueError):
                R['key_identity'](bad.encode())
        sig = '[GNUPG:] VALIDSIG ' + ' '.join(['0']*9+[key]) + '\n'
        R['signature_identity'](sig.encode())
        with self.assertRaises(ValueError):
            R['signature_identity']((sig+'[GNUPG:] BADSIG example\n').encode())
        with self.assertRaises(ValueError):
            R['signature_identity'](sig.replace(key,'0'*40).encode())

    def test_signed_index_selection(self):
        result = R['release_index'](RELEASE.encode(), ARCH, NOW)
        self.assertEqual((result['index'], result['bytes'], result['sha256']), (INDEX,64,'1'*64))
        for invalid in (RELEASE.replace('Origin: Docker','Origin: other'), RELEASE.replace('Suite: noble','Suite: jammy'),
                        RELEASE.replace(' 64 ', ' 9999999999 '), RELEASE+RELEASE.split('SHA256:\n')[1],
                        RELEASE.replace('Date:', 'Valid-Until: Tue, 15 Dec 2026 00:00:00 +0000\nDate:')):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                R['release_index'](invalid.encode(), ARCH, NOW)

    def test_exact_package_identities(self):
        raw = '\n'.join(package(name, version) for name,version in R['VERSIONS'].items())
        self.assertEqual(R['packages'](raw.encode(),ARCH).keys(),R['VERSIONS'].keys())
        for bad in (raw+ '\n'+raw, raw.replace('Architecture: amd64','Architecture: arm64'),
                    raw.replace('pool/stable/amd64/','pool/stable/amd64/../'),
                    raw.replace('Size: 64','Size: 9999999999'), raw.replace('29.10.2','29.10.1')):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                R['packages'](bad.encode(), ARCH)

    def test_no_archive_path_extraction_or_execution(self):
        header = bytearray(64); header[:6] = b'\x7fELF\x02\x01'; struct.pack_into('<H',header,18,62)
        for mode in ('valid','wrong-arch','duplicate','link','missing'):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp); tarpath = root/'data.tar'
                with tarfile.open(tarpath,'w') as archive:
                    escape = tarfile.TarInfo('../../synthetic'); escape.size=64
                    archive.addfile(escape,io.BytesIO(header))
                    if mode != 'missing':
                        item = tarfile.TarInfo('./usr/bin/runc'); item.size=64
                        data = bytearray(header)
                        if mode == 'wrong-arch': struct.pack_into('<H',data,18,183)
                        if mode == 'link': item.type=tarfile.SYMTYPE; item.linkname='/synthetic'; item.size=0
                        archive.addfile(item,io.BytesIO(data[:item.size]))
                        if mode == 'duplicate': archive.addfile(item,io.BytesIO(data))
                if mode == 'valid':
                    self.assertEqual(R['members'](tarpath,{'runc'},root,ARCH)['runc']['size'],64)
                    self.assertEqual((root/'runc').stat().st_mode & 0o777,0o400)
                    self.assertEqual(set(p.name for p in root.iterdir()),{'runc','data.tar'})
                else:
                    with self.assertRaises(ValueError): R['members'](tarpath,{'runc'},root,ARCH)


if __name__ == '__main__':
    unittest.main(verbosity=2)
