"""install-artifact.sh must unpack zip artifacts before calling QwenPaw CLI."""
from __future__ import annotations

import hashlib
import json
import os
import subprocess
import zipfile
from pathlib import Path

PLUGIN_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = PLUGIN_ROOT / "scripts" / "install-artifact.sh"


def _write_zip(tmp_path: Path) -> tuple[Path, str]:
    package = tmp_path / "pkg"
    package.mkdir()
    (package / "plugin.json").write_text(json.dumps({"id": "teamharness", "version": "9.9.9"}), encoding="utf-8")
    archive = tmp_path / "teamharness.zip"
    with zipfile.ZipFile(archive, "w") as zf:
        zf.write(package / "plugin.json", "teamharness-qwenpaw-9.9.9/plugin.json")
    return archive, hashlib.sha256(archive.read_bytes()).hexdigest()


def test_install_artifact_zip_extracts_plugin_dir(tmp_path: Path) -> None:
    archive, sha = _write_zip(tmp_path)
    bindir = tmp_path / "bin"
    bindir.mkdir()
    log = tmp_path / "qwenpaw.log"
    stub = bindir / "qwenpaw"
    stub.write_text("#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > \"$QWENPAW_LOG\"\n", encoding="utf-8")
    stub.chmod(0o755)
    env = dict(os.environ)
    env["PATH"] = str(bindir) + os.pathsep + env.get("PATH", "")
    env["QWENPAW_LOG"] = str(log)
    result = subprocess.run(
        ["bash", str(SCRIPT), "--artifact", str(archive), "--sha256", sha],
        text=True,
        capture_output=True,
        env=env,
        timeout=30,
    )
    assert result.returncode == 0, result.stdout + result.stderr
    args = log.read_text(encoding="utf-8").splitlines()
    assert args[:3] == ["plugin", "install", "--force"]
    assert args[3].endswith("/teamharness-qwenpaw-9.9.9"), args[3]
    assert not args[3].endswith(".zip")


def test_install_artifact_dry_run_does_not_invoke_qwenpaw(tmp_path: Path) -> None:
    archive, sha = _write_zip(tmp_path)
    result = subprocess.run(
        ["bash", str(SCRIPT), "--artifact", str(archive), "--sha256", sha, "--dry-run"],
        text=True,
        capture_output=True,
        timeout=30,
    )
    assert result.returncode == 0, result.stdout + result.stderr
    assert "dry-run: qwenpaw plugin install --force" in result.stdout
