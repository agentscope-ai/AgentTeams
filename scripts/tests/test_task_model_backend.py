import io
import json
import os
from pathlib import Path
import runpy
import unittest
from unittest.mock import patch


chat = runpy.run_path(str(Path(__file__).resolve().parents[1] / "task_model_backend.py"))["chat"]
payload = dict(model="example", messages=[dict(role="user", content="业务请求")],
               options=dict(seed=42, temperature=0, num_predict=48), think=False,
               format={"type": "object"})


class BackendTest(unittest.TestCase):
    def test_local_default_does_not_send_credentials(self):
        with patch.dict(os.environ, {"AGENTTEAMS_LLM_API_KEY": "test"}, clear=True), \
                patch.dict(chat.__globals__, {"urlopen": self.reply}):
            self.assertEqual(chat(payload), {})
        self.assertEqual(self.req.host, "127.0.0.1:11434")
        self.assertFalse(self.req.has_header("Authorization"))
        self.assertEqual(json.loads(self.req.data), payload)

    def reply(self, req, timeout):
        self.req = req
        return io.BytesIO(self.data)

    data = b"{}"

    def test_dashscope_keeps_messages_and_format(self):
        message = {"content": "{}"}
        self.data = json.dumps(dict(choices=[dict(message=message)],
                                    usage=dict(prompt_tokens=12, completion_tokens=3))).encode()
        with patch.dict(os.environ, {"AT_EVAL_BACKEND": "dashscope", "AGENTTEAMS_LLM_API_KEY": "test"}), \
                patch.dict(chat.__globals__, {"urlopen": self.reply}):
            result = chat(payload)
        self.assertEqual(self.req.host, "dashscope.aliyuncs.com")
        body = json.loads(self.req.data)
        self.assertEqual(body["messages"], payload["messages"])
        self.assertEqual(body["response_format"]["json_schema"]["schema"], payload["format"])
        self.assertEqual(result, dict(message=message, prompt_eval_count=12, eval_count=3))

    def test_provider_cache_is_included_in_reported_input(self):
        usage = dict(prompt_tokens=120, completion_tokens=5, prompt_tokens_details={"cached_tokens": 100})
        self.data = json.dumps(dict(choices=[dict(message={})], usage=usage)).encode()
        with patch.dict(os.environ, AT_EVAL_BACKEND="dashscope", AGENTTEAMS_LLM_API_KEY="test"), patch.dict(
                chat.__globals__, {"urlopen": self.reply}):
            result = chat(payload)
        self.assertEqual((result["prompt_eval_count"], result["cached_input_tokens"]), (120, 100))

    def test_independent_requests_do_not_inherit_other_dialogues(self):
        self.data = json.dumps(dict(choices=[dict(message=dict(content="prior reply"))],
                                    usage=dict(prompt_tokens=12, completion_tokens=3))).encode()
        with patch.dict(os.environ, {"AT_EVAL_BACKEND": "dashscope", "AGENTTEAMS_LLM_API_KEY": "test"}), \
                patch.dict(chat.__globals__, {"urlopen": self.reply}):
            for model, task in [("a", "first"), ("b", "second"), ("a", "third")]:
                messages = [dict(role="system", content="role"), dict(role="user", content=task)]
                chat(dict(payload, model=model, messages=messages, previous_response_id="stale",
                          session_id="unrelated"))
                body = json.loads(self.req.data)
                self.assertEqual(body["model"], model)
                self.assertEqual(body["messages"], messages)
                self.assertNotIn("previous_response_id", body)
                self.assertNotIn("session_id", body)

    def test_auto_tool_choice_does_not_require_a_function_call(self):
        message = {"content": "Waiting."}
        self.data = json.dumps(dict(choices=[dict(message=message)],
                                    usage=dict(prompt_tokens=12, completion_tokens=3))).encode()
        with patch.dict(os.environ, {"AT_EVAL_BACKEND": "dashscope", "AGENTTEAMS_LLM_API_KEY": "test"}), \
                patch.dict(chat.__globals__, {"urlopen": self.reply}):
            result = chat(dict(payload, tools=[{"type": "function"}]))
        body = json.loads(self.req.data)
        self.assertEqual(body["tool_choice"], "auto")
        self.assertNotIn("response_format", body)
        self.assertEqual(result["message"], message)
