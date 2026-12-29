"""Trust the current registered role over stale container defaults."""
import json
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "teamharness" / "mcp"))
import server


@pytest.mark.parametrize("old_role", ["standalone", "leader", ""])
def test_current_member_role_overrides_stale_container_role(tmp_path, monkeypatch, old_role):
    config = tmp_path / "runtime.json"
    config.write_text(json.dumps({"member": {"role": "worker"}}))
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config))
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", old_role)
    assert server._runtime_role() == "worker"
    assert server._role({"role": "human"}) == "worker"
