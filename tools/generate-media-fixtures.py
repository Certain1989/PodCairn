#!/usr/bin/env python3
"""Generate exclusively synthetic media with FFmpeg; never read external inputs.

Qualified generator version: FFmpeg 7.1.5. The committed fixtures are a stable
regression corpus; another FFmpeg version may encode different bytes.
"""
import binascii
import pathlib
import shutil
import struct
import subprocess
import sys
import tempfile
import zlib

OUT = pathlib.Path(__file__).resolve().parents[1] / "pkg/podcairn/testdata/media"


def run(*args):
    subprocess.run(["ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y", *map(str, args)], check=True, timeout=30)


def syncsafe(n):
    return bytes((n >> shift) & 127 for shift in (21, 14, 7, 0))


def frame(name, payload, version=4, flags=b"\0\0"):
    size = syncsafe(len(payload)) if version == 4 else len(payload).to_bytes(3 if version == 2 else 4, "big")
    return name.encode("ascii") + size + (flags if version != 2 else b"") + payload


def tag(payload, version=4, flags=0):
    h = b"ID3" + bytes([version, 0, flags]) + syncsafe(len(payload))
    return h + payload + (b"3DI" + h[3:] if version == 4 and flags & 16 else b"")


def png_chunk(kind, data):
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", binascii.crc32(kind + data))


def picture(with_metadata=True):
    # A 16x16 RGB checkerboard with a synthetic ancillary metadata sentinel.
    raw = b"".join(b"\0" + b"".join(bytes([40, 90, 180]) if (x // 4 + y // 4) % 2 else bytes([200, 120, 30]) for x in range(16)) for y in range(16))
    return b"\x89PNG\r\n\x1a\n" + png_chunk(b"IHDR", struct.pack(">IIBBBBB", 16, 16, 8, 2, 0, 0, 0)) + (png_chunk(b"tEXt", b"Comment\0SyntheticArtworkCredential123") if with_metadata else b"") + png_chunk(b"IDAT", zlib.compress(raw)) + png_chunk(b"IEND", b"")


def chapters(version=4):
    result = b""
    for i, title in enumerate(("First chapter", "Second chapter")):
        nested = frame("TIT2", b"\0" + title.encode(), version)
        result += frame("CHAP", f"private-element-{i}".encode() + b"\0" + struct.pack(">IIII", i * 1500, (i + 1) * 1500, 0xFFFFFFFF, 0xFFFFFFFF) + nested, version)
    return result + frame("CTOC", b"private-toc\0\x03\x02private-element-0\0private-element-1\0", version)


# These are the outputs owned by this generator. The intentionally truncated
# control, encoded supplemental inputs, raster and correction files have
# separate qualification oracles; never decode them as standalone audio.
GENERATED_AUDIO = (
    "aac.m4a", "alac.m4a", "audio.flac", "audio.m4b", "audio.mp4", "audio.opus",
    "chapters-cover.m4b", "chapters-v3.mp3", "chapters-v4.mp3", "chapters.m4b",
    "extended-v3.mp3", "footer-v4.mp3", "picture-v2.mp3", "plain.mp3",
    "unsafe-cover.m4b", "vorbis.ogg",
)


def verify_generated_audio(directory):
    for name in GENERATED_AUDIO:
        path = directory / name
        if not path.is_file():
            raise FileNotFoundError(path)
        subprocess.run(["ffmpeg", "-hide_banner", "-loglevel", "error", "-xerror", "-nostdin", "-i", str(path), "-map", "0:a:0", "-f", "null", "-"], check=True, timeout=30)


def main():
    version = subprocess.check_output(["ffmpeg", "-version"], text=True).splitlines()[0]
    print(version)
    if "version 7.1.5" not in version and "--allow-other-version" not in sys.argv:
        raise SystemExit("Use FFmpeg 7.1.5 or explicitly allow another test encoder")
    OUT.mkdir(parents=True, exist_ok=True)
    source = ("-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=3", "-map_metadata", "-1")
    with tempfile.TemporaryDirectory() as tmp:
        bare = pathlib.Path(tmp) / "bare.mp3"
        run(*source, "-c:a", "libmp3lame", "-q:a", "4", "-id3v2_version", "0", "-write_id3v1", "0", bare)
        audio = bare.read_bytes()
    if audio[:3] == b"ID3":
        raise SystemExit("expected raw MPEG audio")
    (OUT / "plain.mp3").write_bytes(audio)
    img = picture()
    for ver in (3, 4):
        art = frame("APIC", b"\0image/png\0\x03Cover\0" + img, ver)
        combined = frame("TIT2", b"\0Synthetic title", ver) + art + chapters(ver)
        (OUT / f"chapters-v{ver}.mp3").write_bytes(tag(combined, ver) + audio)
    pic = frame("PIC", b"\0PNG\x03Cover\0" + img, 2)
    (OUT / "picture-v2.mp3").write_bytes(tag(frame("TT2", b"\0Synthetic title", 2) + pic, 2) + audio)
    ext3 = struct.pack(">IHI", 6, 0, 8)
    (OUT / "extended-v3.mp3").write_bytes(tag(ext3 + frame("TIT2", b"\0Synthetic title", 3) + bytes(8), 3, 64) + audio)
    ext4 = syncsafe(6) + b"\x01\x00"
    (OUT / "footer-v4.mp3").write_bytes(tag(ext4 + frame("TIT2", b"\x03Synthetic title"), 4, 80) + audio)
    (OUT / "truncated.mp3").write_bytes(audio[:-1])
    for name, args in [
        ("aac.m4a", ("-c:a", "aac", "-b:a", "64k")),
        ("alac.m4a", ("-c:a", "alac")),
        ("audio.mp4", ("-c:a", "aac", "-b:a", "64k")),
        ("audio.flac", ("-c:a", "flac")),
        ("vorbis.ogg", ("-c:a", "libvorbis", "-q:a", "3")),
        ("audio.opus", ("-c:a", "libopus", "-b:a", "64k")),
    ]:
        run(*source, *args, "-metadata", "title=Synthetic tone", OUT / name)
    shutil.copyfile(OUT / "aac.m4a", OUT / "audio.m4b")
    with tempfile.TemporaryDirectory() as tmp:
        metadata = pathlib.Path(tmp) / "chapters.txt"
        metadata.write_text(";FFMETADATA1\ntitle=Synthetic tone\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=1500\ntitle=First chapter\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=1500\nEND=3000\ntitle=Second chapter\n", encoding="utf-8")
        run("-i", OUT / "aac.m4a", "-f", "ffmetadata", "-i", metadata, "-map", "0:a:0", "-map_metadata", "1", "-map_chapters", "1", "-c:a", "copy", OUT / "chapters.m4b")
    with tempfile.TemporaryDirectory() as tmp:
        for name, with_metadata in [("chapters-cover.m4b", False), ("unsafe-cover.m4b", True)]:
            cover = pathlib.Path(tmp) / "cover.png"
            cover.write_bytes(picture(with_metadata))
            run("-i", OUT / "chapters.m4b", "-i", cover, "-map", "0:a:0", "-map", "1:v:0", "-map_metadata", "0", "-map_chapters", "0", "-c:a", "copy", "-c:v", "copy", "-disposition:v:0", "attached_pic", OUT / name)
    verify_generated_audio(OUT)


if __name__ == "__main__":
    main()
