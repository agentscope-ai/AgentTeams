"""Opt-in evaluation transport. Only synthetic fixtures should use DashScope."""
import json
import os
import time
from urllib.error import HTTPError
from urllib.request import Request, urlopen


def chat(payload):
    backend = os.getenv("AT_EVAL_BACKEND", "ollama")
    if backend == "codex":
        from task_model_codex import chat as codex_chat
        return codex_chat(payload)
    headers = {"Content-Type": "application/json"}
    if backend == "ollama":
        url = "http://127.0.0.1:11434/api/chat"
        body = payload
    elif backend == "dashscope":
        url = "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions"
        headers["Authorization"] = "Bearer " + os.environ["AGENTTEAMS_LLM_API_KEY"]
        options = payload["options"]
        body = dict(model=payload["model"], messages=payload["messages"],
                    temperature=options["temperature"], seed=options["seed"],
                    enable_thinking=payload["think"], max_tokens=options["num_predict"])
        if "tools" in payload:
            body.update(tools=payload["tools"], tool_choice="auto")
        else:
            body["response_format"] = dict(type="json_schema", json_schema=dict(
                name="response", strict=True, schema=payload["format"]))
    else:
        raise ValueError("Unknown AT_EVAL_BACKEND")
    req = Request(url, json.dumps(body).encode(), headers)
    for attempt in range(4):
        try:
            with urlopen(req, timeout=180) as response:
                result = json.load(response)
            break
        except HTTPError as error:
            if error.code not in (429, 500, 502, 503, 504) or attempt == 3:
                raise
            time.sleep(2 ** attempt)
    if backend == "ollama":
        return result
    cached = (result["usage"].get("prompt_tokens_details") or {}).get("cached_tokens")
    return dict(message=result["choices"][0]["message"],
                **({"cached_input_tokens": cached} if cached is not None else {}),
                prompt_eval_count=result["usage"]["prompt_tokens"],
                eval_count=result["usage"]["completion_tokens"])
