"""Offline protocol checks. Never contact a model or start a real CLI."""

import io
import json
from pathlib import Path
import runpy
import unittest
from unittest.mock import Mock, patch

scripts = Path(__file__).resolve().parents[1]
chat = runpy.run_path(str(scripts / "task_model_codex.py"))["chat"]
local_read = runpy.run_path(str(scripts / "task_model_turn.py"))["local_read"]


def notification(method, **params):
    return dict(method=method, params=params)


def call(name, **args):
    return dict(function=dict(name=name, arguments=args))


class CodexTurnTest(unittest.TestCase):
    def run_turn(self, events, *, history=None, **data):
        server = Mock()
        server.stdin = io.StringIO()
        start = [
            {"id": 1, "result": {}},
            {
                "id": 2,
                "result": {
                    "model": "example",
                    "thread": {"id": "new-thread", "turns": history or []},
                },
            },
        ]
        server.stdout = io.StringIO(
            "".join(json.dumps(x) + "\n" for x in start + events)
        )
        messages = [
            dict(role="system", content="instructions"),
            dict(role="user", content="question"),
        ]
        with (
            patch("subprocess.Popen", return_value=server) as launch,
            patch("time.sleep"),
            patch.object(Path, "exists", return_value=False),
        ):
            result = chat(dict(model="example", messages=messages, **data))
        server.terminate.assert_called_once()
        self.assertNotIn("AGENTTEAMS_LLM_API_KEY", launch.call_args.kwargs["env"])
        return result, [json.loads(x) for x in server.stdin.getvalue().splitlines()]

    def test_actual_read_result_used_once_and_writes_never_dispatched(self):
        def tool(i, action):
            return dict(
                id=i,
                method="item/tool/call",
                params=dict(
                    tool="task",
                    arguments=dict(action=action, taskId="t"),
                    turnId="turn",
                ),
            )

        events = [
            tool(0, "get"),
            notification(
                "thread/tokenUsage/updated",
                tokenUsage=dict(total=dict(inputTokens=50, outputTokens=4)),
            ),
            tool(1, "submit"),
            notification(
                "thread/tokenUsage/updated",
                tokenUsage=dict(total=dict(inputTokens=125, outputTokens=22)),
            ),
            notification("turn/completed", turn=dict(status="interrupted")),
        ]
        fixture = dict(taskId="t", snapshots={"get": {"task": {"id": "t"}}})
        validate = Mock()
        result, sent = self.run_turn(
            events,
            read_fixture=lambda c: local_read(
                c, fixture, None, validate, lambda args, read: read(args)
            ),
        )
        validate.assert_called_once_with(dict(action="get", taskId="t"))
        thread = sent[2]["params"]
        self.assertTrue(thread["ephemeral"])
        self.assertFalse(thread["allowProviderModelFallback"])
        self.assertEqual(thread["sandbox"], "read-only")
        replies = [d for d in sent if "result" in d]
        self.assertEqual(len(replies), 1)
        self.assertEqual(replies[0]["id"], 0)
        self.assertEqual(
            json.loads(replies[0]["result"]["contentItems"][0]["text"]),
            fixture["snapshots"]["get"],
        )
        self.assertEqual(result["prompt_eval_count"], 125)
        self.assertEqual([p["input"] for p in result["usage_events"]], [50, 125])
        self.assertEqual(result["eval_count"], 22)
        self.assertEqual(result["live_reads"], [call("task", action="get", taskId="t")])
        self.assertEqual(
            result["message"]["tool_calls"], [call("task", action="submit", taskId="t")]
        )

    def test_existing_thread_history_invalidates_the_trial(self):
        with self.assertRaisesRegex(ValueError, "already has history"):
            self.run_turn([], history=[{"id": "unrelated"}])

    def test_read_budget_allows_status_and_two_artifacts_in_one_thread(self):
        operations = ["get", "files_read", "files_read", "complete"]
        events = [
            dict(id=i, method="item/tool/call", params=dict(
                tool="task", arguments=dict(action=op), turnId="turn"))
            for i, op in enumerate(operations)
        ] + [
            notification("thread/tokenUsage/updated",
                         tokenUsage=dict(total=dict(inputTokens=54, outputTokens=11))),
            notification("turn/completed", turn=dict(status="interrupted")),
        ]
        fixture = Mock(side_effect=[{"task": {}}, {"text": "a"}, {"text": "b"}, None])
        result, sent = self.run_turn(events, read_fixture=fixture, read_budget=4)
        # The read callback is responsible for declining writes.
        self.assertEqual(len(result["live_reads"]), 3)
        self.assertEqual(result["message"]["tool_calls"], [call("task", action="complete")])
        self.assertEqual([d["id"] for d in sent if "result" in d], [0, 1, 2])
        self.assertEqual(result["prompt_eval_count"], 54)

    def test_snapshot_scope(self):
        fixture = dict(taskId="t", snapshots={"get": {"task": {"id": "t"}}})
        for request in [
            call("task", action="get", taskId="other"),
            call("task", action="get", taskId="t", team="other"),
            call("task", action="submit", taskId="t"),
            call("other", action="get", taskId="t"),
        ]:
            self.assertIsNone(local_read(request, fixture, None, self.fail, self.fail))

    def test_missing_usage_is_never_a_free_success(self):
        with self.assertRaisesRegex(RuntimeError, "Missing usage"):
            self.run_turn(
                [notification("turn/completed", turn=dict(status="completed"))]
            )
