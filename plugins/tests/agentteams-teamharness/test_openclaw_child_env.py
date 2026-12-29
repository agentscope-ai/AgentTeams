"""Check openclaw child credentials, role isolation and the exposed Worker tool set."""

from __future__ import annotations

import importlib
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
from contextlib import contextmanager
from pathlib import Path
from typing import Any

import pytest

REPO_ROOT = Path(__file__).resolve().parents[3]
BUNDLE = REPO_ROOT / "plugins" / "agentteams-teamharness"
OPENCLAW_ADAPTER = BUNDLE / "adapters" / "openclaw"
MCP_SERVER_PY = BUNDLE / "mcp" / "server.py"

ENV_VAR = "TEAMHARNESS_RUNTIME_CONFIG"
ALLOWLIST = (
    # state/runtime
    "TEAMHARNESS_RUNTIME_CONFIG",
    "TEAMHARNESS_SHARED_DIR",
    "AGENTTEAMS_SHARED_DIR",
    "AGENTTEAMS_STORAGE_PREFIX",
    "AGENTTEAMS_SHARED_STORAGE_PREFIX",
    "TEAMHARNESS_MATRIX_CONTEXT_FILE",
    # Matrix
    "AGENTTEAMS_MATRIX_URL",
    "AGENTTEAMS_WORKER_MATRIX_TOKEN",
    "AGENTTEAMS_WORKER_NAME",
    "AGENTTEAMS_MATRIX_USER_ID",
    "AGENTTEAMS_MATRIX_DOMAIN",
    # storage credentials
    "AGENTTEAMS_FS_ENDPOINT",
    "AGENTTEAMS_FS_ACCESS_KEY",
    "AGENTTEAMS_FS_SECRET_KEY",
)
ROLE_VARS = ("AGENTTEAMS_AGENT_ROLE", "AGENTTEAMS_WORKER_ROLE")
JUNK_VARS = ("TH_TEST_UNRELATED_JUNK", "ANOTHER_JUNK_VAR")
PULL_FAILED = "cannot pull authoritative project state from shared storage; retry"
ALIAS_NOT_CONFIGURED = (
    "storage alias agentteams is not configured; missing "
    "AGENTTEAMS_FS_ENDPOINT/AGENTTEAMS_FS_ACCESS_KEY/AGENTTEAMS_FS_SECRET_KEY"
)


def fake_parent_env(tmp_path: Path) -> dict:
    """The parent (worker) environment the OpenClaw runtime would carry:
    every allowlisted variable set to a synthetic value, plus unrelated
    junk and the role overrides the child must never see."""
    env = {
        ENV_VAR: str(tmp_path / "runtime.yaml"),
        "TEAMHARNESS_SHARED_DIR": str(tmp_path / "shared"),
        "AGENTTEAMS_SHARED_DIR": str(tmp_path / "shared2"),
        "AGENTTEAMS_STORAGE_PREFIX": "teams/team-a",
        "AGENTTEAMS_SHARED_STORAGE_PREFIX": "teams/team-a/shared",
        "TEAMHARNESS_MATRIX_CONTEXT_FILE": str(tmp_path / "matrix-context.json"),
        "AGENTTEAMS_MATRIX_URL": "http://127.0.0.1:1",
        "AGENTTEAMS_WORKER_MATRIX_TOKEN": "synthetic-worker-token-123",
        "AGENTTEAMS_WORKER_NAME": "worker-a",
        "AGENTTEAMS_MATRIX_USER_ID": "@worker-a:m.org",
        "AGENTTEAMS_MATRIX_DOMAIN": "m.org",
        "AGENTTEAMS_FS_ENDPOINT": "http://127.0.0.1:9000",
        "AGENTTEAMS_FS_ACCESS_KEY": "synthetic-minio-access",
        "AGENTTEAMS_FS_SECRET_KEY": "synthetic-minio-secret",
    }
    env.update(
        {
            JUNK_VARS[0]: "junk-value-1",
            JUNK_VARS[1]: "junk-value-2",
            "AGENTTEAMS_AGENT_ROLE": "override-leader",
            "AGENTTEAMS_WORKER_ROLE": "override-worker",
        }
    )
    return env


def _isolated_installer_env(home: Path, parent_env: dict) -> dict:
    """Deterministic installer env: HOME pinned, the OPENCLAW_* resolution
    variables and every allowlisted/role/junk variable scrubbed, then
    ``parent_env`` applied (OpenClaw has no documented dotenv file, so the
    installer env is the only resolvable source)."""
    env = dict(os.environ)
    env["HOME"] = str(home)
    for key in ("OPENCLAW_CONFIG", "OPENCLAW_CONFIG_PATH", "OPENCLAW_STATE_DIR", "OPENCLAW_HOME"):
        env.pop(key, None)
    for key in list(env):
        if key in ALLOWLIST or key in ROLE_VARS or key in JUNK_VARS:
            del env[key]
    env.update(parent_env)
    return env


def install_openclaw_entry(tmp_path: Path, parent_env: dict) -> dict:
    """Run the real installer into an isolated HOME under the fake parent
    env (which doubles as the installer env) and return the generated
    ``mcp.servers.teamharness`` entry."""
    home = tmp_path / "home"
    (home / ".openclaw").mkdir(parents=True, exist_ok=True)
    env = _isolated_installer_env(home, parent_env)
    config = home / ".openclaw" / "openclaw.json"
    result = subprocess.run(
        [
            "bash",
            str(OPENCLAW_ADAPTER / "install.sh"),
            "--config",
            str(config),
        ],
        capture_output=True,
        text=True,
        env=env,
        timeout=120,
    )
    assert result.returncode == 0, result.stderr
    data = json.loads(config.read_text())
    return data["mcp"]["servers"]["teamharness"]


def _expand_openclaw_ref(value: Any, parent_env: dict) -> Any:
    """Mirror of ``src/config/env-substitution.ts`` (the pinned runtime's
    config-load stage): expand ``${VAR}`` from the parent environment,
    keeping the literal placeholder when the variable is unset (uppercase
    names, as in the upstream implementation)."""
    if isinstance(value, str):
        return re.sub(
            r"\$\{([A-Z][A-Z0-9_]*)\}",
            lambda m: parent_env.get(m.group(1), m.group(0)),
            value,
        )
    return value


def build_openclaw_child_env_repro(entry: dict, parent_env: dict) -> dict:
    """Faithful local reproduction of the OpenClaw MCP child env: the
    entry's ``env`` map is expanded from the parent environment and the
    spawned server receives exactly that map — nothing else from the
    parent crosses the boundary (no safe-baseline inheritance, no role
    overrides, no whole-env pass-through)."""
    child = {}
    for key, value in (entry.get("env") or {}).items():
        expanded = _expand_openclaw_ref(value, parent_env)
        if isinstance(expanded, str):
            child[key] = expanded
    return child


def _find_openclaw_cli() -> tuple[list[str], str] | None:
    """The real OpenClaw CLI (its config/env-substitution stage), or None.

    Lookup order: ``OPENCLAW_BIN``, ``openclaw`` on PATH, then a runnable
    CLI entry under ``OPENCLAW_SDK_ROOT`` (a checkout or npm package, run
    through node). There is no importable Python module — the SDK is the
    TypeScript runtime, so the CLI is the unit under test."""
    binary = os.environ.get("OPENCLAW_BIN", "").strip()
    if binary and Path(binary).is_file():
        return [binary], "OPENCLAW_BIN"
    on_path = shutil.which("openclaw")
    if on_path:
        return [on_path], "openclaw on PATH"
    root = os.environ.get("OPENCLAW_SDK_ROOT", "").strip()
    if root:
        node = shutil.which("node")
        if node:
            for candidate in (
                "bin/openclaw.js",
                "dist/cli.js",
                "openclaw.js",
                "openclaw.mjs",
                "cli.js",
            ):
                entry = Path(root) / candidate
                if entry.is_file():
                    return [node, str(entry)], f"OPENCLAW_SDK_ROOT ({candidate})"
    return None


@contextmanager
def _environ(replacement: dict):
    """Replace os.environ wholesale (the in-process MCP server sees
    exactly this env, like the spawned child would) and restore it."""
    saved = dict(os.environ)
    os.environ.clear()
    os.environ.update(replacement)
    try:
        yield
    finally:
        os.environ.clear()
        os.environ.update(saved)


def _load_mcp_server(module_name: str):
    """Load a fresh copy of mcp/server.py (each test drives its own
    instance; refs.bind points call-time lookups at it)."""
    # Evict a foreign top-level `mcp` package (e.g. the MCP-protocol SDK
    # that another test's imports may have pulled in) so
    # `from mcp.artifact import ...` inside server.py resolves to this
    # bundle's package.
    bound = sys.modules.get("mcp")
    bound_file = str(getattr(bound, "__file__", "") or "")
    if bound is not None and not Path(bound_file).resolve().is_relative_to((BUNDLE / "mcp").resolve()):
        for name in [n for n in sys.modules if n == "mcp" or n.startswith("mcp.")]:
            del sys.modules[name]
    spec = importlib.util.spec_from_file_location(module_name, MCP_SERVER_PY)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _mcp_call(server: Any, name: str, arguments: dict) -> dict:
    result = server.call_tool(name, arguments)
    return json.loads(result["content"][0]["text"])


def test_entry_env_is_exactly_the_resolvable_allowlist(tmp_path):
    """Entry shape: a clean installer env carries only the runtime-config
    reference; an installer env with every allowlisted var set carries
    exactly those ${NAME} references — no literal values, no role
    overrides, no unrelated variables."""
    # 1. clean installer env (every allowlisted/role/junk var scrubbed)
    entry = install_openclaw_entry(tmp_path, {})
    assert entry["env"] == {ENV_VAR: "${" + ENV_VAR + "}"}

    # 2. every allowlisted var set (plus junk and role overrides that
    #    must stay out)
    parent_env = fake_parent_env(tmp_path)
    entry = install_openclaw_entry(tmp_path, parent_env)
    assert set(entry["env"]) == set(ALLOWLIST)
    for name in ALLOWLIST:
        assert entry["env"][name] == "${" + name + "}"
    raw = (tmp_path / "home" / ".openclaw" / "openclaw.json").read_text()
    for name in ALLOWLIST:
        assert parent_env[name] not in raw, f"literal value of {name} written into config"
    for name in ROLE_VARS + JUNK_VARS:
        assert name not in raw, f"excluded variable {name} projected into the entry"


# ---------------------------------------------------------------------------
# 2. faithful child-env filter behaviour (local reproduction of the SDK)
# ---------------------------------------------------------------------------


def test_faithful_openclaw_child_env_keeps_only_allowlisted_values(tmp_path):
    parent_env = fake_parent_env(tmp_path)
    entry = install_openclaw_entry(tmp_path, parent_env)
    child = build_openclaw_child_env_repro(entry, parent_env)

    # exactly the allowlisted variables, resolved from the parent env —
    # nothing else from the parent crosses the boundary
    assert set(child) == set(ALLOWLIST)
    for name in ALLOWLIST:
        assert child[name] == parent_env[name]
    # role overrides and unrelated junk stay out of the child
    for name in ROLE_VARS + JUNK_VARS:
        assert name not in child
    # the entry itself carries references only — no literal values
    for name in ALLOWLIST:
        assert parent_env[name] not in entry["env"].values()


# ---------------------------------------------------------------------------
# 3. real SDK path (openclaw CLI, when available)
# ---------------------------------------------------------------------------


REQUIRE_NATIVE_ENV = "AGENTTEAMS_TEST_REQUIRE_NATIVE_SDK"
#: The two allowlisted variables that carry credentials: the public CLI
#: readback resolves them and then REDACTES them in its output.
SECRET_VARS = ("AGENTTEAMS_WORKER_MATRIX_TOKEN", "AGENTTEAMS_FS_SECRET_KEY")
REDACTED = "__OPENCLAW_REDACTED__"


def _require_native_sdk() -> bool:
    """CI sets this on the job that installs a pinned SDK: a configured
    native runtime that cannot run must FAIL that job instead of skipping."""
    return os.environ.get(REQUIRE_NATIVE_ENV, "").strip() == "1"


def _skip_or_fail(reason: str) -> None:
    if _require_native_sdk():
        pytest.fail(f"{reason} (required by {REQUIRE_NATIVE_ENV}=1)")
    pytest.skip(reason)


def _openclaw_sdk_root(argv_prefix: list[str]) -> Path | None:
    """The installed OpenClaw package root (the directory with package.json),
    derived from OPENCLAW_SDK_ROOT or the resolved CLI entry."""
    root = os.environ.get("OPENCLAW_SDK_ROOT", "").strip()
    if root:
        candidate = Path(root)
        if (candidate / "package.json").is_file():
            return candidate
    try:
        entry = Path(argv_prefix[0]).resolve()
    except OSError:
        return None
    for parent in entry.parents:
        pkg = parent / "package.json"
        if pkg.is_file():
            try:
                data = json.loads(pkg.read_text(encoding="utf-8"))
            except (OSError, json.JSONDecodeError):
                return None
            if data.get("name") == "openclaw":
                return parent
    return None


_SDK_RESOLVE_JS = r"""
const fs = require('fs');
const path = require('path');
const url = require('url');
const pkgRoot = process.argv[2];
const configPath = process.argv[3];
(async () => {
  const dist = path.join(pkgRoot, 'dist');
  const candidates = fs.existsSync(dist)
    ? fs.readdirSync(dist).filter((f) => /^env-substitution-.*\.js$/.test(f)).sort()
    : [];
  if (!candidates.length) { console.error('no env-substitution module in ' + dist); process.exit(2); }
  const mod = await import(url.pathToFileURL(path.join(dist, candidates[candidates.length - 1])).href);
  const resolve = mod.r || mod.resolveConfigEnvVars;
  if (typeof resolve !== 'function') { console.error('no resolver export'); process.exit(3); }
  const cfg = JSON.parse(fs.readFileSync(configPath, 'utf8'));
  const resolved = resolve(cfg, process.env);
  const server = (resolved.mcp && resolved.mcp.servers && resolved.mcp.servers.teamharness) || {};
  process.stdout.write(JSON.stringify(server.env || {}));
})().catch((err) => { console.error(String(err && err.stack ? err.stack : err)); process.exit(4); });
"""


def _sdk_resolved_env(pkg_root: Path, config: Path, parent_env: dict) -> dict:
    """Resolve ``${VAR}`` through the SDK's OWN config loader (the runtime
    path), never through the redacting public CLI readback."""
    node = shutil.which("node")
    assert node, "node is required to drive the OpenClaw SDK loader"
    harness = config.parent / "resolve-env.harness.js"
    harness.write_text(_SDK_RESOLVE_JS, encoding="utf-8")
    env = dict(parent_env)
    result = subprocess.run(
        [node, str(harness), str(pkg_root), str(config)],
        capture_output=True,
        text=True,
        env=env,
        timeout=120,
    )
    if result.returncode != 0:
        _skip_or_fail(
            f"OpenClaw SDK config loader could not resolve the entry "
            f"(exit {result.returncode}): {result.stderr.strip()[:400]}"
        )
    return json.loads(result.stdout or "{}")


def _child_env_probe(env: dict) -> dict:
    """The child-process boundary: spawn exactly the resolved entry env and
    read back what the child actually sees."""
    result = subprocess.run(
        [
            sys.executable,
            "-c",
            "import json, os; print(json.dumps(dict(os.environ)))",
        ],
        capture_output=True,
        text=True,
        env=dict(env),
        timeout=60,
    )
    assert result.returncode == 0, result.stderr
    return json.loads(result.stdout or "{}")


def test_real_openclaw_config_readback_keeps_only_allowlisted_values(tmp_path):
    cli = _find_openclaw_cli()
    if cli is None:
        _skip_or_fail(
            "no OpenClaw SDK available for the real-SDK child-env regression "
            "(set OPENCLAW_BIN or OPENCLAW_SDK_ROOT, or put openclaw on PATH; "
            "CI installs openclaw@2026.4.14)"
        )
    argv_prefix, source = cli
    parent_env = fake_parent_env(tmp_path)
    install_openclaw_entry(tmp_path, parent_env)

    # The runtime expands ${VAR} from the process environment at config
    # load (src/config/env-substitution.ts); point the CLI at the isolated
    # HOME and run it under the fake parent env.
    home = tmp_path / "home"
    config = home / ".openclaw" / "openclaw.json"
    env = _isolated_installer_env(home, parent_env)
    env["OPENCLAW_CONFIG_PATH"] = str(config)
    result = subprocess.run(
        [*argv_prefix, "config", "get", "mcp.servers.teamharness", "--json"],
        capture_output=True,
        text=True,
        env=env,
        timeout=120,
    )
    if result.returncode != 0:
        _skip_or_fail(
            f"openclaw CLI ({source}) `config get` failed "
            f"(signature drift from the pinned runtime?): "
            f"{result.stderr.strip()[:400]}"
        )
    text = result.stdout
    try:
        payload = json.loads(text)
    except json.JSONDecodeError:
        start, end = text.find("{"), text.rfind("}")
        assert start != -1 and end > start, f"no JSON object in openclaw output:\n{text}"
        payload = json.loads(text[start : end + 1])
    if isinstance(payload, dict) and isinstance(payload.get("mcp"), dict):
        server = payload["mcp"].get("servers", {}).get("teamharness")
    else:
        server = payload
    readback = server.get("env") if isinstance(server, dict) else None
    assert isinstance(readback, dict), (
        f"no env map in the real-SDK readback:\n{json.dumps(payload, indent=2)}"
    )
    # 1) The public CLI readback is not a credential-bearing runtime config:
    #    the secrets resolve and are then REDACTED (the previous round
    #    compared them to the literal values and failed on that behaviour).
    for name in SECRET_VARS:
        assert parent_env[name] not in text, (
            f"{name} leaked its literal value into the public CLI readback"
        )
        assert readback.get(name) == REDACTED, (
            f"{name} should be redacted in the CLI readback, got "
            f"{readback.get(name)!r}"
        )
    # 2) Every non-secret allowlisted value still resolves, and the role
    #    overrides / unrelated junk never appear.
    for name in ALLOWLIST:
        if name in SECRET_VARS:
            continue
        assert readback.get(name) == parent_env[name], (
            f"{name} missing or wrong in the real-SDK readback: "
            f"{readback.get(name)!r}"
        )
    for name in ROLE_VARS + JUNK_VARS:
        assert name not in readback

    # 3) The SECRETS resolve through the SDK's own config loader (the
    #    runtime's path), not through the redacting CLI.
    pkg_root = _openclaw_sdk_root(argv_prefix)
    if pkg_root is None:
        _skip_or_fail(
            "could not locate the installed OpenClaw package (package.json "
            "with name=openclaw) for the SDK loader stage"
        )
    resolved = _sdk_resolved_env(pkg_root, config, parent_env)
    for name in ALLOWLIST:
        assert resolved.get(name) == parent_env[name], (
            f"{name} not resolved by the real SDK config loader: "
            f"{resolved.get(name)!r}"
        )
    for name in ROLE_VARS + JUNK_VARS:
        assert name not in resolved

    # 4) The child-process boundary: the resolved entry env is exactly what
    #    the MCP child would receive.
    child_env = _child_env_probe(resolved)
    for name in ALLOWLIST:
        assert child_env.get(name) == parent_env[name], (
            f"{name} missing in the spawned child env: {child_env.get(name)!r}"
        )
    for name in ROLE_VARS + JUNK_VARS:
        assert name not in child_env


def test_worker_context_from_projected_child_env(tmp_path):
    parent = fake_parent_env(tmp_path)
    entry = install_openclaw_entry(tmp_path, parent)
    child = build_openclaw_child_env_repro(entry, parent)
    Path(child["TEAMHARNESS_RUNTIME_CONFIG"]).write_text(json.dumps({"member": {"role": "worker"}}))
    with _environ(child):
        server = _load_mcp_server("worker_roles_openclaw")
        assert {tool["name"] for tool in server.list_tools()} == {"health", "filesync", "artifact", "task"}
        for name in ("projectflow", "roomflow", "build_review_context", "taskflow"):
            denied = _mcp_call(server, name, {"role": "leader"})
            assert not denied["ok"] and denied["error"] in {"forbidden_tool", "unknown_tool"}
