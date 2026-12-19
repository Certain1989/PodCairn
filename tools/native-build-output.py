#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Read only the expected regular outputs from a stopped native build."""
import hashlib
from pathlib import Path, PurePosixPath
import re
import shutil
import stat
import tarfile

BLOCK = 512
CHUNK = 1024 * 1024
MAX_FILES = 128
MAX_SIZE = 320 * 1024 * 1024
OWNER = 65534
NAME = re.compile(r'[A-Za-z0-9._+/-]{1,100}\Z')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def validate_outputs(outputs):
    require(type(outputs) is dict and 0 < len(outputs) <= MAX_FILES, 'invalid expected native output set')
    for name, (mode, size) in outputs.items():
        path = PurePosixPath(name)
        require(NAME.fullmatch(name) and not path.is_absolute() and '..' not in path.parts
                and path.parts and path.as_posix() == name and mode in (0o444, 0o555)
                and type(size) is int and 0 < size <= MAX_SIZE, 'invalid expected native output')
    require(sum(size for _, size in outputs.values()) < MAX_SIZE, 'native output limit exceeds transport')


def extract(stream, destination, outputs):
    """Extract a bounded USTAR stream into a newly created private directory.

    Only the caller's exact file list drives extraction. Archives can carry
    neither links nor directory metadata, modes, paths or additional files.
    The host assigns its own ownership and returns actual size/digest records.
    """
    validate_outputs(outputs)
    destination = Path(destination)
    destination.mkdir(mode=0o700)
    try:
        actual = {}
        remaining = MAX_SIZE
        while True:
            header = stream.read(BLOCK)
            require(len(header) == BLOCK and remaining >= BLOCK, 'truncated or oversized native output')
            remaining -= BLOCK
            if header == bytes(BLOCK):
                end = stream.read(min(remaining, 32 * BLOCK) + 1)
                require(len(end) >= BLOCK and len(end) <= min(remaining, 32 * BLOCK)
                        and len(end) % BLOCK == 0 and not any(end), 'invalid native output trailer')
                break
            require(header[257:265] == b'ustar\x0000' and header[156:157] == tarfile.REGTYPE,
                    'native output must be a regular USTAR member')
            item = tarfile.TarInfo.frombuf(header, 'ascii', 'strict')
            require(item.name in outputs and item.name not in actual and not item.linkname
                    and item.uid == item.gid == OWNER and item.devmajor == item.devminor == 0,
                    'unexpected native output name, owner or link')
            mode, limit = outputs[item.name]
            pad = (-item.size) % BLOCK
            require(item.mode == mode and 0 < item.size <= limit
                    and remaining >= item.size + pad, 'native output mode or size differs from contract')
            target = destination / item.name
            target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            unconsumed = item.size
            digest = hashlib.sha256()
            with target.open('xb') as out:
                while unconsumed:
                    data = stream.read(min(CHUNK, unconsumed))
                    require(data and len(data) <= unconsumed, 'incomplete native output payload')
                    digest.update(data)
                    out.write(data)
                    unconsumed -= len(data)
            target.chmod(mode)
            require(target.stat().st_nlink == 1 and stat.S_ISREG(target.lstat().st_mode),
                    'unsafe native output materialization')
            padding = stream.read(pad)
            require(len(padding) == pad and not any(padding), 'invalid native output payload padding')
            remaining -= item.size + pad
            actual[item.name] = {'sha256': digest.hexdigest(), 'bytes': item.size}
        require(actual.keys() == outputs.keys(), 'native output is incomplete')
        return actual
    except BaseException:
        shutil.rmtree(destination)
        raise
