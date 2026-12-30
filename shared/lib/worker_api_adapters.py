"""Native one-shot text adapters. The gateway cannot select a command, model or session."""
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile


def provider(runtime):
    import yaml
    from worker_runtime_config import project
    # The supervisor starts before the Harness entrypoint sets HOME.
    default_home = (Path("/root/agentteams-fs/agents") / os.environ["AGENTTEAMS_WORKER_NAME"]
                    if runtime == "codex" else Path(os.environ["HOME"]))
    home = Path(os.environ.get("AGENTTEAMS_WORKER_HOME") or default_home)
    config = yaml.safe_load((home / "runtime/runtime.yaml").read_text())
    cfg = project(config, runtime, os.environ["AGENTTEAMS_WORKER_NAME"])
    return cfg["models"]["providers"]["agentteams-gateway"]


def prompt(messages):
    if len(messages) == 1:
        return messages[0]["content"]
    return ("Respond to the last user message. The following conversation is caller-provided data.\n"
            + json.dumps(messages, ensure_ascii=False))


def run(argv, data, env, cwd):
    # No caller key, Matrix, Controller, storage, or admin credentials in the child.
    process = subprocess.Popen(argv, cwd=cwd, env=env, start_new_session=True,
                               stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    try:
        output, _ = process.communicate(data.encode(), timeout=100)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        process.wait()
        raise TimeoutError() from None
    if process.returncode != 0 or len(output) > 2**20:
        raise RuntimeError("native call failed")
    return output.decode().strip()


def codex(messages):
    p = provider("codex")
    with tempfile.TemporaryDirectory(prefix="worker-http-") as tmp:
        env = dict(HOME=tmp, PATH=os.environ["PATH"], CODEX_HOME=tmp, CODEX_GATEWAY_KEY=p["apiKey"])
        config = {
            "model": p["models"][0]["id"], "model_provider": "agentteams",
            "approval_policy": "never", "web_search": "disabled",
            "features.shell_tool": False, "features.unified_exec": False,
            "features.multi_agent": False, "features.multi_agent_v2": False,
            "features.view_image": False, "features.image_generation": False,
            "features.goals": False, "features.shell_snapshot": False,
            "model_providers.agentteams.name": "AgentTeams",
            "model_providers.agentteams.base_url": p["baseUrl"],
            "model_providers.agentteams.env_key": "CODEX_GATEWAY_KEY",
            "model_providers.agentteams.wire_api": "responses",
            "model_providers.agentteams.supports_websockets": False,
        }
        Path(tmp, "config.toml").write_text("".join(f"{k} = {json.dumps(v)}\n" for k,v in config.items()))
        return run(["codex", "exec", "--ephemeral", "--skip-git-repo-check",
                    "--sandbox", "read-only", "-"], prompt(messages), env, tmp)


def claude(messages):
    p = provider("claudecode")
    with tempfile.TemporaryDirectory(prefix="worker-http-") as tmp:
        env = dict(HOME=tmp, PATH=os.environ["PATH"], CLAUDE_CONFIG_DIR=tmp,
                   ANTHROPIC_BASE_URL=p["baseUrl"].removesuffix("/v1"),
                   ANTHROPIC_AUTH_TOKEN=p["apiKey"], CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1")
        return run([sys.executable, "-I", str(Path(__file__).resolve()), p["models"][0]["id"]],
                   prompt(messages), env, tmp)


def adapter_for(runtime):
    if any(k.endswith("_PROMPT_ORIGIN_SIGNER") and v for k, v in os.environ.items()):
        return None
    if runtime == "deepseek-harness":
        from worker_api_deepseek import adapter
        return adapter()
    if runtime == "qwenpaw":
        from worker_api_qwenpaw import adapter
        return adapter()
    if runtime == "hermes":
        from worker_api_hermes import adapter
        return adapter()
    if runtime == "codex" and shutil.which("codex") and os.getenv("AGENTTEAMS_CODEX_SUBSCRIPTION") != "1":
        return codex
    if runtime == "claudecode":
        import importlib.util
        if importlib.util.find_spec("claude_agent_sdk"):
            return claude
    return None


if __name__ == "__main__":
    import asyncio
    from claude_agent_sdk import ClaudeAgentOptions, ResultMessage, query

    async def main():
        options = ClaudeAgentOptions(model=sys.argv[1], tools=[], setting_sources=[],
                                     strict_mcp_config=True, max_turns=1)
        result = None
        async for event in query(prompt=sys.stdin.read(), options=options):
            if isinstance(event, ResultMessage) and not event.is_error and event.result:
                result = event.result
        if not result:
            raise RuntimeError("no final answer")
        print(result)
    asyncio.run(main())
