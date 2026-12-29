from __future__ import annotations

import json
from pathlib import Path
import sys
from typing import Any

import pytest


MCP_DIR = Path(__file__).resolve().parents[3] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402


@pytest.mark.parametrize("failure_point", ["fsync", "replace"])
def test_state_projection_atomic_write_preserves_the_previous_file_on_failure(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    failure_point: str,
) -> None:
    state_path = tmp_path / "shared" / "tasks" / "atomic-task" / "meta.json"
    server._write_json(state_path, {"task_id": "atomic-task", "status": "assigned"})
    before = state_path.read_bytes()

    if failure_point == "fsync":
        monkeypatch.setattr(server.os, "fsync", lambda _fd: (_ for _ in ()).throw(OSError("fsync failed")))
    else:
        def fail_replace(source: Path | str, target: Path | str) -> None:
            assert Path(source).parent == Path(target).parent
            raise OSError("replace failed")

        monkeypatch.setattr(server.os, "replace", fail_replace)

    with pytest.raises(OSError, match=failure_point):
        server._write_json(state_path, {"task_id": "atomic-task", "status": "submitted"})

    assert state_path.read_bytes() == before
    assert json.loads(state_path.read_text(encoding="utf-8"))["status"] == "assigned"
    assert list(state_path.parent.glob(".meta.json.*.tmp")) == []
