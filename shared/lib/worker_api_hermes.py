"""One isolated Hermes AIAgent turn per Worker API request."""
import json
import os
from pathlib import Path
import sys
import tempfile


# runtime_supervisor runs under system Python. Hermes and PyYAML are
# installed in a separate virtual environment in the managed Worker image.
PYTHON = "/opt/venv/hermes/bin/python"


def adapter():
    if os.getenv("AGENTTEAMS_HERMES_PROMPT_ORIGIN_SIGNER") or not os.access(PYTHON, os.X_OK):
        return None
    return invoke


def invoke(messages):
    from worker_api_adapters import prompt, run

    name = os.environ["AGENTTEAMS_WORKER_NAME"]
    home = Path(os.getenv("AGENTTEAMS_WORKER_HOME") or Path("/root/agentteams-fs/agents") / name)
    with tempfile.TemporaryDirectory(prefix="worker-hermes-") as tmp:
        env = dict(PATH=os.environ["PATH"], HOME=tmp, HERMES_HOME=tmp, TERMINAL_CWD=tmp)
        payload = dict(name=name, config=str(home / "runtime/runtime.yaml"),
                       gateway=os.environ["AGENTTEAMS_AI_GATEWAY_URL"],
                       key=os.environ["AGENTTEAMS_WORKER_GATEWAY_KEY"], text=prompt(messages))
        return run([PYTHON, "-I", str(Path(__file__).resolve())], json.dumps(payload), env, tmp)


def turn(payload, record, agent_type):
    member = record["member"]
    name = payload["name"]
    model = record["desired"]["model"]
    base = model["gatewayUrl"].rstrip("/").removesuffix("/v1")
    if (record.get("apiVersion") != "agentteams.io/v1beta1" or record.get("kind") != "MemberRuntimeConfig"
            or member.get("runtime") != "hermes" or member.get("runtimeName") != name
            or record["storage"]["memberPrefix"] != "agents/" + name
            or not base or base != payload["gateway"].rstrip("/").removesuffix("/v1")
            or not payload["key"] or not model.get("model")):
        raise ValueError("Unexpected Hermes Worker configuration")

    class TextAgent(agent_type):
        def _execute_tool_calls(self, *args, **kwargs):
            raise RuntimeError("Worker API does not execute Hermes tools")

    agent = TextAgent(base_url=base + "/v1", api_key=payload["key"], model=model["model"],
                      provider="custom", api_mode="chat_completions", max_iterations=1,
                      enabled_toolsets=[], skip_context_files=True, skip_memory=True,
                      skip_background_review=True, quiet_mode=True, save_trajectories=False)
    if agent.tools or agent.valid_tool_names:
        raise RuntimeError("Hermes unexpectedly enabled tools")
    result = agent.run_conversation(payload["text"], system_message="You are a concise assistant.")
    answer = result.get("final_response")
    if result.get("failed") or not result.get("completed") or not isinstance(answer, str) or not answer.strip():
        raise RuntimeError("Hermes turn failed")
    return answer


if __name__ == "__main__":
    # Reserve a clean result channel before loading SDK modules or plugins.
    with os.fdopen(os.dup(1), "w", encoding="utf-8") as output:
        os.dup2(2, 1)
        import yaml
        from run_agent import AIAgent

        request = json.load(sys.stdin)
        config = yaml.safe_load(Path(request["config"]).read_text())
        output.write(turn(request, config, AIAgent))
