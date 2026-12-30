"""Single-turn QwenPaw Agent with an empty toolkit and no shared workspace."""
import asyncio
import contextlib
import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile


def adapter():
    if (os.getenv("AGENTTEAMS_QWENPAW_PROMPT_ORIGIN_SIGNER")
            or not importlib.util.find_spec("qwenpaw")
            or not importlib.util.find_spec("agentscope")):
        return None
    return _invoke


def _invoke(messages):
    from worker_api_adapters import prompt, provider, run

    p = provider("qwenpaw")
    # Keep the provider credential off argv, the environment and the prompt.
    data = json.dumps(dict(name=os.environ["AGENTTEAMS_WORKER_NAME"],
                           model=p["models"][0]["id"], endpoint=p["baseUrl"],
                           key=p["apiKey"], prompt=prompt(messages)))
    with tempfile.TemporaryDirectory(prefix="worker-qwenpaw-") as home:
        env = dict(HOME=home, PATH=os.environ["PATH"],
                   QWENPAW_WORKING_DIR=str(Path(home, ".qwenpaw")),
                   QWENPAW_LOG_LEVEL="error", OTEL_SDK_DISABLED="true")
        answer = run([sys.executable, "-I", str(Path(__file__).resolve())], data, env, home)
        return json.loads(answer)


async def _turn(name, model, endpoint, key, prompt):
    from qwenpaw.agents.react_agent import QwenPawAgent
    from qwenpaw.config.config import AgentProfileConfig
    from agentscope.agent import ReActConfig
    from agentscope.credential import OpenAICredential
    from agentscope.message import Msg, TextBlock
    from agentscope.model import OpenAIChatModel
    from agentscope.tool import Toolkit

    agent = QwenPawAgent(
        name=name,
        model=OpenAIChatModel(credential=OpenAICredential(api_key=key, base_url=endpoint),
                              model=model, stream=False, max_retries=0),
        system_prompt=f"You are {name}. Answer with text only. No tools are available.",
        toolkit=Toolkit(), react_config=ReActConfig(max_iters=1), middlewares=[],
        agent_config=AgentProfileConfig(id=name, name=name), workspace_dir=Path.cwd(),
    )
    try:
        reply = await agent.reply(Msg(name="user", role="user", content=[TextBlock(text=prompt)]))
        if reply.finished_reason != "completed" or reply.role != "assistant":
            raise RuntimeError("QwenPaw turn did not complete")
        return reply.get_text_content()
    finally:
        await agent.close()


if __name__ == "__main__":
    with contextlib.redirect_stdout(sys.stderr):
        text = asyncio.run(_turn(**json.load(sys.stdin)))
    print(json.dumps(text))
