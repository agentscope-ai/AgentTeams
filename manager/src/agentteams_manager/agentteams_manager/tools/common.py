"""Shared helpers for the Manager AgentTeams tool modules.

The response envelope (``ok``/``error``/payload) and the working-directory
lookup are identical across the tool modules; they live here so a change to
the envelope or to the directory precedence happens in one place.
"""
from __future__ import annotations

import json
import os
from pathlib import Path
from typing import Any

from agentscope.message import TextBlock
from agentscope.tool import ToolResponse


def _response(payload: dict[str, Any]) -> ToolResponse:
    return ToolResponse(
        content=[
            TextBlock(
                type="text",
                text=json.dumps(payload, ensure_ascii=False),
            ),
        ],
    )


def _ok(**payload: Any) -> ToolResponse:
    return _response({"ok": True, **payload})


def _error(message: str, **payload: Any) -> ToolResponse:
    return _response({"ok": False, "error": message, **payload})


def _working_dir() -> Path:
    configured = os.getenv("QWENPAW_WORKING_DIR") or os.getenv("COPAW_WORKING_DIR")
    if configured:
        return Path(configured).expanduser().resolve()
    # qwenpaw is the successor of copaw (renamed package).
    # The Manager venv always ships qwenpaw (Dockerfile.qwenpaw installs
    # it before this package); copaw 1.0.2 is not available here, so there
    # is no legacy fallback.
    from qwenpaw.constant import WORKING_DIR  # type: ignore[import-untyped]
    return Path(WORKING_DIR).expanduser().resolve()
