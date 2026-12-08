"""Process-level self-healing supervisor for the AgentTeams Matrix channel.

FLAP-DEFECT-20261123 root cause (state/r1-2/FLAP-DEFECT-20261123.md): a
worker boot re-applies the matrix channel configuration through the app
HTTP API *after* the app's AgentConfigWatcher has taken its boot snapshot.
The app's put_channel handler performs an unconditional
save_agent_config + schedule_agent_reload even when the payload is
content-identical, so one boot second can contain several concurrent
zero-downtime reloads. Those concurrent reloads race on the manager's
generation counter; the losing branch's Matrix channel is stopped
mid-swap and never restarted because no further config write ever happens
= the agent stays deaf until a container restart, which re-triggers the
same storm (whack-a-mole by design).

This supervisor converges the channel back to its config-desired state:
when the agent config says the matrix channel should be enabled but the
app health endpoint says it is not actually running, request a channel
restart through the app's own /restart primitive. That primitive acts on
the *current* workspace's ChannelManager (per-channel lock,
stop-old + clone-new + start-new) = zombie-free, and it is the app's own
recovery semantics = no monkey-patching of app internals.

Placement: the plugin startup hook = process-level. The supervisor task
survives workspace replacements/reloads (an object-level supervisor would
die with stop() during the storm = why object-level supervision does not
work) and dies only with the app process = the intended semantics.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
from pathlib import Path
from typing import Any, Optional

import httpx

# Logger name pinned under the app's "qwenpaw" hierarchy so lines reach
# the app's log file: plugin-package __name__ loggers (e.g.
# "agentteams_matrix.self_heal") are never attached to the app's file
# handlers = supervisor output would be silently discarded (observed
# live on stg-w2 2026-11-23 = supervisor task ran for 9+ minutes with
# zero visible output).
logger = logging.getLogger("qwenpaw.channels.matrix.self_heal")

CHANNEL_KEY = "agentteams_matrix"

_CHECK_INTERVAL_SECONDS = float(
    os.environ.get("AGENTTEAMS_MATRIX_SELF_HEAL_INTERVAL", "10")
)
_BACKOFF_CAP_SECONDS = 120.0
_INITIAL_GRACE_SECONDS = float(
    os.environ.get("AGENTTEAMS_MATRIX_SELF_HEAL_GRACE", "30")
)
# After a successful restart request, give the channel this much time to
# complete login + first sync before the next health check.
_RESTART_SETTLE_SECONDS = 30.0

_supervisor_task: Optional[asyncio.Task] = None


def _supervisor_marker_path() -> Optional[Path]:
    """PID-scoped marker so re-imported module instances do not spawn
    duplicate supervision tasks for the same process."""
    working_dir = os.environ.get("QWENPAW_WORKING_DIR", "").strip()
    if not working_dir:
        return None
    return Path(working_dir) / "workspaces" / "default" / (
        f".matrix-self-heal-supervisor-{os.getpid()}"
    )


def _app_base_url() -> str:
    port = os.environ.get("AGENTTEAMS_CONSOLE_PORT", "8088").strip() or "8088"
    return f"http://127.0.0.1:{port}/api"


def _agent_json_path() -> Optional[Path]:
    working_dir = os.environ.get("QWENPAW_WORKING_DIR", "").strip()
    if not working_dir:
        return None
    return Path(working_dir) / "workspaces" / "default" / "agent.json"


def _desired_channel_enabled() -> bool:
    """True when the agent config expects the matrix channel to be running."""
    path = _agent_json_path()
    if path is None:
        return False
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except Exception as exc:
        logger.debug("self-heal: cannot read %s: %s", path, exc)
        return False
    channels = data.get("channels") or {}
    cfg: Any = channels.get(CHANNEL_KEY) or {}
    if not isinstance(cfg, dict) or not cfg.get("enabled"):
        return False
    if not cfg.get("homeserver"):
        return False
    return bool(cfg.get("access_token") or cfg.get("password"))


async def _channel_reportedly_running(http: httpx.AsyncClient, base: str) -> bool:
    """Query the app health endpoint; True when healthy or inconclusive."""
    try:
        resp = await http.get(
            f"{base}/config/channels/{CHANNEL_KEY}/health", timeout=10
        )
    except Exception as exc:
        # Inconclusive (app not up / network blip): do not act on it.
        logger.warning("self-heal supervisor: health probe failed: %s", exc)
        return True
    if resp.status_code in (404, 503):
        return False
    if resp.status_code != 200:
        return True
    try:
        status = (resp.json() or {}).get("status")
    except Exception:
        return True
    return status == "healthy"


async def _request_channel_restart(http: httpx.AsyncClient, base: str) -> bool:
    try:
        resp = await http.post(
            f"{base}/config/channels/{CHANNEL_KEY}/restart", timeout=120
        )
    except Exception as exc:
        logger.warning(
            "MatrixChannel: self-heal supervisor: restart request failed: %s",
            exc,
        )
        return False
    if resp.status_code == 200:
        logger.info(
            "MatrixChannel: self-heal supervisor requested channel restart (HTTP 200) component=matrix"
        )
        return True
    logger.warning(
        "MatrixChannel: self-heal supervisor: restart endpoint returned HTTP %s: %s",
        resp.status_code,
        resp.text[:200],
    )
    return False


async def _supervise_loop() -> None:
    await asyncio.sleep(_INITIAL_GRACE_SECONDS)
    logger.info(
        "MatrixChannel: self-heal supervisor active (check every %ss, grace %ss) component=matrix",
        _CHECK_INTERVAL_SECONDS,
        _INITIAL_GRACE_SECONDS,
    )
    consecutive_failures = 0
    async with httpx.AsyncClient(follow_redirects=True) as http:
        base = _app_base_url()
        while True:
            try:
                if _desired_channel_enabled():
                    running = await _channel_reportedly_running(http, base)
                    if not running:
                        logger.warning(
                            "MatrixChannel: self-heal supervisor: channel enabled in config but not running; requesting restart component=matrix"
                        )
                        if await _request_channel_restart(http, base):
                            consecutive_failures = 0
                            await asyncio.sleep(_RESTART_SETTLE_SECONDS)
                            continue
                        consecutive_failures += 1
                    else:
                        consecutive_failures = 0
                else:
                    consecutive_failures = 0
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                logger.exception(
                    "MatrixChannel: self-heal supervisor iteration error: %s",
                    exc,
                )
                consecutive_failures += 1
            interval = min(
                _BACKOFF_CAP_SECONDS,
                _CHECK_INTERVAL_SECONDS * (2 ** min(consecutive_failures, 6)),
            )
            await asyncio.sleep(interval)


def start_supervisor() -> None:
    """Arm the process-level supervision task (idempotent).

    Safe to call from register() and/or from channel start(); the
    task is a process singleton guarded both in-memory and by a
    PID-scoped marker file (module instances are re-created on plugin
    reinstall = in-memory guard alone would allow duplicates).
    """
    global _supervisor_task
    if _supervisor_task is not None and not _supervisor_task.done():
        return
    marker = _supervisor_marker_path()
    if marker is not None:
        try:
            if marker.exists():
                logger.info(
                    "MatrixChannel: self-heal supervisor already armed by this process (marker %s) component=matrix",
                    marker,
                )
                return
        except Exception:
            pass
    try:
        loop = asyncio.get_running_loop()
    except RuntimeError:
        # WARNING (not DEBUG): a skipped supervisor = a silently deaf
        # channel = exactly the failure mode this module exists to
        # prevent (FLAP-DEFECT-20261123).
        logger.warning(
            "MatrixChannel: self-heal supervisor: no running event loop; "
            "supervisor NOT started component=matrix"
        )
        return
    _supervisor_task = loop.create_task(_supervise_loop())
    if marker is not None:
        try:
            marker.write_text(f"{os.getpid()}\n", encoding="utf-8")
        except Exception:
            pass


def stop_supervisor() -> None:
    """Shutdown-hook entry point: cancel the supervision task."""
    global _supervisor_task
    task = _supervisor_task
    _supervisor_task = None
    if task is not None and not task.done():
        task.cancel()
