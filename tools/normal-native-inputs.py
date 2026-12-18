#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Plan the ordinary native workspace from the actual pinned base's dpkg state.

APT resolves dependencies without executing target code. Every final package
and source identity must exist in the pinned signed indexes; changed/new
archives are subsequently downloaded and verified before offline installation.
The base's installed bytes are bound by the independently verified image
manifest and layers. This is input evidence, not candidate admission.
"""
import argparse
import hashlib
import json
from pathlib import Path
import re
import runpy
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
P = runpy.run_path(str(HERE/'debian-native-plan.py'))
D = P['D']; I = P['I']; require = P['require']
PACK = runpy.run_path(str(HERE/'debian-native-packages.py'))
MAX_STATUS = 8*1024*1024


def base_inventory(raw, arch):
    require(arch in I['ARCHES'] and 0 < len(raw) <= MAX_STATUS, 'invalid base package status')
    result = {}
    for row in D['records'](raw.decode('utf-8')):
        name, version, architecture = (row.get(k, '') for k in ('Package','Version','Architecture'))
        source = re.fullmatch(r'([a-z0-9][a-z0-9+.-]*)(?: \(([^()]+)\))?', row.get('Source', name))
        require(row.get('Status') == 'install ok installed' and D['NAME'].fullmatch(name) and
                D['VERSION'].fullmatch(version) and architecture in (arch,'all') and source and
                D['VERSION'].fullmatch(source[2] or version) and name not in result,
                'invalid or duplicate installed base package')
        result[name] = {'name':name,'architecture':architecture,'version':version,
                        'source':source[1],'source_version':source[2] or version}
    require(0 < len(result) <= 1024, 'empty or excessive base package inventory')
    return result


def transaction_final(before, downloads, requested, binaries, spec, arch):
    # The solver selects changed/new packages; do not pretend its archive
    # list also contains unchanged installed roots. Reject any downgrade,
    # change of architecture, removal, missing signed record or source mismatch.
    identities = dict(before)
    changed = {}
    for row in downloads:
        name = row['name']; previous = before.get(name)
        require(name not in changed and row['architecture'] in (arch,'all'), 'duplicate or foreign transaction package')
        if previous:
            require(previous['architecture'] == row['architecture'] and
                    subprocess.run(['/usr/bin/dpkg','--compare-versions',row['version'],'ge',previous['version']],
                                   env={'PATH':'/usr/bin:/bin','LC_ALL':'C'},timeout=5).returncode == 0,
                    'transaction downgrade or architecture change')
        identities[name] = {k:row[k] for k in ('name','architecture','version','source','source_version')}
        changed[name] = row
    require(set(requested) <= set(identities) and len(identities) <= 1024, 'transaction omitted required package')
    wanted = {(p['name'],p['architecture'],p['version']):p for p in identities.values()}
    selected = {}
    for suite, path in binaries.items():
        prefix = P['prefix_for'](spec, I['SUITES'][suite])
        for stanza in P['paragraphs'](path):
            key = tuple(P['field'](stanza,k) for k in ('Package','Architecture','Version'))
            if key not in wanted: continue
            items = D['binary_records'](stanza)
            require(set(items) == {key}, 'invalid final signed package record')
            item = items[key]
            require((item['source'],item['source_version']) == (wanted[key]['source'],wanted[key]['source_version']),
                    'installed source identity differs from signed index')
            row = {**wanted[key],**item,'archive_path':prefix+item['filenames'][0]}
            old = selected.get(key)
            if old:
                # Identical bytes can legitimately be available in multiple
                # signed suites; conflicting bytes are never selectable.
                require(all(old[k]==row[k] for k in ('sha256','bytes','source','source_version')), 'conflicting final signed package record')
            else: selected[key] = row
    require(selected.keys() == wanted.keys(), 'final installed package absent from signed snapshot')
    for name,row in changed.items():
        final = selected[(name,row['architecture'],row['version'])]
        require(all(final[k]==row[k] for k in ('sha256','bytes','source','source_version')), 'transaction archive differs from final signed identity')
    return sorted(selected.values(),key=lambda r:r['name'])


def resolve(config, requested, spec, binaries, arch):
    result = subprocess.run([str(P['APT']),'-qq','--print-uris','--download-only','--yes','--no-install-recommends',
                             '--no-remove','install',*requested],env={'PATH':'/usr/bin:/bin','LC_ALL':'C','APT_CONFIG':str(config)},
                            cwd=config.parent,capture_output=True,timeout=120)
    require(result.returncode == 0 and len(result.stdout)<=P['MAX_PLAN'] and len(result.stderr)<=P['MAX_PLAN'],
            'base transaction selection failed')
    # The empty-state planner requires every root to be downloaded; the actual
    # base transaction instead checks the final signed installed inventory.
    return P['bind_binaries'](P['parse_plan'](result.stdout.decode('utf-8'),spec),spec,binaries,arch,[])


def prepare(indexes, raw_status, arch, context, work, profile='recipient'):
    require(profile in ('build','recipient'), 'invalid native package profile')
    before = base_inventory(raw_status,arch)
    verified = work/'verified'; verified.mkdir(mode=0o700)
    spec,index_receipt = P['authenticate'](indexes,verified,context)
    receipt_bytes = P['checked'](indexes/'receipt.json',P['MAX_PLAN'])
    (verified/'receipt.json').write_bytes(receipt_bytes)
    state = work/'apt'; state.mkdir(mode=0o700)
    config,binaries = P['prepare_apt'](spec,verified,state,arch)
    (state/'status').write_bytes(raw_status)
    requested = sorted(set(before)|set(P['roots'](binaries['trixie'],arch,profile)))
    downloads = resolve(config,requested,spec,binaries,arch)
    final = transaction_final(before,downloads,requested,binaries,spec,arch)
    source_indexes = {}
    for suite, release in spec['releases'].items():
        path = next(x for x in release['indexes'] if x.startswith('main/source/'))
        dest = work/(suite+'-Sources'); P['decompress'](verified/suite/path,dest); source_indexes[suite]=dest
    sources = P['bind_sources'](final,source_indexes,spec)
    receipt = {**context,'architecture':arch,'kind':'ordinary-native-base-transaction','admission':'not-qualified',
               'installation':'not-run','profile':profile,'index_receipt_sha256':index_receipt,
               'base_status_sha256':hashlib.sha256(raw_status).hexdigest(),'roots':requested,
               'base_packages':sorted(before.values(),key=lambda r:r['name']),
               'packages':final,'downloads':downloads,'sources':sources}
    return receipt,config,verified,spec


def acquire_transaction(receipt,config,verified,spec,work):
    downloads = receipt['downloads']
    expected = {p['sha256']:p for p in downloads}
    require(len(expected)==len(downloads) and 0<sum(p['bytes'] for p in downloads)<=PACK['MAX_BYTES'],
            'invalid or oversized transaction acquisition')
    dest=work/'packages'; dest.mkdir(mode=0o700)
    PACK['download'](config,dest,downloads)
    actual=PACK['verify_downloads'](dest,expected)
    mirror=work/'mirror'
    files=PACK['local_mirror'](spec,verified,{receipt['architecture']:{p['name']:p for p in downloads}},actual,mirror)
    return mirror, {'files':len(files),'bytes':sum(s for _,s in files.values()),'downloaded_sha256':sorted(actual)}


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('indexes',type=Path); parser.add_argument('base_status',type=Path)
    parser.add_argument('arch',choices=I['ARCHES']); parser.add_argument('output',type=Path)
    for key in ('revision','tree','run_id','run_attempt'): parser.add_argument(key)
    args=parser.parse_args()
    context={k:getattr(args,k) for k in ('revision','tree','run_id','run_attempt')}
    raw=P['checked'](args.base_status,MAX_STATUS)
    with tempfile.TemporaryDirectory(prefix='normal-native-plan-') as tmp:
        receipt,_,_,_=prepare(args.indexes,raw,args.arch,context,Path(tmp))
    with args.output.open('x') as out:
        json.dump(receipt,out,sort_keys=True,indent=2); out.write('\n')

if __name__=='__main__': main()
