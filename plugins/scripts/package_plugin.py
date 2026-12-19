#!/usr/bin/env python3
"""Deterministic TeamHarness plugin packager (Python port of package-plugin.rb).

The host carrying this checkout has no Ruby toolchain, so the packager is
provided as a Python port. It reproduces the Ruby packager's artifact
semantics (staging copy of package.include, generated-file pruning,
tar.gz entry layout, sha256sums.txt, release-manifest.json) so the output
is interchangeable with a package-plugin.rb build.

Usage:
    python3 plugins/scripts/package_plugin.py [manifest.yaml]

Environment:
    OUT_DIR   output directory (default: <repo_root>/dist/plugins)
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

import yaml

SEMVER_RE = re.compile(r"^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$")
ZIP_EXCLUDED_DIRS = ("__pycache__", "tests", "state")


def fail(message: str) -> None:
    print(f"ERROR: {message}", file=sys.stderr)
    sys.exit(1)


def assert_file(path: Path) -> None:
    if not path.is_file():
        fail(f"missing file: {path}")


def assert_dir(path: Path) -> None:
    if not path.is_dir():
        fail(f"missing directory: {path}")


def validate_manifest(manifest_path: Path, plugin_root: Path, plugins_root: Path, manifest: dict) -> None:
    """Port of validate-plugin.rb field checks + the shared schema form rule."""
    if manifest.get("apiVersion") != "agentteams.agentteam/v1alpha1":
        fail("apiVersion must match existing plugin manifest API version agentteams.agentteam/v1alpha1")
    if manifest.get("kind") != "AgentTeamPlugin":
        fail("kind must be AgentTeamPlugin")

    metadata = manifest.get("metadata")
    if not isinstance(metadata, dict):
        fail("metadata is required")
    name = str(metadata.get("name") or "")
    version = str(metadata.get("version") or "")
    if not name:
        fail("metadata.name is required")
    if "+" in version:
        fail("build metadata is not supported for plugin releases")
    if not SEMVER_RE.match(version):
        fail("metadata.version must be semver")

    schemas_dir = plugins_root / "schemas"
    assert_file(schemas_dir / "plugin.schema.json")
    assert_file(schemas_dir / "bundle.schema.json")
    validator = Path(__file__).resolve().parent / "validate_manifest.py"
    result = subprocess.run(
        [sys.executable, str(validator), str(manifest_path), str(schemas_dir)],
        capture_output=True,
        text=True,
    )
    if result.returncode != 0:
        fail(f"schema validation failed:\n{result.stdout}{result.stderr}")

    package = manifest.get("package")
    if not isinstance(package, dict):
        fail("package is required")
    includes = package.get("include")
    if not isinstance(includes, list):
        fail("package.include is required")
    for entry in includes:
        if not (plugin_root / entry).exists():
            fail(f"package include missing: {plugin_root / entry}")

    if "entry" in manifest:
        requires = manifest.get("requires")
        if not isinstance(requires, dict):
            fail("requires is required for entry plugins")
        if not str(requires.get("qwenpaw") or ""):
            fail("requires.qwenpaw is required and must be non-empty")
        entry = manifest.get("entry")
        if not isinstance(entry, dict):
            fail("entry must be a map")
        if not str(entry.get("backend") or ""):
            fail("entry.backend is required and must be non-empty")
        if not str(entry.get("frontend") or ""):
            fail("entry.frontend is required and must be non-empty")
        assert_file(plugin_root / entry["backend"])
        assert_file(plugin_root / entry["frontend"])
        if not str(manifest.get("runtime") or ""):
            fail("runtime is required and must be non-empty")
    elif "adapters" in manifest and not any(k in manifest for k in ("prompts", "skills", "mcp")):
        requires = manifest.get("requires")
        if not isinstance(requires, dict):
            fail("requires is required for bundle plugins")
        for key in ("agentteams", "contracts", "tool_schema"):
            if not str(requires.get(key) or ""):
                fail(f"requires.{key} is required and must be non-empty")
        adapters = manifest.get("adapters")
        if not isinstance(adapters, list):
            fail("adapters must be an array")
        if not adapters:
            fail("bundle plugins must declare at least one adapter")
    else:
        if "requires" in manifest:
            requires = manifest["requires"]
            if not isinstance(requires, dict):
                fail("requires must be a map")
            for key in ("agentteams", "contracts", "tool_schema"):
                if not str(requires.get(key) or ""):
                    fail(f"requires.{key} is required and must be non-empty")

        prompts = manifest.get("prompts")
        if not isinstance(prompts, dict):
            fail("prompts is required")
        assert_file(plugin_root / prompts.get("team", "")) if "team" in prompts else fail("prompts.team is required")
        agent_prompts = prompts.get("agent")
        if not isinstance(agent_prompts, dict):
            fail("prompts.agent is required")
        for path in agent_prompts.values():
            assert_file(plugin_root / path)
        manager_prompts = prompts.get("manager")
        if not isinstance(manager_prompts, dict):
            fail("prompts.manager is required")
        for path in manager_prompts.values():
            assert_file(plugin_root / path)

        skill_ids: list[str] = []
        skills = manifest.get("skills")
        if not isinstance(skills, dict):
            fail("skills is required")
        for group, entries in skills.items():
            if not isinstance(entries, list):
                fail(f"skills.{group} must be an array")
            for entry in entries:
                skill_id = entry.get("id") if isinstance(entry, dict) else None
                if not skill_id:
                    fail(f"skill id is required in {group}")
                path = plugin_root / entry.get("path", "")
                assert_dir(path)
                assert_file(path / "SKILL.md")
                skill_ids.append(skill_id)
        duplicates = sorted({s for s in skill_ids if skill_ids.count(s) > 1})
        if duplicates:
            fail(f"duplicate skill ids: {', '.join(duplicates)}")

        mcp = manifest.get("mcp")
        if not isinstance(mcp, dict):
            fail("mcp is required")
        servers = mcp.get("servers")
        if not isinstance(servers, list):
            fail("mcp.servers is required")
        for server in servers:
            server_id = server.get("id") if isinstance(server, dict) else None
            if not server_id:
                fail("mcp server id is required")
            for arg in server.get("args", []):
                if str(arg).endswith(".py"):
                    assert_file(plugin_root / arg)

    if "hooks" in manifest:
        fail("top-level hooks are not part of TeamHarness plugin contract; put runtime hooks under adapters")


def copy_entry(plugin_root: Path, staging_root: Path, entry: str) -> None:
    src = plugin_root / entry
    if not src.exists():
        fail(f"package include missing: {src}")
    dst = staging_root / entry
    if src.is_dir():
        shutil.copytree(src, dst, dirs_exist_ok=True)
    else:
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, dst)


def prune_generated(path: Path) -> None:
    for item in path.rglob("*"):
        if item.name == "__pycache__" or item.name == ".DS_Store" or item.name.endswith(".pyc"):
            if item.is_dir():
                shutil.rmtree(item)
            else:
                item.unlink()


def zip_excluded(rel: str) -> bool:
    parts = rel.split(os.sep)
    return (
        any(part in ZIP_EXCLUDED_DIRS for part in parts)
        or parts[-1].endswith(".pyc")
        or parts[-1].endswith(".log")
    )


def main() -> None:
    manifest_path = Path(sys.argv[1]).resolve() if sys.argv[1:] else Path("plugins/teamharness/plugin.yaml").resolve()
    plugin_root = manifest_path.parent
    plugins_root = plugin_root.parent
    repo_root = plugin_root
    for parent in [plugin_root, *plugin_root.parents]:
        if (parent / ".git").exists():
            repo_root = parent
            break
    out_dir = Path(os.environ.get("OUT_DIR") or (repo_root / "dist" / "plugins")).resolve()

    assert_file(manifest_path)
    try:
        manifest = yaml.safe_load(manifest_path.read_text(encoding="utf-8"))
    except yaml.YAMLError as exc:
        fail(f"invalid yaml {manifest_path}: {exc}")
    if not isinstance(manifest, dict):
        fail(f"invalid yaml {manifest_path}: manifest is not a mapping")

    validate_manifest(manifest_path, plugin_root, plugins_root, manifest)
    print(f"ok: {manifest['metadata']['name']} {manifest['metadata']['version']}")

    metadata = manifest["metadata"]
    name = str(metadata["name"])
    version = str(metadata.get("version") or "")
    requires = metadata.get("requires") or manifest.get("requires") or {}
    includes = manifest["package"]["include"]

    out_dir.mkdir(parents=True, exist_ok=True)
    out_path = out_dir / f"{name}.tar.gz"
    if out_path.exists():
        out_path.unlink()

    file_count = 0
    with tempfile.TemporaryDirectory(prefix="teamharness-plugin-") as tmp:
        staging = Path(tmp) / name
        staging.mkdir()
        for entry in includes:
            copy_entry(plugin_root, staging, entry)
        prune_generated(staging)

        file_count = 0
        with tarfile.open(out_path, "w:gz") as tar:
            for dirpath, dirnames, filenames in os.walk(staging):
                dirnames[:] = [d for d in dirnames if d not in ("__pycache__", ".DS_Store")]
                base = Path(dirpath)
                for filename in sorted(filenames):
                    if filename == ".DS_Store" or filename.startswith("._") or filename.endswith(".pyc"):
                        continue
                    rel = os.path.relpath(str(base / filename), str(staging))
                    if zip_excluded(rel):
                        continue
                    tar.add(str(base / filename), arcname=rel)
                    file_count += 1

        artifact_paths = [str(out_path)]

        # The bundle tar.gz is runtime-neutral; the QwenPaw-installable artifact is
        # produced by the adapter build script when it exists.
        adapter_build = plugin_root / "adapters" / "qwenpaw" / "scripts" / "build-qwenpaw-plugin.rb"
        if adapter_build.is_file():
            with tempfile.TemporaryDirectory(prefix="qwenpaw-artifacts-") as art_tmp:
                result = subprocess.run(
                    ["ruby", str(adapter_build)],
                    capture_output=True,
                    text=True,
                    env={**os.environ, "OUT_DIR": art_tmp},
                )
                if result.returncode != 0:
                    fail(f"qwenpaw adapter build failed: {result.stderr}{result.stdout}")
                archives = sorted(Path(art_tmp).glob("*.zip"))
                if not archives:
                    fail("qwenpaw adapter build produced no ZIP")
                for archive in archives:
                    shutil.copy2(archive, out_dir / archive.name)
                    artifact_paths.append(str(out_dir / archive.name))

    commit_result = subprocess.run(
        ["git", "-C", str(repo_root), "rev-parse", "HEAD"],
        capture_output=True,
        text=True,
        env={
            **os.environ,
            "GIT_CONFIG_COUNT": "1",
            "GIT_CONFIG_KEY_0": "safe.directory",
            "GIT_CONFIG_VALUE_0": str(repo_root),
        },
    )
    commit = commit_result.stdout.strip() if commit_result.returncode == 0 else ""

    artifacts = sorted(
        (
            {
                "name": Path(p).name,
                "sha256": hashlib.sha256(Path(p).read_bytes()).hexdigest(),
            }
            for p in artifact_paths
        ),
        key=lambda item: item["name"],
    )

    (out_dir / "sha256sums.txt").write_text(
        "".join(f"{a['sha256']}  {a['name']}\n" for a in artifacts),
        encoding="utf-8",
    )

    release_manifest = {
        "name": name,
        "version": version,
        "commit": commit,
        "files": file_count,
        "artifacts": artifacts,
        "requires": requires,
    }
    (out_dir / "release-manifest.json").write_text(
        json.dumps(release_manifest, indent=2) + "\n",
        encoding="utf-8",
    )

    print(out_path)


if __name__ == "__main__":
    main()
