"""Verify that the packaged task guards match the source."""
from pathlib import Path

import pytest

MCP_DIR = (Path(__file__).resolve().parents[2] / "agentteams-teamharness" / "mcp").resolve()
LEGACY_MCP_DIR = Path(__file__).resolve().parents[2] / "teamharness" / "mcp"
@pytest.mark.parametrize(
    "relpath",
    [
        "lifecycle/review.py",
        # Round 6 (#1467): the trusted-identity change landed in the
        # transition-actor and server modules as well.
        "lifecycle/transitions.py",
        "server.py",
        "task_records.py",
    ],
)
def test_guard_files_byte_identical_between_trees(relpath: str) -> None:
    legacy = (LEGACY_MCP_DIR / relpath).read_bytes()
    bundle = (MCP_DIR / relpath).read_bytes()
    assert bundle == legacy, (
        f"mcp/{relpath} drifted between plugins/teamharness and "
        "plugins/agentteams-teamharness (re-sync whole per DEDUPE.md)"
    )
