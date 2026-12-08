#!/usr/bin/env python3
"""Check the generator's owned-output boundary without requiring an encoder."""
import importlib.util
import pathlib
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("media_fixtures", pathlib.Path(__file__).with_name("generate-media-fixtures.py"))
fixtures = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixtures)


class GeneratorTests(unittest.TestCase):
    def test_verify_only_complete_generated_audio(self):
        expected = {
            "plain.mp3", "chapters-v3.mp3", "chapters-v4.mp3", "picture-v2.mp3",
            "extended-v3.mp3", "footer-v4.mp3", "aac.m4a", "alac.m4a", "audio.mp4",
            "audio.flac", "vorbis.ogg", "audio.opus", "audio.m4b", "chapters.m4b",
            "chapters-cover.m4b", "unsafe-cover.m4b",
        }
        supplemental = {"truncated.mp3", "hybrid.wvc.b64", "speech.awb.b64", "ordinary-artwork.png.b64", "other.mp3"}
        with tempfile.TemporaryDirectory() as tmp:
            directory = pathlib.Path(tmp)
            for name in expected | supplemental:
                (directory / name).write_bytes(b"synthetic command-selection fixture")
            with patch.object(fixtures.subprocess, "run") as run:
                fixtures.verify_generated_audio(directory)
                self.assertEqual(run.call_count, len(expected))
                self.assertEqual({pathlib.Path(call.args[0][7]).name for call in run.call_args_list}, expected)
                for call in run.call_args_list:
                    self.assertIn("-xerror", call.args[0])
                    self.assertTrue(call.kwargs["check"])
                    self.assertEqual(call.kwargs["timeout"], 30)
            (directory / "plain.mp3").unlink()
            with patch.object(fixtures.subprocess, "run"), self.assertRaises(FileNotFoundError):
                fixtures.verify_generated_audio(directory)


if __name__ == "__main__":
    unittest.main()
