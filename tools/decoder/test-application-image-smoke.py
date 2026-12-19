#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Exercise the shared image-matrix status and immutability gates offline."""
import os
from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "tools/decoder/application-image-smoke.sh"


def main():
    with tempfile.TemporaryDirectory() as td:
        root = Path(td)
        fixtures = root / "fixtures"
        (fixtures / "positive").mkdir(parents=True)
        (fixtures / "negative").mkdir()
        (fixtures / "positive/episode.mp3").write_bytes(b"synthetic canary")
        (fixtures / "positive/valid.m4a").write_bytes(b"synthetic positive")
        (fixtures / "negative/bad.m4a").write_bytes(b"synthetic negative")
        bindir = root / "bin"
        bindir.mkdir()
        docker = bindir / "docker"
        docker.write_text("""#!/bin/sh
fixture=
for arg do
  case $arg in type=bind,src=*,dst=/fixture,readonly) fixture=${arg#type=bind,src=} ; fixture=${fixture%,dst=/fixture,readonly};; esac
done
case ${MUTATE_FIXTURE:-} in
  "$(basename "${fixture:-}")") printf x >> "$fixture"; exit 1;;
esac
case ${fixture:-} in */negative/*) exit 183;; esac
exit 0
""")
        docker.chmod(0o755)
        env = dict(os.environ, PATH=f"{bindir}:{os.environ['PATH']}")
        good = subprocess.run(["bash", str(SCRIPT), "podcairn:test", str(fixtures)], env=env)
        if good.returncode:
            raise SystemExit("valid positive/negative matrix was not accepted")
        env["MUTATE_FIXTURE"] = "bad.m4a"
        changed = subprocess.run(["bash", str(SCRIPT), "podcairn:test", str(fixtures)], env=env,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if changed.returncode == 0:
            raise SystemExit("fixture mutation was accepted as an expected decoder refusal")


if __name__ == "__main__":
    main()
