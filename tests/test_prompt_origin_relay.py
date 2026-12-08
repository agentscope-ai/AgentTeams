"""Verify caller isolation and ownership of the Matrix origin in Linux."""

import base64
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
from threading import Event

import pytest


sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
from agentteams_prompt_origin import prompt_origin_relay


def test_prompt_relay_uses_the_turn_input_and_refuses_other_callers(tmp_path):
    if sys.platform != "linux" or os.geteuid() != 0 or not shutil.which("openssl"):
        pytest.skip("requires Linux root and OpenSSL to test distinct process identities")
    key = tmp_path / "relay.pem"
    public = tmp_path / "public.pem"
    subprocess.run(["openssl", "genpkey", "-algorithm", "Ed25519", "-out", key], check=True)
    key.chmod(0o600)
    subprocess.run(["openssl", "pkey", "-pubout", "-in", key, "-out", public], check=True)
    request = {"target": "worker", "method": "PUT", "etag": "latest",
               "contentSha256": "1" * 64, "sourceEventId": "$untrusted"}
    revoked = Event()
    with prompt_origin_relay(key, "leader", "$actual-turn", 19000, active=lambda: not revoked.is_set()) as path:
        command = [sys.executable, "-c", r"""
import json, socket, sys
with socket.socket(socket.AF_UNIX) as conn:
    conn.connect(sys.argv[1])
    conn.sendall(sys.argv[2].encode() + b"\n")
    print(json.load(conn.makefile()))
""", path, json.dumps(request)]
        foreign = subprocess.run(command, user=19001, group=19001, extra_groups=[],
                                 capture_output=True, text=True, timeout=5)
        assert foreign.returncode and "PermissionError" in foreign.stderr
        response = subprocess.check_output(command, user=19000, group=19000, extra_groups=[],
                                           text=True, timeout=5)
        encoded, signature = response.strip().split(".")
        claims = json.loads(base64.urlsafe_b64decode(encoded + "==="))
        assert claims["sourceEventId"] == "$actual-turn"
        assert claims["leader"] == "leader"
        assert claims["target"] == request["target"]
        body = tmp_path / "payload"
        sig = tmp_path / "signature"
        body.write_text(encoded)
        sig.write_bytes(base64.urlsafe_b64decode(signature + "==="))
        subprocess.run(["openssl", "pkeyutl", "-verify", "-rawin", "-pubin", "-inkey", public,
                        "-in", body, "-sigfile", sig], check=True)
        revoked.set()
        ended = subprocess.run(command, user=19000, group=19000, extra_groups=[],
                               capture_output=True, text=True, timeout=5)
        assert ended.returncode and not ended.stdout
    assert not Path(path).exists()
