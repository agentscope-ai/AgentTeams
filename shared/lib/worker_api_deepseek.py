"""One isolated DSH headless profile per Worker API request."""
import json
import os
from pathlib import Path
import shutil
import tempfile

from worker_api_adapters import prompt, provider, run


# The patch targets the pinned headless profile. Review new bundled tools
# before adding a version here. Never inherit the Matrix profile or MCP.
_VERSION = "0.3.0-rc.4"
_DISABLED = """
session-title-llm session-telemetry-otel tool-bash tool-pwsh tool-jobs
tool-fs tool-fs-search agent-instructions skill-filesystem tool-skill
upstream-skills tool-agent-team tool-subagent-control tool-subagent
tool-subagent-fork tool-workflow tool-todo tool-goal tool-web mcp-resources
llm-deepseek llm-deepseek-account user-questions plan-mode
""".split()


def _patches(model, url):
    # Match the managed DSH bridge's model protocol selection.
    api = ("openai-responses" if model.rsplit("/", 1)[-1].lower().startswith("gpt-")
           else "openai-completions")
    name = "agentteams-gateway"
    route = dict(api=api, baseURL=url, apiKeyEnv="DEEPSEEK_API_KEY",
                 defaultMaxTokens=16384, models=[dict(id=model, compat={"supportsStrictMode": True})])
    return [dict(id=key, disabled=True) for key in _DISABLED] + [
        dict(id="agent-default-model", config=dict(provider=name, model=model)),
        dict(id="llm-pi-ai", config=dict(providers={name: route})),
    ]


def adapter():
    binary = shutil.which("dsh")
    if not binary or os.getenv("AGENTTEAMS_DSH_PROMPT_ORIGIN_SIGNER"):
        return None
    try:
        manifest = Path(binary).resolve().parent.parent / "package.json"
        package = json.loads(manifest.read_text())
        if (not isinstance(package, dict) or package.get("name") != "@deepseek-ai/dsh"
                or package.get("version") != _VERSION):
            return None
    except (ValueError, OSError, RuntimeError):
        return None

    def invoke(messages):
        config = provider("deepseek-harness")
        patches = _patches(config["models"][0]["id"], config["baseUrl"])
        with tempfile.TemporaryDirectory(prefix="worker-dsh-") as tmp:
            overlay = Path(tmp, "api.yml")
            overlay.write_text(json.dumps(patches))
            env = dict(HOME=tmp, PATH=os.environ["PATH"], DSH_HOME=tmp + "/.dsh",
                       DEEPSEEK_API_KEY=config["apiKey"])
            return run([binary, "--profile", "headless", "--patch", str(overlay),
                        "--permission-mode", "read-only", "--approval-policy", "never", "-"],
                       prompt(messages), env, tmp)

    return invoke
