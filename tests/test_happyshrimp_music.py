import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch
from urllib.error import HTTPError

sys.path.insert(0, str(Path(__file__).resolve().parents[1] /
                       "manager/agent/worker-skills/happyshrimp-music/scripts"))
import music


class HappyShrimpTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.state = self.root / "scratch/v1.json"
        self.output = self.root / "out"
        self.common = ["--state", str(self.state), "--output", str(self.output), "--wait", "0"]
        self.env = {"HAPPYSHRIMP_BASE_URL": "https://ws-test.cn-beijing.maas.aliyuncs.com/api/v1",
                    "HAPPYSHRIMP_API_KEY": "test-only"}
        env = patch.dict(music.os.environ, self.env)
        env.start()
        self.addCleanup(env.stop)

    def args(self, *extra):
        return music.parse(self.common + list(extra))

    def test_prompt_and_edit(self):
        args = self.args("--prompt", "配乐", "--seconds", "600", "--instrumental")
        data = music.payload(args)
        self.assertEqual(data["model"], "happyshrimp-2.0")
        self.assertIn("600秒", data["input"]["prompt"])
        self.assertNotIn("ref_audios", data["input"])
        track = self.root / "first.mp3"
        track.write_bytes(b"ID3" + bytes(350000))
        lyrics = self.root / "lyrics"
        lyrics.write_text("[Verse]\n雨停了")
        args = self.args("--prompt", "换鼓点", "--ref", str(track), "--edit", "10.5", "25",
                         "--lyrics", str(lyrics), "--title", "雨天")
        content = music.payload(args)["input"]
        self.assertIn("第10.5秒至第25秒", content["prompt"])
        self.assertEqual(content["lyrics"], lyrics.read_text())
        self.assertTrue(content["ref_audios"][0]["url"].startswith("data:audio/mpeg;base64,"))
        self.assertEqual(list(content["ref_audios"][0]), ["url"])

    def test_invalid_settings_never_submit(self):
        with patch.object(music.opener, "open") as request:
            for params in (["--seconds", "601"], ["--seconds", "9"], ["--edit", "10", "20"],
                           ["--ref", "https://example.com/song.mp3", "--edit", "25", "10"],
                           ["--ref", "https://example.com"] * 4, ["--title", "a" * 51]):
                with self.assertRaises(ValueError):
                    music.run(self.args("--prompt", "music", *params))
            with patch.dict(music.os.environ, {"HAPPYSHRIMP_BASE_URL": "https://example.com"}):
                with self.assertRaises(ValueError):
                    music.run(self.args("--prompt", "music"))
            request.assert_not_called()

    def test_resume_and_partial_download(self):
        calls = []
        def serve(req, timeout):
            calls.append(req)
            if req.get_method() == "POST":
                self.assertEqual(req.get_header("X-dashscope-async"), "enable")
                self.assertEqual(req.get_header("Authorization"), "Bearer test-only")
                return io.BytesIO(b'{"output":{"task_id":"abc"}}')
            if req.full_url.endswith("/tasks/abc"):
                status = "RUNNING" if len(calls) == 2 else "SUCCEEDED"
                return io.BytesIO(json.dumps({"output": {"task_status": status,
                    "audio_url": "https://example.com/preview", "raw_audio_url": "https://example.com/master"},
                    "usage": {"output_audio_duration": 60.2}}).encode())
            self.assertIsNone(req.get_header("Authorization"))
            raw = b"ID3test" if req.full_url.endswith("preview") else b"RIFF0000WAVE"
            response = io.BytesIO(b"<html>" if len(calls) == 5 else raw)
            response.headers = {}
            return response

        with patch.object(music.opener, "open", side_effect=serve):
            self.assertEqual(music.run(self.args("--prompt", "compose")), 2)
            with self.assertRaises(FileExistsError):
                music.run(self.args("--prompt", "compose"))
            self.assertNotIn("test-only", self.state.read_text())
            with self.assertRaisesRegex(ValueError, "format"):
                music.run(self.args("--resume"))
            self.assertFalse((self.output / "music-abc.wav").exists())
            self.assertEqual(music.run(self.args("--resume")), 0)
            self.assertEqual([r.get_method() for r in calls].count("POST"), 1)
            self.assertEqual(sum(r.full_url.endswith("preview") for r in calls), 1)
            self.assertEqual((self.output / "music-abc.wav").read_bytes(), b"RIFF0000WAVE")

    def test_access_denied(self):
        err = HTTPError("url", 403, "", {}, io.BytesIO(b'{"code":"AccessDenied.Unpurchased"}'))
        with patch.object(music.opener, "open", side_effect=err):
            with self.assertRaisesRegex(ValueError, "403 AccessDenied.Unpurchased"):
                music.run(self.args("--prompt", "compose"))

    def test_failed_job(self):
        with patch.object(music, "api", side_effect=[{"output": {"task_id": "abc"}},
                {"output": {"task_status": "FAILED", "code": "InvalidParameter"}}]):
            with self.assertRaisesRegex(ValueError, "FAILED: InvalidParameter"):
                music.run(self.args("--prompt", "compose"))
        self.assertFalse(self.output.exists())


if __name__ == "__main__":
    unittest.main()
