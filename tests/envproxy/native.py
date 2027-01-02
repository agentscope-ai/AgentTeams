"""Exercise the tool or launcher shipped with each image, without model accounts."""
import json
import os
import subprocess
import sys
from pathlib import Path

runtime = sys.argv[1]
command = "python3 /tmp/music.py --prompt offline-test --state /tmp/native.json --output /tmp/out --wait 0"

once = """python3 - <<'PY'
import os, urllib.request, urllib.error
for status in (200,403):
    req=urllib.request.Request("https://once.test/submit",headers={"X-Custom":os.environ["CUSTOM_API_KEY"]})
    try:
        with urllib.request.urlopen(req,timeout=15) as r: assert r.status==status
    except urllib.error.HTTPError as e:
        assert e.code==status,e.code
PY
"""
if len(sys.argv)==2:
    command = ("set -e\n" + once + """
cd /tmp
for file in video.py image.py; do
    echo offline-test | python3 "$file" start --request-id native --prompt-file /dev/stdin
    python3 "$file" poll --request-id native
done
""" + command)
if runtime == "codex":
    p = subprocess.Popen(["codex-app-server"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)

    def rpc(i, method, params):
        p.stdin.write(json.dumps({"id": i, "method": method, "params": params}) + "\n")
        p.stdin.flush()
        for line in p.stdout:
            r = json.loads(line)
            if r.get("id") == i:
                return r["result"]

    try:
        rpc(1, "initialize", {"clientInfo": {"name": "local-probe", "version": "1"}})
        result = rpc(2, "command/exec", {"command": ["sh", "-c", command], "cwd": "/tmp",
                     "sandboxPolicy": {"type": "workspaceWrite", "networkAccess": True}})
        assert result["exitCode"] == 2, result
    finally:
        p.terminate()
        p.wait(timeout=5)
elif runtime == "hermes":
    sys.path.insert(0, "/opt/hermes-src")
    from tools.terminal_tool import terminal_tool
    result = json.loads(terminal_tool(command=command, workdir="/tmp"))
    assert result["exit_code"] == 2, result
elif runtime == "qwenpaw":
    import asyncio
    from qwenpaw.agents.tools.shell import execute_shell_command
    result = asyncio.run(execute_shell_command("(\n"+command + " || test $? = 2\n)", cwd=Path("/tmp")))
    assert "offline123" in str(result), result
elif runtime == "deepseek":
    subprocess.run(["node", "--input-type=module"], cwd="/opt/agentteams/dsh", check=True, text=True,
                   input="""
import {Context} from '@deepseek-ai/cordis'
import Bash from '@deepseek-ai/dsh-bash-local'
import Local from '@deepseek-ai/dsh-subprocess-local'
const ctx = new Context()
ctx.plugin(Local)
ctx.plugin(Bash)
await new Promise(resolve => setImmediate(resolve))
const run = await ctx.shell.execute(ctx.shell.resolve({command: %s, workdir: "/tmp"}))
const result = await run.result()
if (result.exitCode !== 2) throw Error(JSON.stringify(result))
""" % json.dumps(command))
elif runtime == "qoder":
    sys.path.insert(0, "/opt/at")
    import account
    account.HOME.mkdir(exist_ok=True)
    os.chown(account.HOME, account.UID, account.UID)
    assert account.launch(["sh", "-c", command], worker=True).wait(timeout=20) == 2
    print("Qoder worker launcher only")
elif runtime == "antigravity":
    import agy_fixture
    agy_fixture.exercise(once)
    sys.exit(0)
elif runtime == "claudecode":
    from claude_fixture import run_bash
    run_bash(command)
else:
    raise ValueError(runtime)

assert json.loads(Path("/tmp/native.json").read_text())["task_id"] == "offline123"
print("verified native script submission and poll")
