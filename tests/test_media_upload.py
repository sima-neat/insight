import io
import os
import shutil
import subprocess
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest import mock

os.environ.setdefault("NEAT_METRICS_ZMQ_ENDPOINT", "tcp://127.0.0.1:55580")

from neat_insight import app as app_module

FFMPEG_AVAILABLE = shutil.which("ffmpeg") is not None and shutil.which("ffprobe") is not None
if not FFMPEG_AVAILABLE and os.environ.get("NEAT_INSIGHT_REQUIRE_FFMPEG_TESTS") == "1":
    raise RuntimeError("NEAT_INSIGHT_REQUIRE_FFMPEG_TESTS=1 but ffmpeg/ffprobe is not on PATH")

BROKEN = b"not a video\n"


@unittest.skipUnless(FFMPEG_AVAILABLE, "ffmpeg/ffprobe not installed")
class MediaUploadTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        with tempfile.TemporaryDirectory() as tmp:
            clip = Path(tmp) / "clip.mp4"
            subprocess.run(
                ["ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=10",
                 "-c:v", "libx264", "-pix_fmt", "yuv420p", str(clip)],
                check=True,
            )
            cls.good = clip.read_bytes()

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.media_dir = Path(tmp.name) / "media"
        self.media_dir.mkdir()
        for name, value in {
            "MEDIA_DIR": self.media_dir,
            "RENDITIONS_INDEX_FILE": Path(tmp.name) / "renditions.json",
        }.items():
            patcher = mock.patch.object(app_module, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        self.client = app_module.app.test_client()

    def upload(self, name, content):
        response = self.client.post("/api/upload/media", data={"file": (io.BytesIO(content), name)})
        self.assertEqual(response.status_code, 200)
        return response.get_data(as_text=True).splitlines()

    def upload_zip(self, files):
        archive = io.BytesIO()
        with zipfile.ZipFile(archive, "w") as zip_file:
            for name, content in files.items():
                zip_file.writestr(name, content)
        return self.upload("clips.zip", archive.getvalue())

    def streamable(self):
        """Paths offered as streamable; the tree and the flat list must agree."""
        def walk(nodes):
            for node in nodes:
                if node["type"] == "folder":
                    yield from walk(node["children"])
                elif node["streamable"]:
                    yield node["path"]

        listed = self.client.get("/api/mediasrc/videos").get_json()
        self.assertEqual(sorted(walk(self.client.get("/api/media-files").get_json())), listed)
        return listed

    def test_good_upload_ends_with_success(self):
        self.assertEqual(self.upload("good.mp4", self.good)[-1], "Upload complete.")
        self.assertEqual(self.streamable(), ["good.mp4"])

    def test_upload_without_mp4_ends_with_success(self):
        self.assertEqual(self.upload("notes.txt", b"x")[-1], "Upload complete.")

    def test_broken_upload_ends_with_failure_and_is_kept_but_not_streamable(self):
        lines = self.upload("bad.mp4", BROKEN)
        self.assertEqual(lines[-1], "Upload failed: FFmpeg could not convert 1/1 MP4 file(s): bad.mp4")
        self.assertNotIn("Upload complete.", lines)
        self.assertEqual((self.media_dir / "bad.mp4").read_bytes(), BROKEN)
        self.assertEqual(self.streamable(), [])

    def test_uploading_a_good_file_over_a_broken_one_makes_it_streamable(self):
        self.upload("clip.mp4", BROKEN)
        self.assertEqual(self.upload("clip.mp4", self.good)[-1], "Upload complete.")
        self.assertEqual(self.streamable(), ["clip.mp4"])

    def test_archive_failure_names_only_the_broken_files(self):
        lines = self.upload_zip({"good.mp4": self.good, "cam/bad.mp4": BROKEN})
        self.assertEqual(lines[-1], "Upload failed: FFmpeg could not convert 1/2 MP4 file(s): clips/cam/bad.mp4")
        self.assertEqual(self.streamable(), ["clips/good.mp4"])

    def test_archive_metadata_is_not_converted(self):
        lines = self.upload_zip({"good.mp4": self.good, "__MACOSX/._good.mp4": BROKEN, ".hidden.mp4": BROKEN})
        self.assertEqual(lines[-1], "Upload complete.")
        self.assertIn("Preparing file 1/1: clips/good.mp4", lines)

    def test_readable_file_stays_streamable_when_the_conversion_fails(self):
        real_popen = subprocess.Popen

        def failing_ffmpeg(cmd, *args, **kwargs):
            return real_popen(["false"] if cmd[0] == "ffmpeg" else cmd, *args, **kwargs)

        with mock.patch.object(app_module.subprocess, "Popen", side_effect=failing_ffmpeg):
            lines = self.upload("good.mp4", self.good)
        self.assertTrue(lines[-1].startswith("Upload failed: "), lines[-1])
        self.assertEqual(self.streamable(), ["good.mp4"])

    def test_a_probe_that_could_not_run_does_not_hide_the_file(self):
        (self.media_dir / "clip.mp4").write_bytes(BROKEN)
        with mock.patch.object(app_module.renditions.shutil, "which", return_value=None):
            app_module.renditions.source_infos(app_module.RENDITIONS_INDEX_FILE, self.media_dir, ["clip.mp4"])
        self.assertEqual(self.streamable(), ["clip.mp4"])

    def test_codec_error_suggests_installing_ffmpeg_only_without_ffprobe(self):
        self.assertNotIn("Install FFmpeg", app_module._codec_detection_error("bad.mp4"))
        with mock.patch.object(app_module.shutil, "which", return_value=None):
            self.assertIn("Install FFmpeg", app_module._codec_detection_error("bad.mp4"))


if __name__ == "__main__":
    unittest.main()
