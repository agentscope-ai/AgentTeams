"""Core packaging is harness-independent; optional native builds use the Harness entry."""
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


def _manifest_version(path: Path) -> str:
    match = re.search(r"^  version:\s*(\S+)\s*$", path.read_text(encoding="utf-8"), re.MULTILINE)
    assert match
    return match.group(1)


def _run_package(out_dir: Path, manifest: Path, *args: str, env_extra: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
    env = dict(os.environ)
    env["OUT_DIR"] = str(out_dir)
    if env_extra:
        env.update(env_extra)
    return subprocess.run(
        ["ruby", str(PACKAGE_SCRIPT), *args, str(manifest)],
        cwd=ROOT, env=env, capture_output=True, text=True, timeout=180,
    )


def _sha(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def _make_plugin_repo(tmp_path: Path, plugin: str = "teamharness") -> Path:
    """A git-shaped repo with one plugin, its manifest validators, and NO qwenpaw checkout."""
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / ".git").mkdir()
    shutil.copytree(ROOT / "plugins" / plugin, repo / "plugins" / plugin)
    (repo / "plugins" / "schemas").mkdir(parents=True)
    for name in ("plugin.schema.json", "bundle.schema.json"):
        shutil.copy2(ROOT / "plugins" / "schemas" / name, repo / "plugins" / "schemas" / name)
    return repo


def test_core_packages_teamharness_without_qwenpaw_checkout(tmp_path: Path) -> None:
    if not _ruby():
        pytest.skip("Ruby is required for the real plugin packager")
    repo = _make_plugin_repo(tmp_path)
    out = tmp_path / "out"
    result = _run_package(out, repo / "plugins/teamharness/plugin.yaml")
    assert result.returncode == 0, result.stdout + result.stderr
    release = json.loads((out / "release-manifest.json").read_text(encoding="utf-8"))
    names = sorted(artifact["name"] for artifact in release["artifacts"])
    assert names == ["teamharness.tar.gz"]
    assert "harness" not in release
    assert "adapterCommit" not in release
    with tarfile.open(out / "teamharness.tar.gz") as archive:
        names_in_tar = set(archive.getnames())
    assert "plugin.yaml" in names_in_tar and "mcp/server.py" in names_in_tar
    assert not any(name.endswith(".zip") for name in names_in_tar)
    assert not list(out.glob("*.zip"))
    assert not (repo / "qwenpaw").exists()


def test_explicit_native_request_fails_clearly_without_harness_checkout(tmp_path: Path) -> None:
    if not _ruby():
        pytest.skip("Ruby is required for the real plugin packager")
    repo = _make_plugin_repo(tmp_path)
    out = tmp_path / "out"
    result = _run_package(out, repo / "plugins/teamharness/plugin.yaml", "--native")
    assert result.returncode != 0
    combined = result.stdout + result.stderr
    assert "native packaging" in combined and "qwenpaw" in combined
    assert "missing" in combined.lower() or "checkout" in combined.lower()
    assert not (out / "release-manifest.json").exists()
    assert not list(out.glob("*.zip"))


def test_explicit_native_request_fails_if_harness_lacks_entry(tmp_path: Path) -> None:
    if not _ruby():
        pytest.skip("Ruby is required for the real plugin packager")
    repo = _make_plugin_repo(tmp_path)
    (repo / "qwenpaw").mkdir()
    (repo / "qwenpaw" / "Makefile").write_text("all:\n\t@true\n", encoding="utf-8")
    out = tmp_path / "out"
    result = _run_package(out, repo / "plugins/teamharness/plugin.yaml", "--native")
    assert result.returncode != 0
    combined = result.stdout + result.stderr
    assert "package-plugin" in combined
    assert not (out / "release-manifest.json").exists()


def test_core_collects_declared_harness_artifacts_without_adapter_knowledge(tmp_path: Path) -> None:
    if not _ruby():
        pytest.skip("Ruby is required for the real plugin packager")
    repo = _make_plugin_repo(tmp_path)
    harness = repo / "qwenpaw"
    harness.mkdir()
    (harness / "stub.py").write_text(
        "import hashlib, json, sys, zipfile\n"
        "from pathlib import Path\n"
        "plugin_dir, out_dir = Path(sys.argv[1]), Path(sys.argv[2])\n"
        "out_dir.mkdir(parents=True, exist_ok=True)\n"
        "name = \"teamharness-qwenpaw-9.9.9.zip\"\n"
        "with zipfile.ZipFile(out_dir / name, \"w\") as zf:\n"
        "    zf.writestr(\"teamharness-qwenpaw-9.9.9/plugin.json\", \"{}\") \n"
        "data = (out_dir / name).read_bytes()\n"
        "decl = {\"schemaVersion\": 1, \"harness\": {\"name\": \"qwenpaw\", \"revision\": \"stub-rev-123\"}, \"plugin\": {\"name\": \"teamharness\", \"version\": \"0.1.0\"}, \"artifacts\": [{\"name\": name, \"sha256\": hashlib.sha256(data).hexdigest()}]}\n"
        "(out_dir / \"native-artifacts.json\").write_text(json.dumps(decl))\n"
        "(out_dir / \"received.txt\").write_text(plugin_dir.as_posix())\n",
        encoding="utf-8",
    )
    (harness / "Makefile").write_text(
        "package-plugin:\n\tpython3 $(CURDIR)/stub.py \"$(PLUGIN_DIR)\" \"$(OUT_DIR)\"\n",
        encoding="utf-8",
    )
    out = tmp_path / "out"
    result = _run_package(out, repo / "plugins/teamharness/plugin.yaml", "--native")
    assert result.returncode == 0, result.stdout + result.stderr
    release = json.loads((out / "release-manifest.json").read_text(encoding="utf-8"))
    assert release["harness"] == {"name": "qwenpaw", "revision": "stub-rev-123"}
    names = sorted(artifact["name"] for artifact in release["artifacts"])
    assert names == ["teamharness-qwenpaw-9.9.9.zip", "teamharness.tar.gz"]
    for artifact in release["artifacts"]:
        assert _sha(out / artifact["name"]) == artifact["sha256"]
    sums = (out / "sha256sums.txt").read_text(encoding="utf-8").splitlines()
    assert sorted(line.split("  ", 1)[1] for line in sums) == names
    assert not (out / "native-artifacts.json").exists()


def _real_harness() -> bool:
    makefile = ROOT / "qwenpaw" / "Makefile"
    return makefile.is_file() and "package-plugin" in makefile.read_text(encoding="utf-8", errors="replace")


def test_real_harness_entry_builds_teamharness_native_artifacts(tmp_path: Path) -> None:
    if not _ruby() or not _real_harness():
        pytest.skip("Ruby and the companion QwenPaw Harness package-plugin entry are required")
    out = tmp_path / "out"
    result = _run_package(out, TEAMHARNESS_MANIFEST, "--native")
    assert result.returncode == 0, result.stdout + result.stderr
    release = json.loads((out / "release-manifest.json").read_text(encoding="utf-8"))
    version = _manifest_version(TEAMHARNESS_MANIFEST)
    expected = sorted(["teamharness.tar.gz", f"teamharness-qwenpaw-{version}.zip", "teamharness-qwenpaw.zip"])
    assert sorted(artifact["name"] for artifact in release["artifacts"]) == expected
    revision = subprocess.run(["git", "-C", str(ROOT / "qwenpaw"), "rev-parse", "HEAD"], capture_output=True, text=True, check=True).stdout.strip()
    assert release["harness"] == {"name": "qwenpaw", "revision": revision}
    for artifact in release["artifacts"]:
        assert _sha(out / artifact["name"]) == artifact["sha256"]
    with zipfile.ZipFile(out / f"teamharness-qwenpaw-{version}.zip") as archive:
        names = set(archive.namelist())
    assert f"teamharness-qwenpaw-{version}/plugin.json" in names
    assert f"teamharness-qwenpaw-{version}/plugin.py" in names

def test_real_harness_entry_builds_workerflow_native_artifacts(tmp_path: Path) -> None:
    if not _ruby() or not _real_harness():
        pytest.skip("Ruby and the companion QwenPaw Harness package-plugin entry are required")
    manifest = ROOT / "plugins/workerflow/plugin.yaml"
    out = tmp_path / "out"
    result = _run_package(out, manifest, "--native")
    assert result.returncode == 0, result.stdout + result.stderr
    release = json.loads((out / "release-manifest.json").read_text(encoding="utf-8"))
    expected = sorted(["workerflow.tar.gz", "workerflow-qwenpaw-0.1.0.zip", "workerflow-qwenpaw.zip"])
    assert sorted(artifact["name"] for artifact in release["artifacts"]) == expected
    revision = subprocess.run(["git", "-C", str(ROOT / "qwenpaw"), "rev-parse", "HEAD"], capture_output=True, text=True, check=True).stdout.strip()
    assert release["harness"] == {"name": "qwenpaw", "revision": revision}
    for artifact in release["artifacts"]:
        assert _sha(out / artifact["name"]) == artifact["sha256"]



def test_real_harness_entry_builds_matrix_native_artifacts(tmp_path: Path) -> None:
    if not _ruby() or not _real_harness():
        pytest.skip("Ruby and the companion QwenPaw Harness package-plugin entry are required")
    manifest = ROOT / "plugins/agentteams-matrix/plugin.yaml"
    out = tmp_path / "out"
    result = _run_package(out, manifest, "--native")
    assert result.returncode == 0, result.stdout + result.stderr
    release = json.loads((out / "release-manifest.json").read_text(encoding="utf-8"))
    version = _manifest_version(manifest)
    expected = sorted([
        "agentteams-matrix.tar.gz",
        f"agentteams-matrix-channel-{version}.zip",
    ])
    assert sorted(artifact["name"] for artifact in release["artifacts"]) == expected
    assert release["harness"]["name"] == "qwenpaw"
    assert release["harness"]["revision"] == subprocess.run(
        ["git", "-C", str(ROOT / "qwenpaw"), "rev-parse", "HEAD"],
        capture_output=True, text=True, check=True,
    ).stdout.strip()
    for artifact in release["artifacts"]:
        assert _sha(out / artifact["name"]) == artifact["sha256"]
    with zipfile.ZipFile(out / f"agentteams-matrix-channel-{version}.zip") as archive:
        names = set(archive.namelist())
        root = "agentteams-matrix-channel"
        assert f"{root}/plugin.json" in names
        assert f"{root}/plugin.py" in names
        assert f"{root}/agentteams_matrix/channel.py" in names
        assert f"{root}/core/core.py" in names
        assert f"{root}/plugin.yaml" not in names
        plugin_manifest = json.loads(archive.read(f"{root}/plugin.json"))
        assert plugin_manifest["id"] == "agentteams-matrix-channel"
        assert plugin_manifest["type"] == "channel"
        assert plugin_manifest["version"] == version