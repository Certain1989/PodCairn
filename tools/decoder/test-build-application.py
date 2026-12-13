#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Exercise loaded-image builds with fake Docker, including an occupied tag."""
import json
import os
from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "tools/decoder/build-application.sh"
REV = "a" * 40
IMAGE = "ghcr.io/Certain1989/podcairn-decoder@sha256:" + "b" * 64


def run_case(occupied):
    with tempfile.TemporaryDirectory() as td:
        root = Path(td)
        bindir = root / "bin"
        bindir.mkdir()
        log = root / "docker.log"
        docker = bindir / "docker"
        docker.write_text("""#!/bin/sh
printf '%s\\n' "$*" >> LOGPATH
case "$1 $2 $3" in
  'image inspect --format')
    case $4 in
      '{{.Os}}/{{.Architecture}}') echo linux/amd64;;
      '{{.Id}}') echo sha256:component;;
      '{{.Config.User}}') echo nobody;;
      '{{index .Config.Labels "org.opencontainers.image.revision"}}') echo "$EXPECTED_REV";;
      '{{index .Config.Labels "org.opencontainers.image.version"}}') echo 1.1.0;;
      '{{index .Config.Labels "org.podcairn.decoder-component"}}') echo "$EXPECTED_IMAGE";;
      *) exit 20;;
    esac;;
  'image save --platform') printf archive;;
  'buildx build --builder') printf '#1 x PODCAIRN_BUILDER_FINGERPRINT x86_64 %064d\\n' 0;;
  'buildx create --name') exit 0;;
  create?*) echo fake-container;;
  cp?*) printf decoder > "$3";;
esac
exit 0
""".replace("LOGPATH", str(log)))
        docker.chmod(0o755)
        git = bindir / "git"
        git.write_text(f"""#!/bin/sh
case "$*" in 'rev-parse HEAD') echo {REV};; 'status --porcelain --untracked-files=all --ignored') exit 0;; *) exit 0;; esac
""")
        git.chmod(0o755)
        py = bindir / "python3"
        py.write_text("""#!/bin/sh
case "$2 $3" in
  'tools/decoder/component-consumer.py resolve')
    printf '{"image":"%s","manifest_sha256":"%064d"}\\n' "$EXPECTED_IMAGE" 0;;
  'tools/decoder/component-consumer.py stage-rootfs')
    mkdir -p "$5"; printf decoder > "$5/podcairn-ffmpeg";;
  *) exit 0;;
esac
""")
        py.chmod(0o755)
        env = dict(os.environ, PATH=f"{bindir}:{os.environ['PATH']}", DOCKER_LOG=str(log),
                   EXPECTED_REV=REV, EXPECTED_IMAGE=IMAGE)
        if occupied:
            env["LOCAL_TAG_EXISTS"] = "1"
        proc = subprocess.run(["bash", str(SCRIPT), "amd64", "--load", "", "",
                               "podcairn:test"], cwd=ROOT, env=env, text=True,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if proc.returncode:
            raise AssertionError(proc.stderr + proc.stdout)
        commands = log.read_text()
        if "buildx build" not in commands or "--tag podcairn:test --load" not in commands:
            raise AssertionError("local tag did not receive a fresh build")
        if occupied and "existing local application image" in proc.stdout.lower():
            raise AssertionError("occupied tag was reused")


def main():
    shell = SCRIPT.read_text()
    if r'\"org.' in shell or 'existing_image' in shell:
        raise SystemExit("invalid Docker template quoting or mutable-tag reuse remains")
    for occupied in (False, True):
        run_case(occupied)


if __name__ == "__main__":
    main()
