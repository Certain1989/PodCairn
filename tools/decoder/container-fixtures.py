#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Prepare only tracked synthetic media for native container qualification."""
import base64
from pathlib import Path
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2] / "pkg/podcairn/testdata"


def corrupt(data, suffix):
    """Keep outer framing of a known AAC fixture, damage the actual payload."""
    data = bytearray(data)
    off = 0
    if suffix == ".m4a":
        found = 0
        while off < len(data):
            n = int.from_bytes(data[off:off + 4], "big")
            if n < 8 or off + n > len(data):
                raise ValueError("unexpected synthetic MP4 fixture extent")
            if data[off + 4:off + 8] == b"mdat":
                data[off + 8:off + n] = bytes(n - 8)
                found += 1
            off += n
        if found != 1:
            raise ValueError("unexpected synthetic MP4 fixture payload")
    elif suffix == ".aac":
        while off < len(data):
            if off + 7 > len(data) or data[off] != 255 or data[off + 1] & 0xF1 != 0xF1:
                raise ValueError("unexpected synthetic ADTS fixture header")
            n = ((data[off + 3] & 3) << 11) | (data[off + 4] << 3) | (data[off + 5] >> 5)
            if n <= 7 or off + n > len(data):
                raise ValueError("unexpected synthetic ADTS fixture extent")
            data[off + 7:off + n] = bytes(n - 7)
            off += n
    else:
        raise ValueError("unexpected synthetic media type")
    return bytes(data)


def prepare(out):
    out.mkdir()
    positive, negative = out / "positive", out / "negative"
    positive.mkdir()
    negative.mkdir()
    shutil.copyfile(ROOT / "episode.mp3", positive / "episode.mp3")
    for path in sorted((ROOT / "media").iterdir()):
        if path.suffix in {".aac", ".m4a", ".m4b", ".mp4", ".flac", ".opus", ".ogg", ".mp3"} and path.name != "truncated.mp3":
            shutil.copyfile(path, positive / path.name)
    for name in ("speech.amr", "speech.awb"):
        (positive / name).write_bytes(base64.b64decode((ROOT / "media" / (name + ".b64")).read_bytes()))
    # Independent host tool creates the ADTS variant; do not assume there is
    # a checked-in raw AAC file. Verify the source and both negative controls.
    subprocess.run(["ffmpeg", "-nostdin", "-v", "error", "-i", str(positive / "aac.m4a"),
                    "-map", "0:a:0", "-c:a", "copy", "-f", "adts", str(positive / "audio.aac")], check=True)
    for name in ("aac.m4a", "audio.aac"):
        path = positive / name
        bad = negative / name
        bad.write_bytes(corrupt(path.read_bytes(), path.suffix))
        oracle = ["ffmpeg", "-nostdin", "-v", "error", "-xerror", "-i"]
        subprocess.run(oracle + [str(path), "-f", "null", "-"], check=True)
        if subprocess.run(oracle + [str(bad), "-f", "null", "-"], stdout=subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL).returncode == 0:
            raise ValueError("negative AAC fixture was independently decodable")
    (negative / "playlist.m3u8").write_bytes(b"#EXTM3U\n#EXTINF:2,\nhttp://example.invalid/audio.aac\n")
    (negative / "concat.ffconcat").write_bytes(b"ffconcat version 1.0\nfile audio.aac\n")


if __name__ == "__main__":
    prepare(Path(sys.argv[1]))
