"""The TeamHarness release build must include the QwenPaw installer from the pinned adapter."""
from __future__ import annotations

import hashlib
import json
import os
import re
import shutil
import subprocess
import tarfile
import zipfile
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[3]
PACKAGE_SCRIPT = ROOT / "plugins/scripts/package-plugin.rb"
TEAMHARNESS_MANIFEST = ROOT / "plugins/teamharness/plugin.yaml"


def _ruby() -> bool:
    return shutil.which("ruby") is not None


def _pinned_qwenpaw() -> str:
    result = subprocess.run(
        ["git", "-C", str(ROOT), "ls-tree", "HEAD", "--", "qwenpaw"],
        capture_output=True,
        text=True,
        check=True,
    )
    match = re.search(r"^160000 commit ([0-9a-f]{40})\tqwenpaw$", result.stdout, re.MULTILINE)
    assert match, result.stdout
    return match.group(1)


def _adapter_available() -> bool:
    if os.environ.get("QWENPAW_ADAPTER_DIR"):
        return True
    return (ROOT / "qwenpaw/adapters/teamharness/scripts/build-qwenpaw-plugin.rb").is_file()


def _manifest_version() -> str:
    match = re.search(r"^  version:\s*(\S+)\s*$", TEAMHARNESS_MANIFEST.read_text(encoding="utf-8"), re.MULTILINE)
    assert match
    return match.group(1)


def _run_package(out_dir: Path, manifest: Path, extra_env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
    env = dict(os.environ)
    env["OUT_DIR"] = str(out_dir)
    if extra_env:
        env.update(extra_env)
    return subprocess.run(
        ["ruby", str(PACKAGE_SCRIPT), str(manifest)],
        cwd=ROOT,
        env=env,
        capture_output=True,
        text=True,
        timeout=180,
    )


def _sha(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def test_teamharness_package_builds_pinned_qwenpaw_installer(tmp_path: Path) -> None:
    if not _ruby():
        pytest.skip("Ruby is required for the real plugin packager")
    if not _adapter_available():
        pytest.skip("QwenPaw adapter checkout missing; run: git submodule update --init -- qwenpaw")

    out = tmp_path / "out"
    result = _run_package(out, TEAMHARNESS_MANIFEST)
    assert result.returncode == 0, result.stdout + result.stderr

    version = _manifest_version()
    manifest = json.loads((out / "release-manifest.json").read_text(encoding="utf-8"))
    names = [artifact["name"] for artifact in manifest["artifacts"]]
    expected = sorted(
        [
            "teamharness.tar.gz",
            f"teamharness-qwenpaw-{version}.zip",
            "teamharness-qwenpaw.zip",
        ]
    )
    assert sorted(names) == expected
    assert manifest["adapterCommit"] == _pinned_qwenpaw()
    assert manifest["commit"] == subprocess.run(
        ["git", "-C", str(ROOT), "rev-parse", "HEAD"], capture_output=True, text=True, check=True
    ).stdout.strip()
    for artifact in manifest["artifacts"]:
        path = out / artifact["name"]
        assert path.is_file()
        assert _sha(path) == artifact["sha256"]
    sums = (out / "sha256sums.txt").read_text(encoding="utf-8").splitlines()
    assert sorted(line.split("  ", 1)[1] for line in sums) == expected

    with tarfile.open(out / "teamharness.tar.gz") as archive:
        tar_names = set(archive.getnames())
    assert "plugin.yaml" in tar_names
    assert "mcp/server.py" in tar_names
    assert not any(name.endswith(".zip") for name in tar_names)

    root = f"teamharness-qwenpaw-{version}"
    with zipfile.ZipFile(out / f"teamharness-qwenpaw-{version}.zip") as archive:
        zip_names = set(archive.namelist())
        assert f"{root}/plugin.json" in zip_names
        assert f"{root}/plugin.py" in zip_names
        assert f"{root}/teamharness/plugin.yaml" in zip_names
        assert f"{root}/teamharness/mcp/server.py" in zip_names
        assert not any("__pycache__" in name for name in zip_names)
        plugin_manifest = json.loads(archive.read(f"{root}/plugin.json"))
        assert plugin_manifest["id"] == "teamharness"
        assert plugin_manifest["version"] == version
        assert archive.read(f"{root}/teamharness/plugin.yaml") == TEAMHARNESS_MANIFEST.read_bytes()

    assert _sha(out / "teamharness-qwenpaw.zip") == _sha(out / f"teamharness-qwenpaw-{version}.zip")


def test_teamharness_package_fails_closed_without_qwenpaw_adapter(tmp_path: Path) -> None:
    if not _ruby():
        pytest.skip("Ruby is required for the real plugin packager")

    empty_adapter = tmp_path / "empty-adapter"
    empty_adapter.mkdir()
    out = tmp_path / "out"
    result = _run_package(out, TEAMHARNESS_MANIFEST, {"QWENPAW_ADAPTER_DIR": str(empty_adapter)})
    assert result.returncode != 0
    combined = result.stdout + result.stderr
    assert "QWENPAW_ADAPTER_DIR" in combined or "QwenPaw adapter" in combined
    assert not list(out.glob("*qwenpaw*.zip"))
    assert not (out / "release-manifest.json").exists()


def test_in_tree_qwenpaw_adapter_still_builds_installer(tmp_path: Path) -> None:
    if not _ruby():
        pytest.skip("Ruby is required for the real plugin packager")

    manifest = ROOT / "plugins/workerflow/plugin.yaml"
    out = tmp_path / "out"
    result = _run_package(out, manifest)
    assert result.returncode == 0, result.stdout + result.stderr

    release = json.loads((out / "release-manifest.json").read_text(encoding="utf-8"))
    names = [artifact["name"] for artifact in release["artifacts"]]
    assert "workerflow.tar.gz" in names
    assert "workerflow-qwenpaw-0.1.0.zip" in names
    assert "workerflow-qwenpaw.zip" in names
    assert "adapterCommit" not in release
    for artifact in release["artifacts"]:
        assert _sha(out / artifact["name"]) == artifact["sha256"]
