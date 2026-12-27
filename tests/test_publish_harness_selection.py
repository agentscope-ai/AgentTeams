import json
import os
from pathlib import Path
import subprocess

import pytest
import yaml

ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = yaml.safe_load((ROOT / ".github/workflows/publish-harnesses.yml").read_text())
SCRIPT = WORKFLOW["jobs"]["prepare"]["steps"][0]["run"]


@pytest.mark.parametrize("runtime,architecture,publish,success,count", [
    ("all", "all", "false", True, 12),
    ("all", "all", "true", True, 12),
    ("antigravity", "all", "true", True, 2),
    ("qoder", "arm64", "true", False, 0),
    ("codex", "amd64", "false", True, 1),
    ("claudecode", "all", "false", True, 2),
    ("openclaw", "all", "false", True, 2),
    ("opencode", "all", "false", False, 0),
    ("qoder", "all", "false", True, 2),
    ("qoder", "all", "true", False, 0),
    ("codex", "amd64", "true", False, 0),
    ("invalid", "all", "false", False, 0),
])
@pytest.mark.parametrize("version", ["v1.2.8", "v1.3.1", "v1.3.2-RC.1", "v1.3.2", "v1.4.0", "v2.0.0"])
def test_actual_workflow_selection(tmp_path, runtime, architecture, publish, success, count, version):
    if version not in ("v1.2.8", "v1.3.1"):
        if runtime == "all":
            count = 16
        elif runtime == "qoder" and architecture == "all":
            success, count = True, 2
    output = tmp_path / "output"
    result = subprocess.run(["bash", "-e", "-c", SCRIPT], capture_output=True, text=True,
        env={**os.environ, "VERSION": version, "RUNTIME": runtime,
             "ARCHITECTURE": architecture, "PUBLISH": publish,
             "GITHUB_SHA": "a" * 40, "GITHUB_OUTPUT": str(output)})
    assert (result.returncode == 0) == success, result.stderr
    if success:
        values = dict(line.split("=", 1) for line in output.read_text().splitlines())
        assert len(json.loads(values["runtimes"])) * len(json.loads(values["architectures"])) == count
        if runtime != "all":
            assert json.loads(values["runtimes"]) == [runtime]
        assert "include" not in WORKFLOW["jobs"]["harness-platform"]["strategy"]["matrix"]
