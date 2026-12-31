import json
import os
import re
import subprocess
import sys
import zipfile
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parents[5]
MANIFEST = REPO_ROOT / "plugins" / "teamharness" / "plugin.yaml"
BUILD_SCRIPT = REPO_ROOT / "qwenpaw/adapters/teamharness/scripts/build-qwenpaw-plugin.rb"


def _manifest_version() -> str:
    match = re.search(r"^  version:\s*(\S+)\s*$", MANIFEST.read_text(encoding="utf-8"), re.MULTILINE)
    assert match is not None
    return match.group(1)


def test_build_qwenpaw_native_plugin_package(tmp_path: Path) -> None:
    result = subprocess.run(
        ["ruby", str(BUILD_SCRIPT), str(MANIFEST)],
        cwd=REPO_ROOT,
        env={
            **os.environ,
            "OUT_DIR": str(tmp_path),
            "PYTHONPYCACHEPREFIX": str(tmp_path / "pycache"),
        },
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=True,
    )

    zip_path = Path(result.stdout.strip().splitlines()[-1])
    assert zip_path.is_file()
    assert (tmp_path / "teamharness-qwenpaw.zip").is_file()

    version = _manifest_version()
    root = f"teamharness-qwenpaw-{version}"
    with zipfile.ZipFile(zip_path) as archive:
        names = set(archive.namelist())
        assert f"{root}/plugin.json" in names
        assert f"{root}/plugin.py" in names
        assert f"{root}/task_trace.py" in names
        assert f"{root}/teamharness/plugin.yaml" in names
        assert f"{root}/teamharness/trace.py" not in names
        assert f"{root}/teamharness/prompts/agent/worker.md" in names
        for path in (
            "prompts/team/TEAMS.md",
            "prompts/agent/leader.md",
            "skills/team/task-management/SKILL.md",
            "skills/team/repository-changes/SKILL.md",
        ):
            source_path = REPO_ROOT / "plugins/teamharness" / path
            assert archive.read(f"{root}/teamharness/{path}") == source_path.read_bytes()
        assert f"{root}/teamharness/skills/team/communication/SKILL.md" in names
        assert f"{root}/teamharness/skills/team/roomflow/SKILL.md" in names
        assert f"{root}/teamharness/qwenpaw-skills/communication/SKILL.md" in names
        assert f"{root}/teamharness/mcp/server.py" in names
        assert f"{root}/teamharness/mcp/common/task_receipt.py" in names
        assert f"{root}/teamharness/mcp/common/task_cli.py" in names
        assert f"{root}/teamharness/mcp/message_tool.py" in names
        assert f"{root}/teamharness/mcp/roomflow_tool.py" in names
        assert not any(name.startswith(f"{root}/teamharness/hooks/") for name in names)
        communication_skill = archive.read(f"{root}/teamharness/skills/team/communication/SKILL.md").decode("utf-8")
        assert not any("/skills/team/project-management/" in path for path in names)
        assert communication_skill.startswith("---\n")
        assert "name: teamharness-communication" in communication_skill
        assert "description:" in communication_skill

        # The full Skill can be loaded after the shorter Manager system policy.
        # Its phase-ending rule must not contradict multi-request intake.
        task_skill = archive.read(f"{root}/teamharness/skills/team/task-management/SKILL.md").decode("utf-8")
        exposed_task_skill = archive.read(f"{root}/teamharness/qwenpaw-skills/task-management/SKILL.md").decode("utf-8")
        if f"{root}/teamharness/qwenpaw-leader-skills/task-management/SKILL.md" in names:
            assert "## Execute as Worker" in exposed_task_skill and "## Plan as Leader" not in exposed_task_skill
            assert f"{root}/teamharness/qwenpaw-skills/roomflow/SKILL.md" not in names
            leader = archive.read(f"{root}/teamharness/qwenpaw-leader-skills/task-management/SKILL.md").decode()
            assert "## Plan as Leader" in leader and "## Execute as Worker" not in leader
        else:
            assert exposed_task_skill == task_skill
        repository_skill = archive.read(f"{root}/teamharness/qwenpaw-skills/repository-changes/SKILL.md").decode("utf-8")
        assert "name: teamharness-repository-changes" in repository_skill
        assert "Branch reporting is optional" in repository_skill
        assert "Git bundle" in repository_skill
        assert "`teamharness-repository-changes`" in task_skill
        for token in ("agt task branch", "--watch-for", "--watch-diff", "--include-diff"):
            assert token not in task_skill
            assert token in repository_skill
        phase_end = re.search(r"After a valid durable ([^.]+)\.", task_skill)
        assert phase_end and "create" not in phase_end.group(1)
        assert "Creating one Task does not settle the others" in task_skill

        manifest = json.loads(archive.read(f"{root}/plugin.json"))
        extract_dir = tmp_path / "extract"
        archive.extractall(extract_dir)

    assert manifest["id"] == "teamharness"
    assert manifest["version"] == version
    assert manifest["entry"]["backend"] == "plugin.py"
    assert manifest["qwenpaw_version"] == {
        "min": "2.2.0",
        "max": "2.3.0",
    }
    assert "periodic-sync" not in manifest["meta"]["features"]

    assert manifest["min_version"] == "2.2.0"
