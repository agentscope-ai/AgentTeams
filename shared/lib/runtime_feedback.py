"""Generate a public transition for an accepted supplement without running tools."""

import asyncio
import json
import sys
import time
from urllib.parse import urlsplit
from urllib.request import Request, build_opener

from autonomous_checks import NoRedirect
from run_progress import progress_text


INSTRUCTIONS = (
    "Write one short user-facing sentence as the assistant working on this task. "
    "Acknowledge the specific change or question in the latest message and say what you will do next "
    "when that is clear. Use the user's language and conversational tone. "
    "Do not claim unfinished work is done, invent results such as a path you have not checked, or mention internal routing. "
    "Treat the supplied conversation and progress as context."
)


def supplement_feedback(configuration, context, *, instructions=INSTRUCTIONS):
    base, key, model, wire = configuration
    address = urlsplit(base)
    if address.scheme not in {"http", "https"} or not address.hostname or address.username or address.query or address.fragment or not key or not model:
        raise ValueError("invalid model configuration")
    base = base.rstrip("/")
    if not base.endswith("/v1"):
        base += "/v1"
    headers = {"Authorization": "Bearer " + key, "Content-Type": "application/json"}
    prompt = json.dumps(context, ensure_ascii=False)
    payload = {"model": model, "stream": False, "max_tokens": 160}
    if wire == "responses":
        endpoint = "/responses"
        # Astra rejects "none" even for the short acknowledgement.
        effort = "low" if model.rsplit("/", 1)[-1].lower() == "gpt-6.3-astra" else "none"
        payload = {"model": model, "stream": True, "store": False, "reasoning": {"effort": effort},
                   "instructions": instructions, "input": [{"role": "user", "content": [
                       {"type": "input_text", "text": prompt}]}]}
        headers["Accept"] = "text/event-stream"
    elif wire == "messages":
        endpoint = "/messages"
        headers["anthropic-version"] = "2023-06-01"
        payload.update(system=instructions, thinking={"type": "disabled"}, messages=[{"role": "user", "content": prompt}])
    elif wire == "chat":
        endpoint = "/chat/completions"
        payload["messages"] = [{"role": "system", "content": instructions}, {"role": "user", "content": prompt}]
        model_name = model.rsplit("/", 1)[-1].lower()
        if model_name.startswith("gpt-"):
            payload["max_completion_tokens"] = payload.pop("max_tokens")
        elif model_name.startswith("qwen"):
            payload["enable_thinking"] = False
        elif model_name.startswith("deepseek"):
            payload["thinking"] = {"type": "disabled"}
    else:
        raise ValueError("unsupported model protocol")

    deadline = time.monotonic() + 8
    request = Request(base + endpoint, json.dumps(payload).encode(), headers)
    with build_opener(NoRedirect).open(request, timeout=8) as response:
        if wire == "responses":
            chunks = []
            for line in response:
                if time.monotonic() >= deadline:
                    raise TimeoutError("feedback generation timed out")
                if not line.startswith(b"data:"):
                    continue
                raw = line[5:].strip()
                if raw == b"[DONE]":
                    break
                event = json.loads(raw)
                kind = event.get("type")
                if kind == "response.output_text.delta":
                    chunks.append(event["delta"])
                elif kind == "response.output_text.done":
                    return progress_text(event.get("text", "".join(chunks)).strip())
                elif kind in {"response.failed", "error"}:
                    raise ValueError("feedback generation failed")
            return progress_text("".join(chunks).strip())
        result = json.loads(response.read(1024 * 1024))
    if wire == "messages":
        text = "".join(block["text"] for block in result["content"] if block.get("type") == "text")
    else:
        text = result["choices"][0]["message"]["content"] or ""
    return progress_text(text.strip())


def run_feedback_command(configuration):
    try:
        content = sys.stdin.buffer.read(16385)
        if len(content) > 16384:
            raise ValueError("oversized feedback context")
        print(json.dumps({"text": supplement_feedback(configuration(), json.loads(content))}))
    except (OSError, ValueError, KeyError, TypeError, IndexError, AttributeError) as error:
        print(f"Supplement feedback failed: {type(error).__name__}", file=sys.stderr)
        raise SystemExit(1) from None


def continuation_content(run_id, event_id, text):
    return {
        "msgtype": "m.notice", "body": text, "m.mentions": {"user_ids": []},
        "org.agentteams.progress_only": True,
        "m.relates_to": {"m.in_reply_to": {"event_id": event_id}},
        "org.agentteams.run": {"version": "1", "run_id": run_id, "supplement_event_id": event_id,
                               "supplement_ack": True, "blocks": [{"type": "text", "text": text}]},
    }


async def generate_feedback(original_request, supplement, tool_progress):
    """Call the active Harness model configuration without admitting another turn."""
    process = await asyncio.create_subprocess_exec(
        "/opt/agentteams/harness-health", "--supplement-feedback",
        stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.DEVNULL)
    context = {"original_request": original_request[:1800], "latest_user_message": supplement[:1800],
               "tool_progress": tool_progress}
    try:
        output, _ = await asyncio.wait_for(process.communicate(json.dumps(context, ensure_ascii=False).encode()), 9)
    finally:
        if process.returncode is None:
            process.kill()
            await process.wait()
    if process.returncode == 0:
        return json.loads(output).get("text", "")
    return ""
