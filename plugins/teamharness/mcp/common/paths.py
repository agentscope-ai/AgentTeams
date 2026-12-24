# workspace/project/task path computation (-a2: real module)
from __future__ import annotations

import os

import sys

from pathlib import Path

from typing import Any

from .config import _load_runtime_config, _section


# Per-agent harness workspace root, injected by the controller for workers
# and managers (/root/agentteams-fs/agents/<name>, /root/manager-workspace).
# It pins the runtime's own workspace: one root per agent, distinct from the
# shared tree (global shared/ or team-scoped teams/<team>/shared) and from
# the human space (humans/<h>/ is controller-API only).
HARNESS_WORKSPACE_DIR_ENV = "AGENTTEAMS_HARNESS_WORKSPACE_DIR"

# Shared-tree roots exported by the runtime processes (QwenPaw, DSH, Pi,
# OpenClaw, Hermes). The controller does not inject these: each runtime
# derives them from runtime.yaml storage.sharedPrefix.
SHARED_DIR_ENVS = ("TEAMHARNESS_SHARED_DIR", "AGENTTEAMS_SHARED_DIR")

# Runtime-specific agent workspace envs used to locate governance files:
# QwenPaw exports AGENT_WORKSPACE (and QWENPAW_WORKING_DIR), DSH/Pi export
# TEAMHARNESS_WORKSPACE. OpenClaw/Hermes keep SOUL.md/AGENTS.md at the
# harness root itself.
RUNTIME_WORKSPACE_ENVS = ("AGENT_WORKSPACE", "TEAMHARNESS_WORKSPACE")


def _storage_root_prefix() -> str:
    return os.getenv("AGENTTEAMS_STORAGE_PREFIX", "").strip().strip("/")


def _with_storage_root(prefix: str) -> str:
    clean = (prefix or "").strip().strip("/")
    root = _storage_root_prefix()
    if not root:
        return clean
    if not clean:
        return root
    if clean == root or clean.startswith(f"{root}/"):
        return clean
    return f"{root}/{clean}"


def _env_path(name: str) -> Path | None:
    raw = os.getenv(name, "").strip()
    return Path(raw).expanduser() if raw else None


def _harness_workspace_dir() -> Path | None:
    """The controller-injected per-agent harness root, when configured."""
    return _env_path(HARNESS_WORKSPACE_DIR_ENV)


def _harness_workspace_configured() -> bool:
    return _harness_workspace_dir() is not None


def _shared_env_dir() -> Path | None:
    for key in SHARED_DIR_ENVS:
        value = _env_path(key)
        if value is not None:
            return value
    return None


def _same_path(left: Path | None, right: Path | None) -> bool:
    if left is None or right is None:
        return False
    try:
        return left.resolve() == right.resolve()
    except (OSError, RuntimeError):
        return left == right


def _default_workspace_dir() -> str:
    """Derive workspace dir from environment.

    Precedence: the controller-injected harness root
    (``AGENTTEAMS_HARNESS_WORKSPACE_DIR``), then the legacy derivation from
    the runtime shared dir's parent (``TEAMHARNESS_SHARED_DIR`` /
    ``AGENTTEAMS_SHARED_DIR``), then the runtime working dir
    (``QWENPAW_WORKING_DIR`` / ``COPAW_WORKING_DIR``).
    """
    harness = _harness_workspace_dir()
    if harness is not None:
        return str(harness)
    shared_dir = _shared_env_dir()
    if shared_dir is not None:
        return str(shared_dir.parent)
    for env_key in ("QWENPAW_WORKING_DIR", "COPAW_WORKING_DIR"):
        working_dir = _env_path(env_key)
        if working_dir is not None:
            return str(working_dir / "workspaces" / "default")
    return ""


def _default_shared_prefix() -> str:
    """Derive the in-bucket shared prefix from environment or runtime.yaml.

    The result must match the object key the filesync layer actually writes:
    ``qwenpaw_worker.sync`` mirrors the shared dir under the worker's
    ``shared_prefix`` (the controller's runtime.yaml
    ``storage.sharedPrefix`` / ``storage.globalSharedPrefix``) with no
    storage-root prefix.  Runtime-derived prefixes are in-bucket paths as
    written; on agent containers ``AGENTTEAMS_STORAGE_PREFIX`` is an mc
    alias path (``alias/bucket``), not an in-bucket prefix, so it must only
    be a last resort for standalone deployments without a runtime.yaml.
    """
    configured = os.getenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", "").strip()
    if configured:
        return _with_storage_root(configured)
    storage = _section(_load_runtime_config(), "storage")
    for key in ("sharedPrefix", "globalSharedPrefix"):
        value = str(storage.get(key) or "").strip()
        if value:
            return value.strip("/")
    storage_prefix = _storage_root_prefix()
    if storage_prefix:
        return f"{storage_prefix}/shared"
    return "shared"


def _default_global_shared_prefix() -> str:
    """Derive global-shared storage prefix from environment or runtime.yaml."""
    storage = _section(_load_runtime_config(), "storage")
    prefix = str(storage.get("globalSharedPrefix") or "").strip()
    if prefix:
        return _with_storage_root(prefix)
    storage_prefix = _storage_root_prefix()
    if storage_prefix:
        return f"{storage_prefix}/shared"
    return "shared"


def _workspace_dir(arguments: dict[str, Any]) -> Path:
    value = str(arguments.get("workspaceDir") or "").strip()
    if not value:
        value = _default_workspace_dir()
    if not value:
        raise ValueError("workspaceDir is required")
    return Path(value).expanduser()


def _optional_workspace_dir(arguments: dict[str, Any]) -> Path | None:
    value = str(arguments.get("workspaceDir") or "").strip()
    if not value:
        value = _default_workspace_dir()
    return Path(value).expanduser() if value else None


def _explicit_workspace_dir(arguments: dict[str, Any]) -> Path | None:
    value = str(arguments.get("workspaceDir") or "").strip()
    return Path(value).expanduser() if value else None


def _optional_shared_root(arguments: dict[str, Any]) -> Path | None:
    """Local root of the shared tree, or None when no workspace resolves.

    An explicit ``workspaceDir`` argument keeps its historical meaning of a
    self-contained workspace (``<workspaceDir>/shared``); when the caller
    passes the pinned harness root instead, the runtime's shared env (or
    ``<harness>/shared``) is the shared tree. With no argument the runtime's
    shared env wins, so a per-agent harness root still resolves team-scoped
    tasks under ``teams/<team>/shared``; the last fallback is
    ``<workspaceDir>/shared``.
    """
    explicit = _explicit_workspace_dir(arguments)
    if explicit is not None:
        harness = _harness_workspace_dir()
        if harness is not None and _same_path(explicit, harness):
            shared = _shared_env_dir()
            return shared if shared is not None else explicit / "shared"
        return explicit / "shared"
    shared = _shared_env_dir()
    if shared is not None:
        return shared
    workspace = _optional_workspace_dir(arguments)
    return workspace / "shared" if workspace is not None else None


def _shared_root(arguments: dict[str, Any]) -> Path:
    root = _optional_shared_root(arguments)
    if root is None:
        raise ValueError("workspaceDir is required")
    return root


def _has_governance_files(directory: Path) -> bool:
    try:
        from ..lifecycle.policy_effects import GOVERNANCE_FILES
    except Exception:
        try:
            from mcp.lifecycle.policy_effects import GOVERNANCE_FILES
        except Exception:
            return False
    return any((directory / name).is_file() for name in GOVERNANCE_FILES)


def _runtime_governance_root(harness: Path) -> Path:
    """Locate the runtime's governance root under the harness root.

    QwenPaw materializes SOUL.md/AGENTS.md in its agent workspace
    (``$AGENT_WORKSPACE`` = ``<harness>/.qwenpaw/workspaces/default``, whose
    ``shared`` entry links to the resolved shared tree); DSH/Pi use
    ``$TEAMHARNESS_WORKSPACE`` (``<harness>/workspace``); OpenClaw/Hermes
    keep the governance files at the harness root. Runtime envs are
    authoritative; directory heuristics cover a harness process that did not
    inherit them (the QwenPaw MCP child carries QWENPAW_WORKING_DIR but not
    AGENT_WORKSPACE).
    """
    for key in RUNTIME_WORKSPACE_ENVS:
        value = _env_path(key)
        if value is not None:
            return value
    working = _env_path("QWENPAW_WORKING_DIR")
    if working is not None:
        candidate = working / "workspaces" / "default"
        if candidate.is_dir():
            return candidate
    qwenpaw_default = harness / ".qwenpaw" / "workspaces" / "default"
    if qwenpaw_default.is_dir():
        return qwenpaw_default
    dsh_workspace = harness / "workspace"
    if dsh_workspace.is_dir() and _has_governance_files(dsh_workspace):
        return dsh_workspace
    return harness


def _optional_governance_root(arguments: dict[str, Any]) -> Path | None:
    """Directory whose root holds the governance files for policy_fingerprint.

    When the controller pinned the harness workspace
    (``AGENTTEAMS_HARNESS_WORKSPACE_DIR``), the governance root is derived
    from that pinned root and the runtime's own workspace env; a divergent
    ``workspaceDir`` argument does not move the policy fence (it is logged
    and ignored for governance, so a stale/FS-root argument cannot silence
    the mandate). Without the pinned env, an explicit ``workspaceDir`` keeps
    the legacy meaning (the caller points at the governance root), and the
    old env chain is the fallback.
    """
    harness = _harness_workspace_dir()
    explicit = _explicit_workspace_dir(arguments)
    if harness is not None:
        governance = _runtime_governance_root(harness)
        if explicit is not None and not _same_path(explicit, governance) and not _same_path(explicit, harness):
            print(
                f"teamharness: workspaceDir {explicit} ignored for the policy fence; "
                f"{HARNESS_WORKSPACE_DIR_ENV} pins the harness root {harness} "
                f"(governance root {governance})",
                file=sys.stderr,
            )
        return governance
    if explicit is not None:
        return explicit
    return _optional_workspace_dir(arguments)


def _governance_root(arguments: dict[str, Any]) -> Path:
    root = _optional_governance_root(arguments)
    if root is None:
        raise ValueError("workspaceDir is required")
    return root


def _project_dir(arguments: dict[str, Any], project_id: str) -> Path:
    return _shared_root(arguments) / "projects" / project_id


def _task_dir(arguments: dict[str, Any], task_id: str) -> Path:
    return _shared_root(arguments) / "tasks" / task_id


def _project_state_path(arguments: dict[str, Any], project_id: str) -> Path:
    return _project_dir(arguments, project_id) / "meta.json"


def _task_state_path(arguments: dict[str, Any], task_id: str) -> Path:
    return _task_dir(arguments, task_id) / "meta.json"


def _task_result_path(arguments: dict[str, Any], task_id: str, source: str | None = None) -> tuple[str, Path]:
    """Resolve one canonical report, confined to this task's writable outputs."""
    prefix = f"shared/tasks/{task_id}/"
    source = prefix + "result.md" if source is None else source
    if (not isinstance(source, str) or not source.startswith(prefix) or "\\" in source
            or source.strip() != source or any(ord(char) < 32 or ord(char) == 127 for char in source)):
        raise ValueError("resultPath must be a file under the current task directory")
    relative = Path(source[len(prefix):])
    if (not relative.parts or relative.as_posix() != source[len(prefix):]
            or ".." in relative.parts or relative.parts[0] in {"meta.json", "spec.md", "base", "inputs"}):
        raise ValueError("resultPath must name a writable task report, not protocol or input files")
    directory = _task_dir(arguments, task_id)
    local = directory / relative
    if directory.is_symlink() or not local.resolve().is_relative_to(directory.resolve()):
        raise ValueError("resultPath must stay inside the current task directory")
    for part in (local, *local.parents):
        if part == directory:
            break
        if part.is_symlink():
            raise ValueError("resultPath must not follow symbolic links")
    return source, local
