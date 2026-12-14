"""Exercise the packaged channel entrypoint against stage handoff packets.

The same assertions run against two implementations:

* the portable bundle copy (plugins/agentteams-matrix), and
* the live implementation the QwenPaw image actually installs
  (qwenpaw/adapters/matrix in the pinned QwenPaw harness checkout).

#1646 added the coordination-packet consumer to the bundle copy only, so the
shipped channel kept dropping the canonical control input and delivered just
the caption to the Leader. The live variant keeps the installed implementation
in scope so that regression cannot pass the suite again.
"""
import asyncio
from copy import deepcopy
from functools import partial
import importlib.util
import itertools
from pathlib import Path
import sys
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, patch


def _native_channel_available():
    try:
        return bool(importlib.util.find_spec("qwenpaw.schemas") and importlib.util.find_spec("nio"))
    except (ModuleNotFoundError, ValueError):
        return False


ROOT = Path(__file__).resolve().parents[3] if len(Path(__file__).resolve().parents) > 3 else Path("/nonexistent")
BUNDLE_CHANNEL = ROOT / "plugins/agentteams-matrix/adapters/qwenpaw/agentteams_matrix/channel.py"
LIVE_CHANNEL = ROOT / "qwenpaw/adapters/matrix/agentteams_matrix/channel.py"
INSTALLED_CHANNEL = Path("/opt/agentteams/qwenpaw-builtin/qwenpaw/adapters/matrix/agentteams_matrix/channel.py")

_LOADED = itertools.count()


def _first_existing(*paths):
    for path in paths:
        if path.exists():
            return path
    return None


def _load_channel(path):
    """Load one channel implementation under a unique module name."""
    # The bundle copy imports its shared core package from the plugin root;
    # the live implementation (QwenPaw harness checkout) bootstraps its own
    # core lookup, so this entry is a fallback for the bundle copy.
    if (path.parents[3] / "core").is_dir():
        extra_path = path.parents[3]
    else:
        extra_path = path.parents[1]
    name = "stage_packet_channel_%d" % next(_LOADED)
    with patch.object(sys, "path", [str(extra_path), *sys.path]):
        spec = importlib.util.spec_from_file_location(name, path)
        module = importlib.util.module_from_spec(spec)
        sys.modules[name] = module
        spec.loader.exec_module(module)
    return module.AgentTeamsMatrixChannel


@unittest.skipUnless(_native_channel_available(), "native channel dependencies required")
class _StagePacketMixin:
    @classmethod
    def resolve_channel_path(cls):
        raise NotImplementedError

    @classmethod
    def setUpClass(cls):
        path = cls.resolve_channel_path()
        if path is None:
            raise unittest.SkipTest("channel implementation not available")
        cls.channel_path = path
        cls.channel_type = _load_channel(path)

    def receive(self, full, body, extra=None, sender="@leader:test", native_id="matrix:$event", protocol="task/v1"):
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        channel._user_id = "@receiver:test"
        channel._session_receipts = SimpleNamespace(was_completed=AsyncMock(return_value=False))
        received = []
        channel._enqueue = received.append
        event = SimpleNamespace(sender=sender, event_id="$event", body=body, source={"content": {
            "org.agentteams.report": {"text": full},
            "org.agentteams.workflow": {"type": "PROJECT_COMPLETED", "project_id": "p"},
            "org.agentteams.requester_route": {"channel": "matrix", "target_session": "!human:test"},
        }})
        event.source["content"].update(extra or {})
        # Only the Controller has the full packet. Exercise the real receipt
        # verifier against a compact Matrix event and isolated HTTP responses.
        import task_coordination
        key = "org.agentteams.coordination"
        responses = {}
        if key in event.source["content"]:
            wire = deepcopy(event.source["content"][key])
            wire.pop("input")
            event.source["content"][key] = wire
            context = wire["channel_meta"]["teamharness_coordination"]
            responses["coordination/events/" + context["id"]] = {
                "status": "completed", "native_id": native_id, "actor": sender,
                "recipient": "@receiver:test", "room_id": "!room:test",
                "control": extra[key], "protocol": protocol,
            }
            responses["tasks/t/meta"] = (
                {"status": "submitted", "project_id": "p", "submission_id": "s1"}
                if context["kind"] == "task_submitted" else
                {"status": "assigned", "project_id": "p", "assigned_to": "@receiver:test",
                 "notifyTxn": "dispatch-1"}
            )
            completed = [{"task_id": "t", "status": "completed"}]
            responses["tasks/m/meta"] = {"task_kind": "main", "status": "in_progress", "tasks": completed}
            responses["projects/p/meta"] = {"status": "active", "tasks": completed}

        def fetch(path):
            self.assertIn(path, responses)
            return responses[path]

        verify = partial(task_coordination.notification, fetch=fetch)
        with patch.object(task_coordination, "notification", verify), \
             patch.object(channel, "_is_dm_room", AsyncMock(return_value=True)), \
             patch.object(channel, "_announce_session_receipts", AsyncMock()), \
             patch.object(channel, "_send_typing", AsyncMock()), \
             patch.object(channel, "_is_channel_disabled", return_value=False), \
             patch.object(channel, "_is_thread_event", return_value=False), \
             patch.object(channel, "_targeted_readiness_probe_reply", return_value=None), \
             patch.object(channel, "_strip_mention_prefix", side_effect=lambda text, room: text), \
             patch.object(channel, "_control_command_text", return_value=None):
            asyncio.run(channel._on_room_event(SimpleNamespace(room_id="!room:test"), event))
        return received[0] if received else None

    def assignment(self):
        return {"session_id": "coordination-task:t:dispatch-1", "input": [{"content": [{"text": "Use the prepared Task begin receipt for t."}]}], "channel_meta": {
            "room_id": "!room:test", "sender_id": "@leader:test", "agent_matrix_user_id": "@receiver:test",
            "task_id": "t", "project_id": "p", "teamharness_coordination": {"id": "a" * 32, "kind": "task_assigned", "task_id": "t", "project_id": "p", "delivery_id": "dispatch-1"}}}

    def test_compact_handoff_reaches_request_only_for_current_receipt(self):
        control = self.assignment()
        identity = "b" * 32
        control["session_id"] = "coordination-handoff:" + identity
        control["channel_meta"]["teamharness_coordination"] = {"kind": "handoff", "id": identity}
        text = "task spec " * 7000
        control["input"][0]["content"][0]["text"] = text
        extra = {"org.agentteams.coordination": control}
        self.assertIsNone(self.receive("", "projection", extra, native_id="matrix:$old"))
        packet = self.receive("", "projection", extra)
        self.assertEqual(packet["content_parts"][0].text, text)
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        self.assertEqual(channel.build_agent_request_from_native(packet).session_id, control["session_id"])

    def test_assignment_without_task_protocol_is_not_admitted(self):
        extra = {"org.agentteams.coordination": self.assignment()}
        for protocol in ("", "task/v0"):
            self.assertIsNone(self.receive("", "assignment", extra, protocol=protocol))

    def test_matrix_assignment_uses_bounded_context_and_isolated_session(self):
        packet = self.receive("", "@receiver 前置环节已验收，请继续任务。", {"org.agentteams.coordination": self.assignment()})
        self.assertEqual(packet["content_parts"][0].text, "Use the prepared Task begin receipt for t.")
        self.assertEqual(packet["meta"]["event_id"], "$event")
        self.assertTrue(packet["meta"]["teamharness_matrix_coordination"])
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        self.assertEqual(channel.get_debounce_key(packet), "coordination-task:t:dispatch-1")
        request = channel.build_agent_request_from_native(packet)
        self.assertEqual(request.session_id, "coordination-task:t:dispatch-1")
        self.assertEqual(channel.get_to_handle_from_request(request), "!room:test")

    def test_acceptance_and_self_closure_use_isolated_sessions(self):
        for kind, session in (("task_submitted", "coordination-review:t:s1"), ("project_ready", "coordination-close:p"), ("main_task_ready", "coordination-close-task:m")):
            control = self.assignment()
            control["session_id"] = session
            control["channel_meta"]["teamharness_coordination"].update(kind=kind, submission_id="s1")
            if kind == "main_task_ready":
                control["channel_meta"]["teamharness_coordination"]["main_task_id"] = "m"
                session += ":" + control["channel_meta"]["teamharness_coordination"]["id"]
                control["session_id"] = session
            sender = "@receiver:test" if kind in {"project_ready", "main_task_ready"} else "@leader:test"
            control["channel_meta"]["sender_id"] = sender
            packet = self.receive("", "Please verify and continue", {"org.agentteams.coordination": control}, sender=sender)
            if kind == "project_ready":
                self.assertIsNone(packet)
                continue
            self.assertIsNotNone(packet)
            self.assertEqual(packet["meta"]["teamharness_coordination_session"], session)
            self.assertEqual(packet["content_parts"][0].text, control["input"][0]["content"][0]["text"])

    def test_self_assignment_and_submission_reach_verified_control_context(self):
        for kind, session in (("task_assigned", "coordination-task:t:dispatch-1"), ("task_submitted", "coordination-review:t:s1")):
            control = self.assignment()
            control["session_id"] = session
            control["channel_meta"]["sender_id"] = "@receiver:test"
            control["channel_meta"]["teamharness_coordination"].update(kind=kind, submission_id="s1")
            packet = self.receive("", "self assignment", {"org.agentteams.coordination": control}, sender="@receiver:test")
            self.assertIsNotNone(packet)
            self.assertTrue(packet["meta"]["teamharness_matrix_coordination"])

    def test_forged_sender_or_recipient_cannot_enter_control_context(self):
        for key, value in (("sender_id", "@impostor:test"), ("agent_matrix_user_id", "@other:test"), ("room_id", "!other:test")):
            control = self.assignment(); control["channel_meta"][key] = value
            self.assertIsNone(self.receive("", "visible message", {"org.agentteams.coordination": control}))

    def test_control_responses_remain_visible_without_waking_peers(self):
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        content = channel._matrix_text_content("!room:test", "Result submitted", {"teamharness_matrix_coordination": True}, "m.text")
        self.assertTrue(content["org.agentteams.progress_only"])
        self.assertEqual(content["m.mentions"], {"user_ids": []})

    def test_control_edits_cannot_wake_peers_either(self):
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        channel._client = object()
        channel._room_send_with_retry = AsyncMock()
        asyncio.run(channel._edit_matrix_event("!room:test", "$root", "Result submitted", msgtype="m.text", progress_only=True))
        content = channel._room_send_with_retry.call_args.args[2]
        self.assertTrue(content["org.agentteams.progress_only"])
        self.assertTrue(content["m.new_content"]["org.agentteams.progress_only"])

    def test_internal_lifecycle_and_placeholder_notices_cannot_wake_peers(self):
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        channel._room_send_with_retry = AsyncMock()
        asyncio.run(channel._publish_direct_execution("!room:test", "$run", "completed"))
        self.assertTrue(channel._room_send_with_retry.call_args.args[2]["org.agentteams.progress_only"])
        channel._edit_matrix_event = AsyncMock()
        asyncio.run(channel._edit_thread_root("!room:test", {}, "已处理"))
        self.assertTrue(channel._edit_matrix_event.call_args.kwargs["progress_only"])
        asyncio.run(channel._edit_thread_root("!room:test", {}, "Requested result", msgtype="m.text"))
        self.assertFalse(channel._edit_matrix_event.call_args.kwargs["progress_only"])

    def test_full_handoff_and_verified_event_metadata_reach_request(self):
        full = "\n".join(f"acceptance {n}" for n in range(8))
        packet = self.receive(full, "\n".join(full.splitlines()[:5]) + "\n…preview")
        self.assertEqual(packet["content_parts"][0].text, full)
        self.assertEqual(packet["meta"]["agent_matrix_user_id"], "@receiver:test")
        self.assertEqual(packet["meta"]["teamharness_workflow"]["project_id"], "p")
        self.assertEqual(packet["meta"]["teamharness_requester_route"]["target_session"], "!human:test")

    def test_mismatching_preview_cannot_replace_visible_request(self):
        packet = self.receive("different request", "visible request")
        self.assertEqual(packet["content_parts"][0].text, "visible request")

    def test_completion_is_not_merged_with_its_report_attachment(self):
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        for kind, field in (("MAIN_TASK_COMPLETED", "task_id"), ("PROJECT_COMPLETED", "project_id")):
            packet = self.receive("Accepted report", "Accepted report", {
                "org.agentteams.workflow": {"type": kind, field: "p"},
            })
            attachment = {**packet, "meta": {**packet["meta"], "event_id": "$file", "teamharness_workflow": {}}}
            attachment["meta"].pop("teamharness_completion_session", None)
            if kind == "PROJECT_COMPLETED":
                self.assertNotIn("teamharness_completion_session", packet["meta"])
                continue
            self.assertNotEqual(channel.get_debounce_key(attachment), channel.get_debounce_key(packet))
            request = channel.build_agent_request_from_native(packet)
            self.assertEqual(request.session_id, channel.get_debounce_key(packet))
            self.assertEqual(channel.get_to_handle_from_request(request), "!room:test")

    def test_api_progress_projection_never_starts_another_agent_turn(self):
        channel = self.channel_type(process=lambda *args, **kwargs: None)
        channel._is_dm_room = AsyncMock(side_effect=AssertionError("projection reached routing"))
        event = SimpleNamespace(event_id="$progress", source={"content": {"org.agentteams.progress_only": True, "m.mentions": {"user_ids": ["@receiver:test"]}}})
        asyncio.run(channel._on_room_event(SimpleNamespace(room_id="!room:test"), event))


class StagePacketTest(_StagePacketMixin, unittest.TestCase):
    """The portable bundle copy."""

    @classmethod
    def resolve_channel_path(cls):
        return _first_existing(BUNDLE_CHANNEL, INSTALLED_CHANNEL)


class LiveChannelStagePacketTest(StagePacketTest):
    """The implementation the QwenPaw image actually installs."""

    @classmethod
    def resolve_channel_path(cls):
        return _first_existing(LIVE_CHANNEL, INSTALLED_CHANNEL)


if __name__ == "__main__":
    unittest.main()
