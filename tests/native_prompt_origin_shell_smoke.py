"""Exercise installed Python Harness shell tools against the local prompt relay."""

import asyncio
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory


def native(cli, target, prompt, etag):
    workspace = Path(prompt).parent
    args = [cli, "prompt", "set", "--worker", target, "--file", prompt, "--etag", etag]
    command = shlex.join(args) + " && printf PROMPT_RELAY_OK"
    harness = os.environ["AGENTTEAMS_PROMPT_FIXTURE_HARNESS"]
    if harness == "qwenpaw":
        from qwenpaw.agents.tools.shell import execute_shell_command

        result = asyncio.run(execute_shell_command(command, timeout=15, cwd=workspace))
        output = "".join(getattr(block, "text", "") for block in result.content)
    elif harness == "hermes":
        from tools.terminal_tool import terminal_tool

        result = json.loads(terminal_tool(command, workdir=str(workspace), timeout=15))
        assert result.get("exit_code") == 0, result
        output = result["output"]
    else:
        raise ValueError(f"Unsupported fixture Harness: {harness}")
    assert "PROMPT_RELAY_OK" in output, output
    print(f"PASS: {harness} native shell used the protected prompt relay")


def run(cli, target, source_file, etag):
    with TemporaryDirectory(prefix="native-prompt-origin-") as directory:
        prompt = Path(directory) / "AGENTS.md"
        shutil.copyfile(source_file, prompt)
        os.chown(directory, 1000, 1000)
        os.chown(prompt, 1000, 1000)
        env = {name: os.environ[name] for name in (
            "PATH", "PYTHONPATH", "AGENTTEAMS_PROMPT_FIXTURE_HARNESS",
            "AGENTTEAMS_CONTROLLER_URL", "AGENTTEAMS_AUTH_TOKEN", "AGENTTEAMS_PROMPT_ORIGIN_SOCKET",
        )}
        env.update(HOME=directory, HERMES_HOME=directory, TERMINAL_ENV="local")
        subprocess.run(
            ["setpriv", "--reuid", "1000", "--regid", "1000", "--clear-groups", "--no-new-privs",
             sys.executable, __file__, "--native", cli, target, str(prompt), etag],
            cwd=directory, env=env, check=True,
        )


if __name__ == "__main__":
    if sys.argv[1] == "--native":
        native(*sys.argv[2:])
    else:
        run(*sys.argv[1:])
