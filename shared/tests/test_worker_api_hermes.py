import json
import os
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import worker_api_hermes as hermes


class Agent:
    tools = []
    valid_tool_names = set()

    def __init__(self, **options):
        self.options = options

    def run_conversation(self, text, system_message):
        return dict(completed=True, final_response=text, reasoning="private")


class HermesAPITest(unittest.TestCase):
    def setUp(self):
        self.data = dict(name="demo", gateway="https://gw/v1", key="test-key", text="hello")
        self.record = dict(apiVersion="agentteams.io/v1beta1", kind="MemberRuntimeConfig",
                           member=dict(runtimeName="demo", runtime="hermes"),
                           storage=dict(memberPrefix="agents/demo"),
                           desired=dict(model=dict(model="demo-model", gatewayUrl="https://gw")))

    def test_text_only(self):
        with patch.object(Agent, "__init__", return_value=None) as init:
            self.assertEqual(hermes.turn(self.data, self.record, Agent), "hello")
            options = init.call_args.kwargs
            self.assertEqual(options["enabled_toolsets"], [])
            self.assertTrue(options["skip_memory"] and options["skip_context_files"])
            self.assertEqual(options["model"], "demo-model")
            self.assertEqual(options["api_key"], "test-key")
        with patch.object(Agent, "tools", ["terminal"]):
            with self.assertRaises(RuntimeError):
                hermes.turn(self.data, self.record, Agent)
        with patch.object(Agent, "run_conversation", return_value=dict(completed=False, final_response="partial")):
            with self.assertRaises(RuntimeError):
                hermes.turn(self.data, self.record, Agent)

    def test_reject_untrusted_configuration(self):
        for override in [dict(name="other"), dict(gateway="https://other"), dict(key="")]:
            with self.assertRaises(ValueError):
                hermes.turn({**self.data, **override}, self.record, Agent)

    def test_no_protected_or_missing_runtime(self):
        with patch.object(os, "access", return_value=False):
            self.assertIsNone(hermes.adapter())
        with patch.dict(os.environ, AGENTTEAMS_HERMES_PROMPT_ORIGIN_SIGNER="enabled"):
            self.assertIsNone(hermes.adapter())

    def test_child_gets_only_model_credential(self):
        with patch.dict(os.environ, AGENTTEAMS_WORKER_NAME="demo", AGENTTEAMS_WORKER_GATEWAY_KEY="test-key",
                        AGENTTEAMS_AI_GATEWAY_URL="https://gw", AGENTTEAMS_WORKER_MATRIX_TOKEN="secret",
                        HERMES_YOLO_MODE="1"), patch("worker_api_adapters.run", return_value="ok") as run:
            self.assertEqual(hermes.invoke([{"role": "user", "content": "hello"}]), "ok")
            cmd, body, env, cwd = run.call_args.args
            self.assertEqual(cmd[:2], [hermes.PYTHON, "-I"])
            self.assertNotIn("secret", str(run.call_args))
            self.assertNotIn("HERMES_YOLO_MODE", env)
            self.assertEqual(json.loads(body)["text"], "hello")
            self.assertEqual(env["HERMES_HOME"], cwd)
            self.assertFalse(Path(cwd).exists())
