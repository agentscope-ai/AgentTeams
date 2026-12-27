import io
import json
import unittest
from unittest.mock import patch

from runtime_feedback import continuation_content, supplement_feedback


class RuntimeFeedbackTests(unittest.TestCase):
    def test_model_routes_use_same_context_and_send_no_tools(self):
        context = {"original_request": "List the files", "latest_user_message": "只看当前路径就好"}
        response = "好的，我会查一下当前路径。"
        for wire, endpoint, body in (
            ("chat", "/chat/completions", {"choices": [{"message": {"content": response}}]}),
            ("messages", "/messages", {"content": [{"type": "text", "text": response}]}),
            ("responses", "/responses", None),
        ):
            with self.subTest(wire=wire), patch("runtime_feedback.build_opener") as opener:
                if body is None:
                    events = (
                        {"type": "response.reasoning_summary_text.delta", "delta": "private"},
                        {"type": "response.output_text.done", "text": response},
                    )
                    stream = b"".join(b"data:" + json.dumps(event).encode() + b"\n\n" for event in events)
                else:
                    stream = json.dumps(body).encode()
                opener.return_value.open.return_value = io.BytesIO(stream)
                generated = supplement_feedback(("https://gateway.test/route", "key", "model", wire), context)
                self.assertEqual(generated, response)
                request = opener.return_value.open.call_args.args[0]
                self.assertEqual(request.full_url, "https://gateway.test/route/v1" + endpoint)
                self.assertNotIn("tools", json.loads(request.data))

    def test_responses_feedback_uses_supported_effort(self):
        for model, effort in (("gpt-6.3-astra", "low"), ("route/gpt-6.3-astra", "low"), ("other", "none")):
            with self.subTest(model=model), patch("runtime_feedback.build_opener") as opener:
                opener.return_value.open.return_value = io.BytesIO(
                    b'data: {"type":"response.output_text.done","text":"OK"}\n')
                supplement_feedback(("https://gateway.test", "key", model, "responses"), {})
                payload = json.loads(opener.return_value.open.call_args.args[0].data)
                self.assertEqual(payload["reasoning"], {"effort": effort})

    def test_short_feedback_skips_model_reasoning_on_supported_chat_routes(self):
        for wire, model, expected in (
            ("chat", "qwen3.6-plus", {"enable_thinking": False}),
            ("chat", "route/deepseek-v4", {"thinking": {"type": "disabled"}}),
            ("chat", "route/gpt-6.3-astra", {}),
            ("chat", "other-model", {}),
            ("messages", "qwen3.6-plus", {"thinking": {"type": "disabled"}}),
        ):
            with self.subTest(wire=wire, model=model), patch("runtime_feedback.build_opener") as opener:
                body = {"choices": [{"message": {"content": "I will check."}}],
                        "content": [{"type": "text", "text": "I will check."}]}
                opener.return_value.open.return_value = io.BytesIO(json.dumps(body).encode())
                self.assertEqual(supplement_feedback(("https://gateway.test", "key", model, wire), {}), "I will check.")
                payload = json.loads(opener.return_value.open.call_args.args[0].data)
                self.assertEqual({key: payload[key] for key in ("enable_thinking", "thinking") if key in payload}, expected)
                if model == "route/gpt-6.3-astra":
                    self.assertEqual(payload["max_completion_tokens"], 160)
                    self.assertNotIn("max_tokens", payload)
                else:
                    self.assertEqual(payload["max_tokens"], 160)

    def test_public_text_is_linked_to_the_supplement_without_finishing_the_run(self):
        content = continuation_content("existing-run", "$supplement", "I will check the current directory.")
        self.assertTrue(content["org.agentteams.progress_only"])
        self.assertEqual(content["m.relates_to"]["m.in_reply_to"]["event_id"], "$supplement")
        self.assertEqual(content["org.agentteams.run"]["run_id"], "existing-run")
        self.assertIs(content["org.agentteams.run"]["supplement_ack"], True)
        self.assertEqual(content["org.agentteams.run"]["blocks"], [{"type": "text", "text": content["body"]}])
