import base64
from hashlib import sha256
import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))

from mcp_local_files import compact_result


class MCPLocalFileTests(unittest.TestCase):
    def setUp(self):
        self.image = b"x" * 453315
        self.encoded = base64.b64encode(self.image).decode("ascii")
        self.result = {"id": 17, "jsonrpc": "2.0", "result": {
            "content": [{"type": "text", "text": "Screenshot captured"},
                        {"type": "image", "mimeType": "image/png", "data": self.encoded}],
            "structuredContent": {"matched": True},
        }}
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.scratch = Path(directory.name).resolve()

    def test_replaces_large_image_with_file_reference_before_inference(self):
        compact = compact_result(self.result, self.scratch)
        content = compact["result"]["content"]
        self.assertEqual(compact["id"], 17)
        self.assertEqual(compact["result"]["structuredContent"], {"matched": True})
        self.assertEqual(content[0], self.result["result"]["content"][0])
        reference = json.loads(content[1]["text"])["localFile"]
        file = Path(reference["path"])
        self.assertTrue(file.is_relative_to(self.scratch))
        self.assertEqual(file.read_bytes(), self.image)
        self.assertEqual(reference["sha256"], sha256(self.image).hexdigest())
        self.assertEqual(reference["size"], len(self.image))
        self.assertNotIn("artifactId", reference)
        self.assertNotIn(self.encoded, json.dumps(compact))
        self.assertEqual(self.result["result"]["content"][1]["data"], self.encoded)

    def test_small_results_and_rpc_errors_keep_their_original_content(self):
        small = {"result": {"content": [{"type": "image", "mimeType": "image/png", "data": "eA=="}]}}
        error = {"result": {"isError": True, "content": [{"type": "text", "text": "Denied"}]}}
        for original in (small, error, {"id": 17, "error": {"code": -32000}}):
            self.assertIs(compact_result(original, self.scratch), original)
        self.assertIs(compact_result(self.result, None), self.result)
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_failed_tool_keeps_error_and_stages_its_large_attachment(self):
        original = {"result": {**self.result["result"], "isError": True}}
        compact = compact_result(original, self.scratch)["result"]
        self.assertTrue(compact["isError"])
        reference = json.loads(compact["content"][1]["text"])["localFile"]
        self.assertEqual(Path(reference["path"]).read_bytes(), self.image)

    def test_replaced_scratch_directory_does_not_write_to_the_target(self):
        target = self.scratch / "outside"
        target.mkdir()
        alias = self.scratch / "scratch"
        alias.symlink_to(target)
        compact = compact_result(self.result, alias)
        self.assertTrue(compact["result"]["isError"])
        self.assertEqual(list(target.iterdir()), [])

    def test_storage_failure_does_not_leak_image_or_claim_tool_did_not_run(self):
        with patch("mcp_local_files.stage_file", side_effect=OSError("private URL")):
            compact = compact_result(self.result, self.scratch)
        self.assertTrue(compact["result"]["isError"])
        result = json.loads(compact["result"]["content"][0]["text"])
        self.assertEqual(result["error"], "mcp_file_staging_failed")
        self.assertEqual(result["upstreamCompleted"], True)
        self.assertNotIn("private URL", json.dumps(compact))
        self.assertNotIn(self.encoded, json.dumps(compact))
