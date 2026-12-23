import importlib.util
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

path = Path(__file__).resolve().parents[1] / "plugins/teamharness/skills/manager/resource-management/scripts/team_check.py"
spec = importlib.util.spec_from_file_location("team_check", path)
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)

TEAM = dict(workerMembers=[dict(name="lead", role="team_leader")], leaderName="lead")



class TeamDeletionGuideTest(unittest.TestCase):
    def test_bundled_manager_has_complete_deletion_instructions(self):
        root = Path(__file__).resolve().parents[1]
        plugin = root / "plugins/teamharness"
        prompt = (plugin / "prompts/manager/AGENTS.md").read_text()
        skill = (plugin / "skills/manager/resource-management/SKILL.md").read_text()
        source = (root / "manager/agent/skills/team-management/references/team-lifecycle.md").read_text()
        guide = source.split("## Deleting a Team\n", 1)[1].split("\n## ", 1)[0].strip()
        self.assertIn(guide, skill)
        self.assertIn("Team deletion", prompt)
        self.assertNotIn("team-management/references/team-lifecycle.md", prompt + skill)

class TeamChecks(unittest.TestCase):
    def test_text_only(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            (d / "scripts").mkdir()
            (d / "scripts/x.py").write_text("import subprocess\nsubprocess.run(['render'])\nraise Exception()")
            (d / "scripts/link.py").symlink_to("x.py")
            role = "Review and sign the input independently."
            (d / "SOUL.md").write_text(role)
            (d / "SKILL.md").write_text(role + "\nscripts/x.py scripts/link.py scripts/missing.sh")
            result = check.package(d)
            self.assertEqual(result["command_hints"], ["render"])
            self.assertEqual(result["repeated_chars"], len(role))
            self.assertEqual(result["missing_scripts"], ["link.py", "missing.sh"])
            self.assertFalse(result["runtime_verified"])

    def test_preflight_has_no_logs_or_tracing(self):
        with patch.object(check, "agt", side_effect=[TEAM, {"workers": []}]) as get:
            report = check.readiness("a")
            self.assertIn("lead not visible", report["issues"])
            self.assertFalse(report["skill_loading_verified"])
            self.assertEqual([c.args for c in get.call_args_list], [("get","teams","a"), ("get","workers")])

    def test_unavailable_does_not_claim_zero(self):
        with patch.object(check, "agt", side_effect=[TEAM, ValueError("HTTP 503"), ValueError("HTTP 403")]):
            result = check.diagnose("a", "1h", 3)
            self.assertEqual(result["turns"], [])
            self.assertEqual(result["gaps"], ["tracing: HTTP 503", "lead logs: HTTP 403"])

    def test_only_current_members(self):
        with patch.object(check, "agt", return_value=TEAM) as get:
            with self.assertRaises(ValueError):
                check.diagnose("a","1h",1,agent="other")
            self.assertEqual(get.call_count, 1)

    def test_bounded_and_redacted(self):
        row = dict(id="x", userId="lead", timestamp="now", tags=["main_task:a"])
        obs = [dict(type="GENERATION",usage={"total":10}), dict(type="GENERATION"),
               dict(type="TOOL",level="ERROR",input="sensitive")]
        data = [TEAM, dict(meta={"totalItems":2},data=[row]), dict(row,observations=obs),
                dict(text="retrying sensitive\nModuleNotFoundError: sensitive",truncated=True)]
        with patch.object(check, "agt", side_effect=data):
            result = check.diagnose("a","1h",1,main_task="a")
            turn, = result["turns"]
            self.assertEqual((turn["generations"],turn["tools"],turn["with_usage"]), (2,1,1))
            self.assertIn("latest page only",result["gaps"])
            self.assertEqual(result["recent_worker_logs"]["lead"]["matching_lines"]["dependency"],1)
            self.assertNotIn("sensitive",json.dumps(result))

    def test_metadata_count_and_unknown(self):
        row = dict(observations=[], metadata={"agentteams.tool_calls":0})
        self.assertEqual(check.metrics(row)["tools"],0)
        row.pop("metadata")
        self.assertIsNone(check.metrics(row)["tools"])
        self.assertIsNone(check.metrics(row)["known_tokens"])


if __name__ == "__main__":
    unittest.main()
