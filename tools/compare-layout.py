#!/usr/bin/env python3
"""Compare a previously qualified OCI archive with a private transfer layout.

The strict original archive inspector remains mandatory. Transport wrappers
may differ; the complete content-addressed blob inventory must not.
"""
import hashlib
import pathlib
import re
import stat
import sys
import tarfile


def require(ok, message):
    if not ok:
        raise SystemExit(message)


def compare(source, layout, index_file, index):
    require(re.fullmatch(r"sha256:[a-f0-9]{64}", index), "Invalid index digest")
    expected = {}
    with tarfile.open(source, 'r:') as tar:
        for member in tar:
            if not member.name.startswith('blobs/sha256/'):
                continue
            name = member.name.removeprefix('blobs/sha256/')
            require(member.isfile() and re.fullmatch(r'[0-9a-f]{64}', name)
                    and name not in expected, 'Invalid original blob inventory')
            data = tar.extractfile(member).read()
            require(hashlib.sha256(data).hexdigest() == name, 'Invalid original blob digest')
            expected[name] = data
    base = layout / 'blobs' / 'sha256'
    for directory in (layout, layout / 'blobs', base):
        require(stat.S_ISDIR(directory.lstat().st_mode), 'Unexpected layout directory')
    require({p.name for p in base.iterdir()} == set(expected), 'Transferred blob inventory differs')
    require({p.name for p in (layout / 'blobs').iterdir()} == {'sha256'}, 'Unexpected blob namespace')
    for name, data in expected.items():
        path = base / name
        st = path.lstat()
        require(stat.S_ISREG(st.st_mode) and st.st_size == len(data), 'Transferred blob type/size differs: ' + name)
        require(path.read_bytes() == data, 'Transferred blob bytes differ: ' + name)
    raw = index_file.read_bytes()
    require('sha256:' + hashlib.sha256(raw).hexdigest() == index, 'Transferred index digest differs')
    require(expected.get(index[7:]) == raw, 'Transferred index bytes differ')
    print(f'PASS: exact OCI index and all {len(expected)} blobs match byte-for-byte.')


if __name__ == '__main__':
    if len(sys.argv) != 5:
        raise SystemExit('Usage: compare-layout.py ORIGINAL.tar LAYOUT RAW_INDEX.json sha256:DIGEST')
    compare(*map(pathlib.Path, sys.argv[1:4]), sys.argv[4])
