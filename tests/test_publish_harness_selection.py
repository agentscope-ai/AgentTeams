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


@pytest.mark.parametrize("version,count", [
    ("v1.3.1", 8), ("v1.3.2-RC.1", 10), ("v1.3.2", 10), ("v1.4.0", 10), ("v2.0.0", 10),
])
@pytest.mark.parametrize("missing,partial", [
    ("", False), ("qoder", False), ("antigravity", False),
    ("qoder", True), ("antigravity", True),
])
def test_release_manifest_gate(tmp_path, version, count, missing, partial):
    workflow = yaml.safe_load((ROOT / ".github/workflows/release.yml").read_text())
    script = next(step["run"] for job in workflow["jobs"].values() for step in job["steps"]
                  if step.get("name") == "Verify versioned multi-architecture images")
    calls = tmp_path / "calls"
    # Simulate the manifest endpoint. Run the actual jq architecture predicate.
    stub = """
docker() {
    echo "$4" >> "$CALLS"
    if [[ "$4" == *"harness-$MISSING:"* ]]; then
        [[ "$PARTIAL" == True ]] || return 0
        echo '{"manifests":[{"platform":{"os":"linux","architecture":"amd64"}}]}'
    else
        echo '{"manifests":[{"platform":{"os":"linux","architecture":"amd64"}},{"platform":{"os":"linux","architecture":"arm64"}}]}'
    fi
}
"""
    result = subprocess.run(["bash", "-e", "-c", stub + script], capture_output=True, text=True,
        env={**os.environ, "VERSION": version, "REGISTRY": "registry.test", "REPO": "agentteams",
             "MISSING": missing, "PARTIAL": str(partial), "CALLS": str(calls),
             "GITHUB_OUTPUT": str(tmp_path / "output")})
    if count == 8 or not missing:
        assert result.returncode == 0, result.stderr
        assert len(set(calls.read_text().splitlines())) == count
        output = tmp_path / "output"
        if count == 10:
            assert output.read_text().strip() == "subscription_images=true"
        else:
            assert not output.exists()
    else:
        assert result.returncode != 0
        assert "harness-" + missing in result.stdout
