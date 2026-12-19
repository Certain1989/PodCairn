#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Acquire exact signed Debian indexes without a container or package install.

The public keyring contains only public certificates from Debian
archive-keyring 2025.1, byte-identical to the previously pinned keyring.
Debian documents that the keys themselves are not copyrightable. This is read-only acquisition evidence, not native root admission.
Neither package maintainer scripts nor downloaded executables are run.
"""
import argparse
import json
from pathlib import Path
import re
import runpy
import shutil
import stat

INPUT = runpy.run_path(str(Path(__file__).with_name('debian-inputs.py')))
require = INPUT['require']
KEYRING = Path(__file__).with_name('debian-archive-keyring.pgp')
LOCK = Path(__file__).with_name('debian-inputs.json')


def acquire(lock, keyring, arch, output, context, *, fetch=INPUT['fetch'], verify=INPUT['verify_release']):
    require(set(context) == {'revision', 'tree', 'run_id', 'run_attempt'} and
            all(re.fullmatch(r'[a-f0-9]{40}', context[k]) for k in ('revision', 'tree')) and
            all(re.fullmatch(r'[1-9][0-9]{0,19}', context[k]) for k in ('run_id', 'run_attempt')),
            'invalid acquisition context')
    require(arch in (*INPUT['ARCHES'], 'both'), 'invalid index acquisition architecture')
    arches = list(INPUT['ARCHES']) if arch == 'both' else [arch]
    spec, _, _, _ = INPUT['frozen_context'](lock, arches[0])
    require(stat.S_ISREG(keyring.lstat().st_mode) and 0 < keyring.stat().st_size <= 1024*1024,
            'invalid public archive keyring')
    key = keyring.read_bytes()
    require(INPUT['sha'](key) == spec['keyring']['sha256'], 'archive keyring digest mismatch')
    # The exact keyring is the existing trust anchor, not one supplied by an
    # untrusted downloaded Release or by the host distribution.
    output.mkdir(mode=0o700)
    try:
        ring = output / 'archive-keyring.gpg'
        ring.write_bytes(key)
        home = output / 'gnupg'
        home.mkdir(mode=0o700)
        receipt = {**context, 'architectures': arches, 'kind': 'authenticated-index-acquisition',
                   'admission': 'not-qualified', 'execution': 'not-run',
                   'keyring': spec['keyring']['sha256'], 'cutoff': spec['cutoff'], 'releases': {}}
        for suite, archive in INPUT['SUITES'].items():
            frozen = spec['releases'][suite]
            dest = output / suite
            dest.mkdir(mode=0o700)
            signed = dest / 'InRelease'
            raw = fetch(frozen['url'], signed, 2*1024*1024, ca=INPUT['TRANSPORT_CA'])
            require(INPUT['sha'](raw) == frozen['sha256'], 'frozen signed Release digest mismatch')
            # Independently validate the signature and actual signed index
            # descriptors before any index bytes are requested.
            actual = verify(signed, ring, home, suite, spec['imports'][archive])
            require(actual == {k: frozen[k] for k in ('date', 'indexes')},
                    'signed Release differs from the frozen index inventory')
            chosen = {k: v for k, v in actual['indexes'].items()
                      if k.startswith(tuple(f'main/binary-{a}/' for a in arches) + ('main/source/',))}
            require(len(chosen) == len(arches) + 1, 'missing native or source index')
            for path, identity in sorted(chosen.items()):
                url = frozen['url'].removesuffix('InRelease') + path
                target = dest / path
                target.parent.mkdir(parents=True, exist_ok=True)
                data = fetch(url, target, identity['bytes'], ca=INPUT['TRANSPORT_CA'])
                require(len(data) == identity['bytes'] and INPUT['sha'](data) == identity['sha256'],
                        'authenticated index digest or size mismatch')
            receipt['releases'][suite] = {'sha256': frozen['sha256'], 'indexes': chosen}
        shutil.rmtree(home)
        # Publish evidence only after every requested index was verified.
        with (output / 'receipt.json').open('x') as out:
            json.dump(receipt, out, sort_keys=True, indent=2)
            out.write('\n')
        return receipt
    except BaseException:
        shutil.rmtree(output)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('arch', choices=(*INPUT['ARCHES'], 'both'))
    parser.add_argument('revision')
    parser.add_argument('tree')
    parser.add_argument('run_id')
    parser.add_argument('run_attempt')
    parser.add_argument('output', type=Path)
    args = parser.parse_args()
    context = {k: getattr(args, k) for k in ('revision', 'tree', 'run_id', 'run_attempt')}
    acquire(LOCK, KEYRING, args.arch, args.output, context)


if __name__ == '__main__':
    main()
