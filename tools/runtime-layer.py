#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Assemble and check the fixed Debian scratch runtime layer.

This component neither provisions nor executes a compiler or container. Its
caller must establish the trusted, independently verified input digest map and
provide private directory descriptors after construction has stopped. A valid
layer is not an admission receipt or a complete OCI image.
"""
import gzip
import hashlib
import os
from pathlib import Path
import re
import runpy
import secrets
import stat
import tarfile
import tempfile
import zlib

# Reuse the exact existing static PIE and raw USTAR checks, and the measured
# native package notice inventory, rather than invent a new archive policy.
PROOF = runpy.run_path(str(Path(__file__).with_name('debian-proof.py')))
OCI = PROOF['OCI']
VERIFY = PROOF['VERIFY']
LIMIT = 64 * 1024 * 1024  # Two platforms must fit the existing 128 MiB bound.
CHUNK = 1024 * 1024
DIRS = frozenset(('etc', 'etc/ssl', 'etc/ssl/certs', 'licenses', 'licenses/ffmpeg'))
MODES = {'podcairn': 0o755, 'podcairn-ffmpeg': 0o555, 'etc/passwd': 0o644,
         'etc/ssl/certs/ca-certificates.crt': 0o644, 'licenses/LICENSE': 0o644,
         'licenses/THIRD_PARTY_NOTICES.md': 0o644}
MODES.update({'licenses/ffmpeg/' + name: 0o444 for name in VERIFY['NOTICES']})
MODES.update({'licenses/ffmpeg/debian-' + name: 0o444 for name in PROOF['DEBIAN_NOTICES']})
NAMES = sorted(DIRS | MODES.keys())
OUTPUT = 'layer.tar.gz'
require = OCI['require']


def digest(value):
    return 'sha256:' + hashlib.sha256(value).hexdigest()


def input_contract(pins, arch):
    require(arch in ('amd64', 'arm64') and type(pins) is dict and set(pins) == MODES.keys()
            and all(type(value) is str and re.fullmatch(r'sha256:[a-f0-9]{64}', value)
                    for value in pins.values()), 'invalid runtime input identities')
    # The independent producer must bind the integration licence to both paths.
    require(pins['licenses/LICENSE'] == pins['licenses/ffmpeg/PodCairn-MIT'],
            'integration licence identity mismatch')


def header(name, size=0):
    member = tarfile.TarInfo(name)
    if name in DIRS:
        member.type = tarfile.DIRTYPE
        member.mode = 0o755
    else:
        member.mode = MODES[name]
        member.size = size
    return member


def identity(info):
    return (info.st_dev, info.st_ino, info.st_mode, info.st_uid, info.st_gid,
            info.st_nlink, info.st_size, info.st_mtime_ns, info.st_ctime_ns)


def mount_id(fd):
    """Return the kernel mount ID of an open descriptor, including O_PATH.

    Overlay filesystems report different st_dev values for directories and
    regular files, so containment is bound to the actual mount instead.
    """
    with open('/proc/self/fdinfo/' + str(fd), 'rb') as info:
        for line in info:
            key, _, value = line.partition(b':')
            if key == b'mnt_id':
                return int(value)
    raise ValueError('mount identity unavailable')


def children(prefix):
    base = prefix + '/' if prefix else ''
    return {name[len(base):] for name in NAMES if name.startswith(base)
            and '/' not in name[len(base):]}


def inventory(fd, expected):
    # Stop at the first unexpected name; never accumulate an arbitrary tree.
    seen = set()
    with os.scandir(fd) as entries:
        for entry in entries:
            require(entry.name in expected and entry.name not in seen,
                    'unexpected runtime input entry')
            seen.add(entry.name)
    require(seen == expected, 'missing runtime input entry')


class HashReader:
    def __init__(self, stream):
        self.stream, self.hash = stream, hashlib.sha256()

    def read(self, size):
        data = self.stream.read(size)
        self.hash.update(data)
        return data


class BoundedSink:
    def __init__(self, stream):
        self.stream, self.hash, self.size = stream, hashlib.sha256(), 0

    def write(self, data):
        self.size += len(data)
        require(self.size <= LIMIT, 'oversize uncompressed runtime layer')
        self.hash.update(data)
        return self.stream.write(data)


def write_tree(tar, fd, prefix, mount, pins):
    before = os.fstat(fd)
    require(stat.S_ISDIR(before.st_mode) and mount_id(fd) == mount
            and not before.st_mode & 0o7022, 'unsafe runtime input directory')
    expected = children(prefix)
    inventory(fd, expected)
    for child in sorted(expected):
        name = prefix + '/' + child if prefix else child
        if name in DIRS:
            nested = os.open(child, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=fd)
            try:
                tar.addfile(header(name))
                write_tree(tar, nested, name, mount, pins)
                require(identity(os.fstat(nested)) == identity(os.stat(child, dir_fd=fd, follow_symlinks=False)),
                        'runtime directory replaced during assembly')
            finally:
                os.close(nested)
            continue
        # O_PATH does not open a device/FIFO for I/O. Inspect the bound inode
        # before reopening that exact descriptor via the trusted Linux procfs.
        held = os.open(child, os.O_PATH | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=fd)
        try:
            info = os.fstat(held)
            require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and mount_id(held) == mount
                    and stat.S_IMODE(info.st_mode) in (MODES[name] | 0o200, MODES[name] & ~0o200)
                    and 0 < info.st_size <= LIMIT, 'unsafe runtime input file')
            read_fd = os.open('/proc/self/fd/' + str(held), os.O_RDONLY | os.O_NONBLOCK | os.O_CLOEXEC)
            with os.fdopen(read_fd, 'rb') as stream:
                require(identity(os.fstat(stream.fileno())) == identity(info), 'runtime input changed before read')
                reader = HashReader(stream)
                tar.addfile(header(name, info.st_size), reader)
                require(not stream.read(1) and 'sha256:' + reader.hash.hexdigest() == pins[name]
                        and identity(os.fstat(stream.fileno())) == identity(info)
                        and identity(os.stat(child, dir_fd=fd, follow_symlinks=False)) == identity(info),
                        'runtime input changed or digest mismatch')
        finally:
            os.close(held)
    inventory(fd, expected)
    require(identity(os.fstat(fd)) == identity(before), 'runtime input directory changed')


def verify_layer(stream, pins, arch, layer_digest, diffid):
    """Check actual compressed bytes and exact members without extracting paths."""
    input_contract(pins, arch)
    stream.seek(0)
    require(stream.read(10) == bytes.fromhex('1f8b08000000000000ff'), 'unexpected runtime gzip header')
    stream.seek(0)
    compressed, raw_hash = hashlib.sha256(), hashlib.sha256()
    decoder = zlib.decompressobj(31)
    size = 0
    with tempfile.TemporaryFile() as raw:
        while block := stream.read(CHUNK):
            size += len(block)
            require(size <= LIMIT and not decoder.eof, 'invalid or oversized runtime gzip')
            compressed.update(block)
            while block:
                data = decoder.decompress(block, min(CHUNK, LIMIT - raw.tell() + 1))
                require(raw.tell() + len(data) <= LIMIT and not decoder.unused_data,
                        'invalid or oversized runtime layer')
                raw_hash.update(data)
                raw.write(data)
                block = decoder.unconsumed_tail
        require(decoder.eof and not decoder.unused_data and not decoder.unconsumed_tail
                and 'sha256:' + compressed.hexdigest() == layer_digest
                and 'sha256:' + raw_hash.hexdigest() == diffid, 'runtime layer digest or stream mismatch')
        extent = raw.tell()
        raw.seek(0)
        seen = []
        with tarfile.open(fileobj=raw, mode='r:') as tar:
            for name, member in OCI['checked_members'](tar):
                require(name in DIRS or name in MODES, 'unexpected runtime layer member')
                seen.append(name)
                require(member.mtime == 0 and ((member.isdir() and name in DIRS and member.size == 0)
                        or (member.isfile() and name in MODES and 0 < member.size <= LIMIT)),
                        'unexpected runtime layer type, timestamp or size')
                OCI['member_metadata'](member, 0o755 if name in DIRS else MODES[name])
                # Reject alternative numeric encodings and metadata even when
                # the parser would interpret them as the same values.
                raw.seek(member.offset)
                require(raw.read(512) == header(name, member.size).tobuf(tarfile.USTAR_FORMAT),
                        'noncanonical runtime layer header')
                if member.isdir():
                    continue
                with tar.extractfile(member) as data:
                    if name in ('podcairn', 'podcairn-ffmpeg', 'etc/passwd'):
                        if name == 'etc/passwd':
                            require(member.size <= 1024, 'oversized runtime passwd')
                        payload = data.read()
                        require(len(payload) == member.size and digest(payload) == pins[name], 'runtime layer input mismatch')
                        if name == 'podcairn-ffmpeg':
                            PROOF['static_pie'](payload, arch)
                        elif name == 'podcairn':
                            VERIFY['static_elf'](payload, arch)
                        else:
                            require(re.fullmatch(rb'nobody:x:65534:65534:[^:\x00\r\n]*:/[^:\x00\r\n]*:/[^:\x00\r\n]+\n', payload),
                                    'unexpected runtime nobody identity')
                    else:
                        require('sha256:' + hashlib.file_digest(data, 'sha256').hexdigest() == pins[name],
                                'runtime layer input mismatch')
            padded = ((tar.offset + 1024 + tarfile.RECORDSIZE - 1) // tarfile.RECORDSIZE) * tarfile.RECORDSIZE
        require(seen == NAMES and extent == padded, 'runtime layer inventory, order or extent mismatch')
    return {'digest': layer_digest, 'diff_id': diffid, 'size': size}


def assemble(root_fd, output_fd, pins, arch):
    """Publish one checked layer, atomically and without replacing an old file.

    Both descriptors must designate private roots, not arbitrary archive data.
    The output directory must be exclusively writable by the trusted caller.
    No unadmitted artifact may become a candidate merely by calling this.
    """
    input_contract(pins, arch)
    out = os.fstat(output_fd)
    require(stat.S_ISDIR(out.st_mode) and out.st_uid == os.geteuid()
            and stat.S_IMODE(out.st_mode) == 0o700, 'output must be a private directory')
    tmp = 'layer-tmp-' + secrets.token_hex(16)
    fd = os.open(tmp, os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_CLOEXEC, 0o600, dir_fd=output_fd)
    try:
        with os.fdopen(fd, 'w+b') as stream:
            with gzip.GzipFile(filename='', fileobj=stream, mode='wb', mtime=0, compresslevel=6) as encoded:
                sink = BoundedSink(encoded)
                with tarfile.open(fileobj=sink, mode='w|', format=tarfile.USTAR_FORMAT) as tar:
                    write_tree(tar, root_fd, '', mount_id(root_fd), pins)
            stream.flush()
            stream.seek(0)
            layer_digest = 'sha256:' + hashlib.file_digest(stream, 'sha256').hexdigest()
            diffid = 'sha256:' + sink.hash.hexdigest()
            result = verify_layer(stream, pins, arch, layer_digest, diffid)
            os.fchmod(stream.fileno(), 0o400)
            os.fsync(stream.fileno())
        # Fixed destination, no symlink following and no replacement. Close
        # the verified file before exposing it; sync after unlinking its
        # temporary name so successful publication has exactly one link.
        os.link(tmp, OUTPUT, src_dir_fd=output_fd, dst_dir_fd=output_fd, follow_symlinks=False)
    finally:
        os.unlink(tmp, dir_fd=output_fd)
    os.fsync(output_fd)
    return result
