"""Run with python -m unittest discover -s tests -p test_qoder_planning.py."""
import importlib.util
import os
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

root = Path(__file__).resolve().parents[1] / "plugins/teamharness/mcp"
spec = importlib.util.spec_from_file_location("_qoder_test_mcp", root / "__init__.py",
                                             submodule_search_locations=[str(root)])
module = sys.modules[spec.name] = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
from _qoder_test_mcp.common import config, task_context, task_native, task_roster


class PlanningTests(unittest.TestCase):
    def setUp(self):
        self.event = {"kind": "handoff", "pending_task_ids": ["main"], "team": "forged"}
        self.enterContext(patch.dict(os.environ, AGENTTEAMS_CONTROLLER_URL="https://example.invalid"))
        self.enterContext(patch.object(config, "_runtime_team_name", return_value="registered"))
        self.enterContext(patch.object(task_roster, "_leader_resource_name", return_value="registered"))
        self.get = self.enterContext(patch.object(task_native, "controller_json"))

    def test_registered_tool_limits(self):
        self.get.return_value = {"name": "registered", "members": [
            {"name": "editor", "role": "worker", "runtime": "qoder", "subscription": "qoder"},
            {"name": "other", "role": "worker", "runtime": "codex", "phase": "Running"},
            {"name": "leader", "role": "team_leader", "runtime": "qoder", "subscription": "qoder"}]}
        result = task_context.prepare_event(self.event, None)
        self.get.assert_called_once_with("teams/registered", timeout=2)
        self.assertEqual(result["planning"], ["main"])
        self.assertIn("editor", result["fact"])
        self.assertIn("other", result["fact"])
        self.assertNotIn("replacementNodes", result["fact"])
        self.assertIn("replacementNodes", task_context._planning_tools(blocked=True))
        self.assertNotIn("leader", result["fact"])
        self.assertIn("cannot run", result["fact"])
        self.assertEqual(task_context.model_context(result["context"]), {})

    def test_unavailable_or_legacy_roster_preserves_planning(self):
        self.get.side_effect = [TimeoutError(), {"name": "wrong", "members": []},
                                {"name": "registered", "members": [{"name": "old", "role": "worker"}]}]
        for _ in range(3):
            self.assertEqual(task_context.prepare_event(self.event, None), {"planning": ["main"]})

    def test_invalid_handoff_does_not_read_roster(self):
        with self.assertRaises(ValueError):
            task_context.prepare_event({"kind": "handoff", "pending_task_ids": []}, None)
        self.get.assert_not_called()


class ReviewReadTests(unittest.TestCase):
    def setUp(self):
        self.ref = dict(name="submission-report.md", artifactId="report-id", version="version-1")
        self.candidate = dict(id="current", reportFile=self.ref, artifacts=[])
        self.context = dict(role="leader", review=["exec-1", "current"],
                            context=dict(id="exec-1", submissionId="current", candidate=self.candidate))
        self.calls = []

    def read(self, **overrides):
        args = dict(action="files_read", taskId="exec-1", name=self.ref["name"])
        args.update(overrides)
        task_native.invoke({"operation": "task", "arguments": args, "context": self.context},
                           call=lambda arg: self.calls.append(arg) or {"ok": True})

    def test_name_uses_exact_candidate(self):
        self.read()
        self.assertEqual(self.calls, [dict(action="files_read", taskId="exec-1", **self.ref)])

    def test_stale_and_ambiguous_references_do_not_read(self):
        for arg in (dict(version="newer"), dict(artifactId="typo")):
            with self.assertRaises(ValueError):
                self.read(**arg)
        self.candidate["artifacts"] = [dict(self.ref, artifactId="other")]
        with self.assertRaises(ValueError):
            self.read()
        self.candidate["id"] = "stale"
        with self.assertRaises(ValueError):
            self.read()
        self.assertEqual(self.calls, [])

    def test_different_task_is_never_rebound_to_review(self):
        self.read(taskId="exec-2")
        self.assertNotIn("artifactId", self.calls[0])
        self.assertEqual(self.calls[0]["taskId"], "exec-2")


class AttachmentDecisionTests(unittest.TestCase):
    def test_explicit_selection_when_files_exist(self):
        context = dict(role="team_leader", completion="main", context={"acceptedResults": [
            {"candidate": {"artifacts": [{"artifactId": "selected"}, {"artifactId": "private"}]}}]})
        def complete(**kwargs):
            args = dict(action="complete", taskId="main", report="done", **kwargs)
            task_native.invoke(dict(operation="task", arguments=args, context=context),
                               call=lambda request: sent.append(request) or {"ok": False})
        sent = []
        with self.assertRaisesRegex(task_native.NativeTaskValidationError, "No files selected"):
            complete()
        self.assertEqual(sent, [])
        complete(artifacts=["selected"])
        self.assertEqual(sent[-1]["artifacts"], ["selected"])
        complete(artifacts=[])
        self.assertEqual(sent[-1]["artifacts"], [])
        context["context"]["acceptedResults"].clear()
        complete()
        self.assertNotIn("artifacts", sent[-1])
