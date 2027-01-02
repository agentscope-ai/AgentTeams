"""Use the shipped agy ACP client with a loopback model and fixture account."""
import http.server
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import threading
from unittest.mock import Mock, patch

sys.path[:0] = ["/opt/at", "/opt/agentteams/scripts/lib", "/opt/agentteams/transport"]
import account
import assets
import bridge
import project_https
from turn import Turn


class Model(http.server.BaseHTTPRequestHandler):
    """Request native tools and verify their receipts through the real CLI."""
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        part = dict(text="fixture done")
        if body.get("tools"):
            response = body["contents"][-1]["parts"][0].get("functionResponse")
            if response:
                receipt = json.dumps(response["response"])
                assert "fixture-private-value" not in receipt
                self.server.receipts.append("PENDING" in receipt.upper())
            if self.server.commands:
                part = dict(functionCall=dict(name="call_mcp_tool",
                            args=dict(ServerName="team", ToolName="execute_command",
                                      Arguments=dict(command=self.server.commands.pop(0)))))
        data = json.dumps(dict(candidates=[dict(content=dict(role="model", parts=[part]), finishReason="STOP")]))
        streaming = "streamGenerateContent" in self.path
        packet = (("data: " + data + "\n\n") if streaming else data).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream" if streaming else "application/json")
        self.send_header("Content-Length", str(len(packet)))
        self.end_headers()
        self.wfile.write(packet)


def native_turn(commands, selected, context, env):
    settings = account.ROOT / ".gemini/antigravity-cli/settings.json"
    settings.parent.mkdir(parents=True, exist_ok=True)
    settings.write_text('{"modelProvider":"gemini"}')
    subprocess.run(["chown", "-R", "10301:10301", account.ROOT], check=True)
    cfg = Path("/tmp/approval.yaml")
    cfg.write_text("member: {runtime: antigravity, runtimeName: fixture}\ndesired: {approvalMode: allow}")
    cfg.chmod(0o644)
    env.update(PATH=os.environ["PATH"], HOME="/tmp", TEAMHARNESS_WORKSPACE="/tmp",
               TEAMHARNESS_RUNTIME_CONFIG=str(cfg), AGENTTEAMS_MATRIX_DOMAIN="test",
               AGENTTEAMS_MATRIX_USER_ID="@bot:test")
    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Model) as httpd:
        httpd.commands, httpd.receipts = commands, []
        threading.Thread(target=httpd.serve_forever, daemon=True).start()

        def launch(*args):
            login = dict(PATH="/usr/local/bin:/usr/bin:/bin", HOME=str(account.ROOT),
                         GEMINI_API_KEY="offline-fixture", GOOGLE_GEMINI_BASE_URL="http://fixture.invalid",
                         HTTP_PROXY=f"http://127.0.0.1:{httpd.server_port}")
            return subprocess.Popen(["agy", "--no-server", *args], cwd="/opt/at/empty",
                                    user=10301, group=10301, extra_groups=[], env=login,
                                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, start_new_session=True)

        with patch.dict(os.environ, {"TEAMHARNESS_RUNTIME_CONFIG": str(cfg)}), \
                patch.object(account, "launch", launch), patch.object(account, "signed_in", return_value=True):
            b = bridge.Bridge(sqlite3.connect(":memory:", check_same_thread=False), account.Login())
            b.assets.current = selected
            msg = dict(room_id="!one:test", event_id="$native", sender="@admin:test", body="fixture")
            try:
                answer = b.run("fixture", "Run the assigned Skills", env, client=Mock(), msg=msg, context=context)
                assert answer == "fixture done", answer
                assert httpd.receipts == [True, True, True], httpd.receipts
            finally:
                b.db.close()
                httpd.shutdown()


def exercise(once):
    assert os.environ.get("AGENTTEAMS_AGY_PROJECT_EXEC") == "1"
    assert "CUSTOM_API_KEY" not in os.environ
    # Login traffic must see the upstream certificate, not the proxy CA.
    subprocess.run(["/usr/local/bin/python3", "-c", """
import os, ssl, socket
assert not os.access("/etc/agentteams-envproxy-handles.json", os.R_OK)
ctx = ssl.create_default_context(cafile="/tmp/mock.pem")
with ctx.wrap_socket(socket.create_connection(("api.test", 443), timeout=5), server_hostname="api.test"):
    pass
"""], user=account.LOGIN_UID, group=account.LOGIN_UID, extra_groups=[], env={}, check=True)
    uid = account.TOOL_UID
    out = Path("/tmp/tasks/fixture/out")
    out.mkdir(parents=True)
    for directory in [out, Path("/opt/agent-data/projects"), Path("/opt/agent-data/tools/bin")]:
        directory.mkdir(parents=True, exist_ok=True)
        os.chown(directory, uid, uid)
    account.prepare()
    cache = account.STATE / "skills"
    sys.path.insert(0, str(assets.PLUGIN))
    source = Path("/tmp/skills")
    names = [p.parent.name for p in source.glob("*/SKILL.md")]
    def sync(prefix, worker, name, dest):
        shutil.copytree(source / name, dest)
    with patch.object(assets, "sync_skill_files", side_effect=sync):
        selected = assets.skills("worker", {"skills": names}, "fixture", "local", cache)
    assert len(selected.packages) == 3, selected.keys()
    (cache / "not-assigned").mkdir()
    # Reject an unexpected file added after the ACP instructions were prepared.
    extra = cache / names[0] / "unexpected"
    extra.touch()
    try:
        with project_https.task_skills(cache, selected.packages, uid):
            raise AssertionError("stale Skill snapshot accepted")
    except ValueError as exc:
        assert "changed" in str(exc)
    extra.unlink()
    context = dict(role="worker", execution="fixture",
                   context=dict(taskDirectory=str(out.parent), outputDirectory=str(out)))
    env = dict(AGENTTEAMS_AGENT_ROLE="worker", AGENTTEAMS_AGY_PROJECT_EXEC="1")
    rows = [dict(method="native/context", params=context),
            dict(jsonrpc="2.0", id=1, method="tools/list"),
            dict(jsonrpc="2.0", id=2, method="tools/call",
                 params=dict(name="execute_command", arguments={"command": "echo unapproved"}))]
    proc = subprocess.run(["/opt/venv/bin/python", "-I", "/opt/at/tools.py"],
                          user=uid, group=uid, extra_groups=[], env=env, check=True,
                          input="".join(json.dumps(r) + "\n" for r in rows), text=True, capture_output=True)
    listing, refused = map(json.loads, proc.stdout.splitlines())
    tool, = [t for t in listing["result"]["tools"] if t["name"] == "execute_command"]
    assert "HTTPS" in tool["description"]
    assert refused.get("error") or refused["result"].get("isError")
    turn = Turn(env, Mock(), dict(room_id="!room:test", sender="@user:test", event_id="$test"),
                context, lambda: False)
    turn.controls = Mock()
    turn.skill_snapshot = selected.packages
    turn.interaction = Mock()
    turn.interaction.permission.return_value = "yes"
    forward = Mock(side_effect=AssertionError("unexpected MCP fallback"))

    def denied(request):
        try:
            turn.dispatch(request, forward)
        except PermissionError:
            return
        raise AssertionError("missing or reused approval accepted")

    def approved(i, command):
        args = {"command": command}
        req = dict(jsonrpc="2.0", id=i, method="tools/call",
                   params={"name": "execute_command", "arguments": args})
        denied(req)
        data = dict(options=[dict(kind="allow_once", optionId="yes")],
                    toolCall=dict(toolCallId=str(i), rawInput=dict(
                        ServerName="team", ToolName="execute_command", Arguments=args)))
        assert turn.permission(data) == "yes"
        result = turn.dispatch(req, forward)["result"]
        denied(req)
        text = result["content"][0]["text"]
        assert not result.get("isError"), text
        assert "fixture-private-value" not in text
        return text

    isolation = """
test ! -e /envproxy.json
test ! -e /var/lib/antigravity
test ! -e /var/run/docker.sock
test ! -e /proc/1/environ
test ! -e /skills/not-assigned
test ! -e /skills/task-management
test -z "$AGENTTEAMS_WORKER_NAME"
test -z "$AGENTTEAMS_AUTH_TOKEN"
test ! -w /skills/happyshrimp-music-producer/scripts/music.py
test "$HAPPYSHRIMP_API_KEY" != "$HAPPYWAN_API_KEY"
case "$CUSTOM_API_KEY" in atp_*) ;; *) exit 1 ;; esac
python3 -c 'import socket; s=socket.socket();s.settimeout(2);assert s.connect_ex(("192.0.2.1",443)) != 0'
curl -fsS --max-time 10 -H "X-Custom: $CUSTOM_API_KEY" https://second.test/other >/dev/null
echo isolated
"""
    isolation += once
    isolation += "python3 - <<'PY'\n" + Path("/tmp/checks.py").read_text() + "\nPY\n"
    assert "isolated" in approved(1, isolation)
    music = ("python3 /skills/happyshrimp-music-producer/scripts/music.py "
             "--prompt offline-test --state native.json --output out --wait 0 || test $? = 2")
    commands = [music]
    for skill, script in [("happywan-video-generate", "video"), ("wan-image-generate", "image")]:
        cmd = f"python3 /skills/{skill}/scripts/{script}.py"
        commands.append(f"echo offline-test > prompt.txt\n{cmd} start --request-id offline --prompt-file prompt.txt\n"
                        f"{cmd} poll --request-id offline")
    native_turn(commands, selected, context, env)
    print("Antigravity agy ACP -> execute_command: approved calls, denied replays, isolated network, "
          "three original Skill scripts submitted and polled")
