#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""One exact source-security artifact contract for producer and release admission."""
import hashlib
from pathlib import Path
import runpy
import stat
import sys

HERE = Path(__file__).resolve().parent
RUNTIME_LIMITS = {
    'native-runtime-source.tar': 321 * 1024 * 1024,
    'native-advisories.json': runpy.run_path(str(HERE / 'native-security.py'))['ADVISORY_LIMIT'],
    'native-source-record.json': 128 * 1024,
}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def specification():
    verifier = runpy.run_path(str(HERE / 'verify-artifacts.py'))
    pins = verifier['SOURCE']
    notices = verifier['native_notice_pins']()
    return {
        **{f'runtime/{name}': (cap, None) for name, cap in RUNTIME_LIMITS.items()},
        **{f'ffmpeg-inputs/{name}': (64 * 1024 * 1024 if name.endswith('.tar.xz') else 1024 * 1024, digest)
           for name, digest in pins.items()},
        **{f'ffmpeg-inputs/native-notices/{name}': (128 * 1024, digest)
           for name, digest in notices.items()},
    }


def destinations(runtime, inputs, spec):
    roots = {'runtime': runtime, 'ffmpeg-inputs': inputs}
    return {name: (cap, roots[name.split('/', 1)[0]] / name.split('/', 1)[1])
            for name, (cap, _) in spec.items()}


def verify_tree(runtime, inputs, spec):
    for prefix, root in (('runtime', runtime), ('ffmpeg-inputs', inputs)):
        expected = {name.removeprefix(prefix + '/'): (cap, pin)
                    for name, (cap, pin) in spec.items() if name.startswith(prefix + '/')}
        require(root.is_dir() and not root.is_symlink(), 'invalid source artifact directory')
        dirs = {parent.as_posix() for name in expected for parent in Path(name).parents if parent != Path('.')}
        actual = set()
        for path in root.rglob('*'):
            name = path.relative_to(root).as_posix()
            info = path.lstat()
            if stat.S_ISDIR(info.st_mode):
                require(name in dirs, 'unexpected source artifact directory')
                continue
            require(name in expected and stat.S_ISREG(info.st_mode) and info.st_nlink == 1,
                    'unexpected, linked or nonregular source artifact file')
            cap, pin = expected[name]
            require(0 < info.st_size <= cap, 'invalid source artifact member size')
            if pin is not None:
                with path.open('rb') as raw:
                    require(hashlib.file_digest(raw, 'sha256').hexdigest() == pin,
                            'pinned source artifact member digest mismatch')
            actual.add(name)
        require(actual == expected.keys(), 'incomplete source artifact inventory')


if __name__ == '__main__':
    try:
        if len(sys.argv) != 2:
            raise ValueError('expected one source artifact root')
        root = Path(sys.argv[1])
        require(root.is_dir() and not root.is_symlink() and
                {p.name for p in root.iterdir()} == {'runtime', 'ffmpeg-inputs'},
                'unexpected source artifact root inventory')
        verify_tree(root / 'runtime', root / 'ffmpeg-inputs', specification())
    except (OSError, ValueError, KeyError) as error:
        raise SystemExit(f'Source artifact contract refused ({type(error).__name__})') from None
