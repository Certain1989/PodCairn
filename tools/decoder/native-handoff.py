#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Shared bounded file, identity and JSON helpers for native evidence consumers."""
import hashlib
import importlib.util
import json
from pathlib import Path
import re
import stat

HERE = Path(__file__).resolve().parent


def module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result


oci = module('oci', HERE.parent / 'inspect-oci.py')
ARCHES = ('amd64', 'arm64')


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def file_bytes(path, limit):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and 0 < info.st_size <= limit,
            'missing, linked or oversized producer file')
    return path.read_bytes()


def hash_file(path, limit):
    return hashlib.sha256(file_bytes(path, limit)).hexdigest()


def canonical(value):
    return json.dumps(value, separators=(',', ':'), sort_keys=True).encode()


def context(revision, run, attempt):
    require(re.fullmatch(r'[a-f0-9]{40}', revision) and re.fullmatch(r'[1-9][0-9]{0,19}', run)
            and re.fullmatch(r'[1-9][0-9]{0,8}', attempt), 'invalid native producer identity')
