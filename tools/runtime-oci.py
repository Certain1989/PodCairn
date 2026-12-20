#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Deterministic OCI envelope for independently identified native outputs.

This is a fixed scratch image contract, not a general image builder. Callers
must supply independently verified, same-attempt producer receipts and private
immutable layer streams. Neither a receipt's syntax nor successful assembly
confers compiler, runtime, security, source or release admission. The final
index/archive identities are external to the subject-bound build statement.
"""
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import runpy
import secrets
import shutil
import stat
import tarfile
import tempfile

LAYER = runpy.run_path(str(Path(__file__).with_name('runtime-layer.py')))
OCI = LAYER['OCI']
require = OCI['require']
LIMIT = OCI['LIMIT']
OUTPUT = 'image.oci.tar'
ARCHES = frozenset(('amd64', 'arm64'))
CONTEXT = frozenset(('revision', 'tree', 'run_id', 'run_attempt'))
MATERIALS = frozenset(('source_tree', 'recipe', 'native_root', 'native_packages',
                       'go_sdk', 'go_modules', 'ffmpeg_source', 'linked_inputs',
                       'corresponding_source', 'producer_tools'))
DIRECTORIES = frozenset(('blobs', 'blobs/sha256'))


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':'), ensure_ascii=True,
                      allow_nan=False).encode('ascii')


def shape(value, fields):
    require(type(value) is dict and value.keys() == fields, 'unexpected native image metadata shape')


def matches(value, pattern):
    return type(value) is str and re.fullmatch(pattern, value) is not None


def digest_id(value):
    return matches(value, r'sha256:[a-f0-9]{64}')


def context(value):
    require(all(matches(value[k], r'[a-f0-9]{40}') for k in ('revision', 'tree'))
            and all(matches(value[k], r'[1-9][0-9]{0,19}') for k in ('run_id', 'run_attempt')),
            'invalid native build context')


def contract(assembly, producers, layers):
    shape(assembly, CONTEXT | {'job_id', 'origin', 'version', 'tools'})
    context(assembly)
    require(matches(assembly['job_id'], r'[1-9][0-9]{0,19}')
            and matches(assembly['origin'], r'https://github\.com/[A-Za-z0-9][A-Za-z0-9_-]{0,38}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}')
            and not assembly['origin'].endswith('.git')
            and matches(assembly['version'], r'(?:0|[1-9][0-9]{0,9})\.(?:0|[1-9][0-9]{0,9})\.(?:0|[1-9][0-9]{0,9})(?:-(?:alpha|beta|rc)\.[1-9][0-9]{0,3})?')
            and digest_id(assembly['tools']), 'invalid assembly identity')
    require(type(producers) is dict and 0 < len(producers) <= 2 and producers.keys() <= ARCHES,
            'invalid native platform inventory')
    shape(layers, producers.keys())
    jobs = {assembly['job_id']}
    digests = set()
    for arch, producer in producers.items():
        shape(producer, CONTEXT | {'architecture', 'job_id', 'materials', 'files'})
        context(producer)
        require(all(producer[k] == assembly[k] for k in CONTEXT) and producer['architecture'] == arch
                and matches(producer['job_id'], r'[1-9][0-9]{0,19}') and producer['job_id'] not in jobs,
                'mixed or invalid native producer identity')
        jobs.add(producer['job_id'])
        shape(producer['materials'], MATERIALS)
        require(all(digest_id(v) for v in producer['materials'].values()), 'invalid native material identity')
        LAYER['input_contract'](producer['files'], arch)
        layer = layers[arch]
        shape(layer, {'digest', 'diff_id', 'size'})
        require(digest_id(layer['digest']) and digest_id(layer['diff_id'])
                and type(layer['size']) is int and 0 < layer['size'] <= LAYER['LIMIT']
                and layer['digest'] not in digests, 'invalid or repeated native layer identity')
        digests.add(layer['digest'])


def blob_path(digest):
    require(digest_id(digest), 'invalid blob identity')
    return 'blobs/sha256/' + digest[7:]


def descriptor(media, data):
    return {'mediaType': media, 'digest': OCI['digest'](data), 'size': len(data)}


def image_config(assembly, arch, layer):
    return {'architecture': arch, 'os': 'linux', 'config': {
        'User': 'nobody', 'ExposedPorts': {'8080/tcp': {}},
        'Env': ['PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin',
                'CONFIG_DIR=/config', 'MEDIA_DIR=/media'],
        'Entrypoint': ['/podcairn'], 'WorkingDir': '/',
        'Labels': {'org.opencontainers.image.revision': assembly['revision'],
                   'org.opencontainers.image.version': assembly['version'],
                   'org.podcairn.decoder-source': 'same-run-native'}},
        'rootfs': {'type': 'layers', 'diff_ids': [layer['diff_id']]},
        'history': [{'created_by': 'Assemble fixed runtime files'}]}


def plan(assembly, producers, layers):
    """Derive the entire allowed metadata graph from external trusted identities."""
    contract(assembly, producers, layers)
    metadata = {'oci-layout': canonical({'imageLayoutVersion': '1.0.0'})}
    layer_paths = {}

    def add(media, value):
        data = canonical(value)
        desc = descriptor(media, data)
        name = blob_path(desc['digest'])
        require(name not in metadata or metadata[name] == data, 'conflicting OCI metadata identity')
        metadata[name] = data
        return desc

    images, attestations = [], []
    empty = {**add('application/vnd.oci.empty.v1+json', {}), 'data': 'e30='}
    predicate = assembly['origin'] + '/provenance/native-build/v1'
    for arch in sorted(producers):
        producer, layer = producers[arch], layers[arch]
        layer_desc = {'mediaType': OCI['LAYER'], 'digest': layer['digest'], 'size': layer['size']}
        layer_paths[blob_path(layer['digest'])] = arch
        cfg = add(OCI['CONFIG'], image_config(assembly, arch, layer))
        image = add(OCI['MANIFEST'], {'schemaVersion': 2, 'mediaType': OCI['MANIFEST'],
                                     'config': cfg, 'layers': [layer_desc]})
        images.append({**image, 'platform': {'architecture': arch, 'os': 'linux'}})
        # An explicit project-specific predicate, not a fabricated builder or
        # SLSA claim. The actual consumer must verify the separate receipts.
        statement = add('application/vnd.in-toto+json', {
            '_type': 'https://in-toto.io/Statement/v1',
            'subject': [{'name': 'podcairn', 'digest': {'sha256': image['digest'][7:]}}],
            'predicateType': predicate,
            'predicate': {'assembly': assembly, 'producer': producer, 'layer': layer}})
        attestation = add(OCI['MANIFEST'], {'schemaVersion': 2, 'mediaType': OCI['MANIFEST'],
                         'artifactType': 'application/vnd.docker.attestation.manifest.v1+json',
                         'subject': image, 'config': empty,
                         'layers': [{**statement, 'annotations': {'in-toto.io/predicate-type': predicate}}]})
        attestations.append({**attestation, 'platform': {'architecture': 'unknown', 'os': 'unknown'},
                             'annotations': {'vnd.docker.reference.digest': image['digest'],
                                             'vnd.docker.reference.type': 'attestation-manifest'}})
    inner = add(OCI['INDEX'], {'schemaVersion': 2, 'mediaType': OCI['INDEX'],
                              'manifests': images + attestations})
    metadata['index.json'] = canonical({'schemaVersion': 2, 'mediaType': OCI['INDEX'],
                                        'manifests': [{**inner, 'annotations': {
                                            'org.opencontainers.image.ref.name': 'candidate',
                                            'io.containerd.image.name': 'docker.io/library/podcairn:candidate'}}]})
    require(not metadata.keys() & layer_paths.keys(), 'OCI layer and metadata identity collision')
    return metadata, layer_paths, inner['digest']


def header(name, size):
    member = tarfile.TarInfo(name)
    if name in DIRECTORIES:
        member.type, member.mode = tarfile.DIRTYPE, 0o755
    else:
        member.mode = 0o644 if name == 'index.json' else 0o444
        member.size = size
    return member


def inventory(metadata, layer_paths, layers):
    sizes = {**{name: 0 for name in DIRECTORIES}, **{n: len(v) for n, v in metadata.items()},
             **{n: layers[a]['size'] for n, a in layer_paths.items()}}
    extent = sum(512 + ((v + 511) // 512) * 512 for v in sizes.values())
    extent = ((extent + 1024 + tarfile.RECORDSIZE - 1) // tarfile.RECORDSIZE) * tarfile.RECORDSIZE
    require(len(sizes) <= OCI['MEMBERS'] and extent <= LIMIT, 'oversize native OCI envelope')
    return sizes, extent


def archive_identity(stream, extent):
    stream.seek(0, os.SEEK_END)
    require(stream.tell() == extent, 'native OCI archive extent mismatch')
    stream.seek(0)
    digest = 'sha256:' + hashlib.file_digest(stream, 'sha256').hexdigest()
    stream.seek(0)
    return digest


def verify(stream, assembly, producers, layers, expected_index, expected_archive):
    """Verify actual archive bytes using independent expected identities.

    No paths from an archive are extracted. Canonical metadata byte comparison
    rejects alternate encodings, rehashed substitutions, and extra fields as
    well as ordinary corruption. Call only with a private immutable snapshot.
    """
    metadata, layer_paths, index = plan(assembly, producers, layers)
    sizes, extent = inventory(metadata, layer_paths, layers)
    require(index == expected_index and digest_id(expected_archive)
            and archive_identity(stream, extent) == expected_archive, 'native OCI external identity mismatch')
    seen = []
    with tarfile.open(fileobj=stream, mode='r:') as tar:
        for name, member in OCI['checked_members'](tar):
            require(name in sizes and member.size == sizes[name], 'unexpected native OCI member')
            seen.append(name)
            stream.seek(member.offset)
            require(stream.read(512) == header(name, sizes[name]).tobuf(tarfile.USTAR_FORMAT),
                    'noncanonical native OCI header')
            if name in DIRECTORIES:
                continue
            with tar.extractfile(member) as data:
                if name in metadata:
                    require(data.read() == metadata[name], 'native OCI metadata differs from expected graph')
                else:
                    arch = layer_paths[name]
                    layer = layers[arch]
                    require(LAYER['verify_layer'](data, producers[arch]['files'], arch,
                            layer['digest'], layer['diff_id']) == layer, 'native OCI layer receipt mismatch')
        require(seen == sorted(sizes), 'native OCI inventory or order mismatch')
    require(archive_identity(stream, extent) == expected_archive, 'native OCI archive changed during verification')
    return {'index': index, 'archive': expected_archive, 'size': extent}


def assemble(output_fd, assembly, producers, layers, streams):
    """Write a complete checked archive to a private, exclusive output directory."""
    metadata, layer_paths, index = plan(assembly, producers, layers)
    shape(streams, producers.keys())
    sizes, extent = inventory(metadata, layer_paths, layers)
    out = os.fstat(output_fd)
    require(stat.S_ISDIR(out.st_mode) and out.st_uid == os.geteuid()
            and stat.S_IMODE(out.st_mode) == 0o700, 'output must be a private directory')
    tmp = 'image-tmp-' + secrets.token_hex(16)
    fd = os.open(tmp, os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_CLOEXEC,
                 0o600, dir_fd=output_fd)
    try:
        with os.fdopen(fd, 'w+b') as stream:
            with tarfile.open(fileobj=stream, mode='w|', format=tarfile.USTAR_FORMAT) as tar:
                for name in sorted(sizes):
                    member = header(name, sizes[name])
                    if name in DIRECTORIES:
                        tar.addfile(member)
                    elif name in metadata:
                        tar.addfile(member, io.BytesIO(metadata[name]))
                    else:
                        layer = streams[layer_paths[name]]
                        layer.seek(0)
                        tar.addfile(member, layer)
                        require(not layer.read(1), 'native OCI layer grew during assembly')
            stream.flush()
            result = verify(stream, assembly, producers, layers, index, archive_identity(stream, extent))
            os.fchmod(stream.fileno(), 0o400)
            os.fsync(stream.fileno())
        os.link(tmp, OUTPUT, src_dir_fd=output_fd, dst_dir_fd=output_fd, follow_symlinks=False)
    finally:
        os.unlink(tmp, dir_fd=output_fd)
    os.fsync(output_fd)
    return result


def write_load_wrapper(layer, config, diff_id, destination, tag):
    """Wrap verified platform bytes for local Docker loading only."""
    require(matches(tag, r'podcairn:(?:candidate|qualification-[a-z0-9]{8})') and digest_id(diff_id),
            'invalid local Docker load identity')
    config_id = OCI['digest'](config)
    config_name = config_id[7:] + '.json'
    with gzip.GzipFile(fileobj=layer) as gz, tempfile.TemporaryFile() as raw:
        digest = hashlib.sha256()
        while block := gz.read(1024 * 1024):
            require(raw.tell() + len(block) <= LAYER['LIMIT'], 'oversize native load layer')
            digest.update(block)
            raw.write(block)
        require('sha256:' + digest.hexdigest() == diff_id, 'native load layer differs')
        size = raw.tell()
        raw.seek(0)
        with tarfile.open(destination, 'x:', format=tarfile.USTAR_FORMAT) as load:
            OCI['put'](load, config_name, config)
            entry = tarfile.TarInfo('layer-0.tar')
            entry.size = size
            load.addfile(entry, raw)
            OCI['put'](load, 'manifest.json', canonical([{
                'Config': config_name, 'RepoTags': [tag], 'Layers': ['layer-0.tar']}]))
    return config_id


def materialize_consumer(stream, assembly, producers, layers, expected_index,
                         expected_archive, target, arch, load_tag):
    """Prepare exact transfer blobs and a platform-specific Docker load tar.

    Use a new directory in a caller-owned private workspace. Verify a bounded
    private snapshot before writing anything, never extract archive paths,
    and keep the original OCI index and every content-addressed blob intact.
    This prepares inputs only; no runtime, transfer or admission is asserted.
    """
    metadata, paths, index = plan(assembly, producers, layers)
    _, extent = inventory(metadata, paths, layers)
    require(arch in producers and matches(load_tag, r'podcairn:qualification-[a-z0-9]{8}'),
            'invalid native consumer platform or tag')
    target = Path(target)
    parent = target.parent.lstat()
    require(stat.S_ISDIR(parent.st_mode) and parent.st_uid == os.geteuid()
            and stat.S_IMODE(parent.st_mode) == 0o700, 'consumer requires private workspace')
    # The source may change after verification; all subsequent reads use the
    # same private snapshot, bounded by the externally determined extent.
    with tempfile.TemporaryFile() as snapshot:
        stream.seek(0)
        remaining = extent
        while remaining:
            block = stream.read(min(1024 * 1024, remaining))
            require(block and len(block) <= remaining, 'truncated native consumer input')
            snapshot.write(block)
            remaining -= len(block)
        require(not stream.read(1), 'oversize native consumer input')
        receipt = verify(snapshot, assembly, producers, layers, expected_index, expected_archive)
        config = canonical(image_config(assembly, arch, layers[arch]))
        target.mkdir(mode=0o700)
        try:
            layout = target / 'layout'
            layout.mkdir(mode=0o700)
            (layout / 'blobs').mkdir(mode=0o700)
            (layout / 'blobs/sha256').mkdir(mode=0o700)
            with tarfile.open(fileobj=snapshot, mode='r:') as tar:
                for name, payload in metadata.items():
                    with (layout / name).open('xb') as out:
                        out.write(payload)
                for name in paths:
                    with tar.extractfile(name) as source, (layout / name).open('xb') as out:
                        shutil.copyfileobj(source, out, length=1024 * 1024)
                # Docker's legacy load wrapper contains the verified config
                # bytes and the original uncompressed layer. Do not repack
                # the root filesystem or use the Docker wrapper for transfer.
                path = blob_path(layers[arch]['digest'])
                with tar.extractfile(path) as source:
                    config_id = write_load_wrapper(source, config, layers[arch]['diff_id'],
                                                   target/'load.tar', load_tag)
        except BaseException:
            shutil.rmtree(target)
            raise
    return {**receipt, 'architecture': arch, 'config': config_id}
