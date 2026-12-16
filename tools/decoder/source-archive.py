#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Bounded, exact corresponding-source transport, independent of libc choice."""
import contextlib
import gzip
import hashlib
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import stat
import tarfile
import tempfile
import zlib

CHUNK = 1024 * 1024


def require(ok, message):
    if not ok:
        raise ValueError(message)


def valid_name(name):
    return (type(name) is str and len(name) <= 100 and
            re.fullmatch(r'[A-Za-z0-9_+./~-]+', name) is not None and
            all(part not in ('', '.', '..') for part in name.split('/')) and
            PurePosixPath(name).as_posix() == name)


def files(root, limits):
    """Only a complete allowlisted tree of ordinary, exclusively linked files."""
    require(root.is_dir() and not root.is_symlink() and limits and
            all(valid_name(name) and type(cap) is int and cap > 0 for name, cap in limits.items()),
            'invalid corresponding-source inventory')
    dirs = {p.as_posix() for name in limits for p in PurePosixPath(name).parents if p != PurePosixPath('.')}
    actual = set()
    for path in root.rglob('*'):
        name = path.relative_to(root).as_posix()
        info = path.lstat()
        if stat.S_ISDIR(info.st_mode):
            require(name in dirs, 'unexpected corresponding-source directory')
        else:
            require(name in limits and stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and
                    0 < info.st_size <= limits[name], 'unexpected, linked or oversized corresponding-source file')
            actual.add(name)
    require(actual == limits.keys(), 'incomplete decoder source package')


def pack(root, dest, limits, compressed_limit, expanded_limit):
    files(root, limits)
    # USTAR records include a header, 512-byte file padding, end blocks and
    # record padding. Bound the exact expanded size before opening the output.
    extent = sum(512 + ((root / name).stat().st_size + 511) // 512 * 512 for name in limits)
    extent = ((extent + 1024 + tarfile.RECORDSIZE - 1) // tarfile.RECORDSIZE) * tarfile.RECORDSIZE
    require(extent <= expanded_limit, 'oversize expanded decoder source')
    try:
        with dest.open('xb') as raw:
            # Avoid embedding the local destination name or a wall-clock time.
            with gzip.GzipFile(filename='', fileobj=raw, mode='wb', mtime=0, compresslevel=1) as encoded:
                with tarfile.open(fileobj=encoded, mode='w|', format=tarfile.USTAR_FORMAT) as tar:
                    for name in sorted(limits):
                        path = root / name
                        member = tarfile.TarInfo(name)
                        member.mode = 0o644
                        with path.open('rb') as data:
                            info = os.fstat(data.fileno())
                            require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and
                                    0 < info.st_size <= limits[name], 'source file changed during packaging')
                            member.size = info.st_size
                            tar.addfile(member, data)
            require(0 < raw.tell() <= compressed_limit, 'oversize decoder source package')
    except FileExistsError:
        raise
    except BaseException:
        dest.unlink(missing_ok=True)
        raise


@contextlib.contextmanager
def decoded(path, compressed_limit, expanded_limit):
    """Decode one gzip member to a private bounded seekable stream.

    Never accept concatenated streams, trailing bytes, or decompression beyond
    the explicit expanded budget; avoid holding two full source archives in RAM.
    """
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and
            0 < info.st_size <= compressed_limit, 'missing, linked or oversized producer file')
    digest = hashlib.sha256()
    size = 0
    decoder = zlib.decompressobj(wbits=31)
    with path.open('rb') as raw, tempfile.TemporaryFile() as output:
        while block := raw.read(CHUNK):
            size += len(block)
            require(size <= compressed_limit and not decoder.eof, 'invalid or oversized decoder source stream')
            digest.update(block)
            while block:
                data = decoder.decompress(block, min(CHUNK, expanded_limit - output.tell() + 1))
                require(output.tell() + len(data) <= expanded_limit and not decoder.unused_data,
                        'invalid or oversized decoder source stream')
                output.write(data)
                block = decoder.unconsumed_tail
        require(size == info.st_size and decoder.eof and not decoder.unused_data and not decoder.unconsumed_tail,
                'invalid or oversized decoder source stream')
        output.seek(0)
        yield digest.hexdigest(), output


def consume(path, limits, compressed_limit, expanded_limit, checked_members, member_metadata, visit):
    """Verify exact USTAR inventory using the shared OCI raw-header validator."""
    require(limits and all(valid_name(name) and type(cap) is int and cap > 0 for name, cap in limits.items()),
            'invalid corresponding-source inventory')
    seen = set()
    with decoded(path, compressed_limit, expanded_limit) as (digest, stream):
        with tarfile.open(fileobj=stream, mode='r:') as tar:
            for name, member in checked_members(tar):
                require(member.isfile() and name == member.name and name in limits and name not in seen and
                        0 < member.size <= limits[name], 'unexpected decoder source member')
                member_metadata(member, 0o644)
                with tar.extractfile(member) as data:
                    visit(name, data, member.size)
                seen.add(name)
    require(seen == limits.keys(), 'incomplete decoder source package')
    return digest


def restore(path, dest, limits, compressed_limit, expanded_limit, checked_members, member_metadata):
    # Destination is a fresh private staging directory, never a user's archive.
    dest.mkdir(mode=0o700)
    def visit(name, data, size):
        target = dest / name
        target.parent.mkdir(parents=True, exist_ok=True)
        with target.open('xb') as out:
            shutil.copyfileobj(data, out, CHUNK)
        require(target.stat().st_size == size, 'truncated decoder source member')
    return consume(path, limits, compressed_limit, expanded_limit, checked_members, member_metadata, visit)
