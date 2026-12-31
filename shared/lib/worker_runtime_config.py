"""Validate a Worker record and derive legacy-shaped native bridge input.

The YAML is Controller-owned authority. The generated JSON is a private local
cache for adapters; it must never be uploaded as Worker desired state.
"""
from __future__ import annotations

import argparse
import copy
import json
import os
from pathlib import Path
import subprocess
import tempfile

import yaml

from agentteams_skill_warnings import check_skill


WORKER_CONFIG_REFRESH_SECONDS = 5


def _storage_component(name: str) -> str:
    if not isinstance(name, str) or not name or name in {".", ".."} or "/" in name or "\\" in name:
        raise ValueError("invalid Worker storage path component")
    return name


def _effective_snapshot(record):
    metadata = record.get("metadata") or {}
    if not isinstance(metadata, dict):
        return record
    return {**record, "metadata": {
        key: value for key, value in metadata.items() if key != "updatedAt"
    }}


def refresh_snapshot(path: Path, fetch, validate):
    """Publish an updated snapshot only after validation; callers serialize refreshes."""
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, prefix=".runtime-config-", delete=False) as pending:
        candidate = Path(pending.name)
    try:
        fetch(candidate)
        incoming = yaml.safe_load(candidate.read_bytes())
        if not isinstance(incoming, dict):
            raise ValueError("Worker runtime snapshot must be a mapping")
        if incoming.get("metadata") is not None and not isinstance(incoming["metadata"], dict):
            raise ValueError("Worker runtime snapshot metadata must be a mapping")
        try:
            current = yaml.safe_load(path.read_bytes())
        except (FileNotFoundError, yaml.YAMLError):
            current = None
        if isinstance(current, dict) and _effective_snapshot(current) == _effective_snapshot(incoming):
            return None
        snapshot = validate(candidate)
        candidate.chmod(0o600)
        candidate.replace(path)
        return snapshot
    finally:
        candidate.unlink(missing_ok=True)


def refresh_worker_snapshot(path: Path, storage_prefix: str, worker: str, validate):
    source = f"{storage_prefix.rstrip('/')}/agents/{_storage_component(worker)}/runtime/runtime.yaml"

    def fetch(candidate):
        subprocess.run(["mc", "cp", source, str(candidate)], check=True, capture_output=True, timeout=4)

    return refresh_snapshot(path, fetch, validate)


def sync_skill_files(storage_prefix: str, worker: str, skill: str, directory: Path):
    """Refresh an adapter-owned skill cache, retaining the old files on a failed download."""
    source = f"{storage_prefix.rstrip('/')}/agents/{_storage_component(worker)}/skills/{_storage_component(skill)}/"
    if directory.is_symlink() or (directory.exists() and not directory.is_dir()):
        raise ValueError("Worker skill cache must be a real directory")
    directory.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=directory.parent, prefix=".worker-skill-") as temporary:
        staging = Path(temporary)
        candidate = staging / "download"
        candidate.mkdir()
        subprocess.run(["mc", "mirror", source, str(candidate)], check=True, capture_output=True, timeout=15)
        check_skill(candidate)
        previous = staging / "previous"
        if directory.is_dir():
            directory.replace(previous)
        try:
            candidate.replace(directory)
        except OSError:
            if previous.is_dir():
                previous.replace(directory)
            raise


def project(record, harness, worker, compatibility=None):
    if record.get("apiVersion") != "agentteams.io/v1beta1" or record.get("kind") != "MemberRuntimeConfig":
        raise ValueError("Unsupported Worker runtime configuration format")
    member = record.get("member", {})
    if harness not in {"codex", "hermes", "qwenpaw", "deepseek-harness", "openclaw", "openhuman", "opencode", "qoder", "claudecode", "antigravity", "codex-chatgpt"}:
        raise ValueError("Unsupported Worker Harness")
    if member.get("runtime") != harness or member.get("runtimeName") != worker:
        raise ValueError("Worker runtime configuration identity does not match this process")
    if record.get("storage", {}).get("memberPrefix") != "agents/" + worker:
        raise ValueError("Worker runtime configuration storage scope does not match")

    bindings = record.get("credentials", {})

    def credential(binding, default, explicit):
        value = os.getenv(bindings.get(binding, default), "").strip() or str(explicit or "").strip()
        if not value:
            raise ValueError("Worker credential binding is unavailable: " + binding)
        return value

    transport = record.get("matrix", {}).get("transport")
    if not isinstance(transport, dict) or not transport.get("homeserver") or not member.get("matrixUserId"):
        raise ValueError("Worker Matrix transport and identity are required")
    matrix = copy.deepcopy(transport)
    matrix.pop("deviceId", None)
    matrix.update(userId=member["matrixUserId"], homeRoomId=member.get("personalRoomId", ""),
                  accessToken=credential("matrixTokenEnv", "AGENTTEAMS_WORKER_MATRIX_TOKEN", record.get("matrix", {}).get("accessToken")))
    if harness == "qoder" and os.getenv("AGENTTEAMS_QODER_SUBSCRIPTION") != "1":
        raise ValueError("Qoder requires qoder-subscription")
    if harness == "codex" and os.getenv("AGENTTEAMS_CODEX_SUBSCRIPTION") == "1":
        if member.get("subscription") != "chatgpt" or record.get("desired", {}).get("model") is not None:
            raise ValueError("Codex subscription requires an isolated ChatGPT binding")
        return {"channels": {"matrix": matrix}}
    if harness == "codex" and member.get("subscription"):
        raise ValueError("Codex gateway process cannot use a subscription binding")
    if harness in {"antigravity", "codex-chatgpt", "qoder"}:
        return {"channels": {"matrix": matrix}}
    output = copy.deepcopy(compatibility or {})
    output.setdefault("channels", {})["matrix"] = matrix

    model = record.get("desired", {}).get("model")
    if model is not None:
        if not model.get("model") or not model.get("gatewayUrl"):
            raise ValueError("Worker model and gateway URL are required")
        endpoint = model["gatewayUrl"].rstrip("/")
        if not endpoint.endswith("/v1"):
            endpoint += "/v1"
        output.setdefault("models", {})["providers"] = {"agentteams-gateway": {
            "baseUrl": endpoint,
            "apiKey": credential("gatewayKeyEnv", "AGENTTEAMS_WORKER_GATEWAY_KEY", model.get("gatewayKey")),
            "models": [{"id": model["model"], "input": model.get("input", ["text"])}],
        }}
        output.setdefault("agents", {}).setdefault("defaults", {}).setdefault("model", {})["primary"] = "agentteams-gateway/" + model["model"]
    elif not output.get("models"):
        raise ValueError("Undeclared Worker model requires external compatibility configuration")
    return output


def materialize(workspace: Path, harness: str, worker: str) -> Path:
    runtime = workspace / "runtime/runtime.yaml"
    record = yaml.safe_load(runtime.read_text())
    compatibility = workspace / "openclaw.json"
    legacy = None
    if record.get("desired", {}).get("model") is None and compatibility.is_file():
        legacy = json.loads(compatibility.read_text())
    output = project(record, harness, worker, legacy)
    target = runtime.parent / "compat-config.json"
    staging = workspace / "credentials"
    staging.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(mode="w", dir=staging, prefix=".runtime-config-", delete=False) as pending:
        try:
            json.dump(output, pending)
            pending.close()
            os.replace(pending.name, target)
        finally:
            Path(pending.name).unlink(missing_ok=True)
    return target


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--harness", required=True)
    parser.add_argument("--worker-home", type=Path, required=True)
    args = parser.parse_args()
    # Credentials are written only to the private output file, never stdout.
    materialize(args.worker_home, args.harness, os.environ["AGENTTEAMS_WORKER_NAME"])
