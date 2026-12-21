"""install-artifact.sh must unpack nested zip artifacts before calling QwenPaw CLI."""
from __future__ import annotations

import hashlib
import json
import os
import subprocess
import tarfile
import zipfile
from pathlib import Path

PLUGIN_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = PLUGIN_ROOT / "scripts" / "install-artifact.sh"


def _stub_qwenpaw(tmp_path: Path) -> tuple[Path, Path]:
    bindir = tmp_path / "bin"
    bindir.mkdir()
    log = tmp_path / "qwenpaw.log"
    stub = bindir / "qwenpaw"
    stub.write_text(
        "#!/usr/bin/env bash\n"
        "printf '%s\\n' \"$@\" > \"$QWENPAW_LOG\"\n"
        "if [ \"$1\" = \"plugin\" ] && [ -f \"$4/plugin.json\" ]; then\n"
        "  printf 'PLUGIN_JSON_OK\\n' >> \"$QWENPAW_LOG\"\n"
        "fi\n",
        encoding="utf-8",
    )
    stub.chmod(0o755)
    return bindir, log


def _run_install(tmp_path: Path, artifact: Path, sha: str) -> tuple[subprocess.CompletedProcess[str], Path]:
    bindir, log = _stub_qwenpaw(tmp_path)
    env = dict(os.environ)
    env["PATH"] = str(bindir) + os.pathsep + env.get("PATH", "")
    env["QWENPAW_LOG"] = str(log)
    result = subprocess.run(
        ["bash", str(SCRIPT), "--artifact", str(artifact), "--sha256", sha],
        text=True,
        capture_output=True,
        env=env,
        timeout=30,
    )
    return result, log


def _write_nested_zip(tmp_path: Path, root: str = "teamharness-qwenpaw-9.9.9") -> tuple[Path, str]:
    package = tmp_path / "pkg"
    package.mkdir()
    (package / "plugin.json").write_text(json.dumps({"id": "teamharness", "version": "9.9.9"}), encoding="utf-8")
    archive = tmp_path / "teamharness.zip"
    with zipfile.ZipFile(archive, "w") as zf:
        zf.write(package / "plugin.json", f"{root}/plugin.json")
    return archive, hashlib.sha256(archive.read_bytes()).hexdigest()


def test_install_artifact_zip_extracts_plugin_dir(tmp_path: Path) -> None:
    archive, sha = _write_nested_zip(tmp_path)
    result, log = _run_install(tmp_path, archive, sha)
    assert result.returncode == 0, result.stdout + result.stderr
    args = log.read_text(encoding="utf-8").splitlines()
    assert args[:3] == ["plugin", "install", "--force"]
    assert args[3].endswith("/teamharness-qwenpaw-9.9.9"), args[3]
    assert not args[3].endswith(".zip")
    assert "PLUGIN_JSON_OK" in args


def test_install_artifact_accepts_root_plugin_json_zip(tmp_path: Path) -> None:
    package = tmp_path / "rootpkg"
    package.mkdir()
    (package / "plugin.json").write_text(json.dumps({"id": "teamharness", "version": "9.9.9"}), encoding="utf-8")
    archive = tmp_path / "teamharness-root.zip"
    with zipfile.ZipFile(archive, "w") as zf:
        zf.write(package / "plugin.json", "plugin.json")
    sha = hashlib.sha256(archive.read_bytes()).hexdigest()
    result, log = _run_install(tmp_path, archive, sha)
    assert result.returncode == 0, result.stdout + result.stderr
    args = log.read_text(encoding="utf-8").splitlines()
    assert args[:3] == ["plugin", "install", "--force"]
    assert not args[3].endswith(".zip")
    assert "PLUGIN_JSON_OK" in args


def test_install_artifact_rejects_local_tarball(tmp_path: Path) -> None:
    tar_path = tmp_path / "teamharness.tar.gz"
    with tarfile.open(tar_path, "w:gz") as tf:
        tf.addfile(tarfile.TarInfo("plugin.yaml"))
    sha = hashlib.sha256(tar_path.read_bytes()).hexdigest()
    result, log = _run_install(tmp_path, tar_path, sha)
    assert result.returncode != 0
    assert "not supported" in (result.stdout + result.stderr).lower()
    assert not log.exists()


def test_install_artifact_dry_run_does_not_invoke_qwenpaw(tmp_path: Path) -> None:
    archive, sha = _write_nested_zip(tmp_path)
    result = subprocess.run(
        ["bash", str(SCRIPT), "--artifact", str(archive), "--sha256", sha, "--dry-run"],
        text=True,
        capture_output=True,
        timeout=30,
    )
    assert result.returncode == 0, result.stdout + result.stderr
    assert "dry-run: qwenpaw plugin install --force" in result.stdout
