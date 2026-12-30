"""Render only the staged copies. The bundled source remains shared."""
from pathlib import Path
import sys

from task_cli import role_instructions


def render(directory, role):
    path = directory / "task-management/SKILL.md"
    path.write_text(role_instructions(path.read_text(), role) + "\n")


if __name__ == "__main__":
    if len(sys.argv) == 3:
        render(Path(sys.argv[1]), sys.argv[2])
        sys.exit(0)
    for template, role in {
        "manager-agent": "manager", "team-leader-agent": "leader",
        "worker-agent": "worker", "copaw-worker-agent": "worker",
        "hermes-worker-agent": "worker", "openhuman-worker-agent": "worker",
    }.items():
        render(Path(sys.argv[1]) / template / "skills", role)
