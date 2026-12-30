"""Opt-in Codex CLI evaluation of synthetic tasks in isolated ephemeral threads."""

import hashlib
import json
import os
import queue
import subprocess
import tempfile
import threading
import time
import tomllib
from pathlib import Path


def chat(payload):
    model = payload["model"]
    tools = payload.get("tools", [])
    messages = payload["messages"]
    system = messages[0]["content"]
    if (
        messages[0]["role"] != "system"
        or messages[-1]["role"] != "user"
        or any(
            m["role"] not in ("user", "assistant") or m.get("tool_calls")
            for m in messages[1:]
        )
    ):
        raise ValueError(
            "Codex evaluation requires a fresh dialogue ending in a user request"
        )
    dyn = [
        dict(
            type="function",
            name=f["name"],
            description=f.get("description", ""),
            inputSchema=f["parameters"],
            deferLoading=False,
        )
        for f in [t["function"] for t in tools]
    ]
    with tempfile.TemporaryDirectory(prefix="task-eval-") as tmp:
        config = Path.home() / ".codex/config.toml"
        cfg = tomllib.loads(config.read_text()) if config.exists() else {}
        flags = [
            "-c",
            "features.skip_host_skill_discovery=true",
            "-c",
            "features.omit_skill_descriptions=true",
        ]
        for feature in (
            "chronicle",
            "hooks",
            "plugins",
            "shell_tool",
            "in_app_browser",
            "shell_snapshot",
        ):
            flags.extend(["-c", "features." + feature + "=false"])
        for key in cfg.get("mcp_servers", {}):
            flags.extend(["-c", f'mcp_servers."{key}".enabled=false'])
        p = subprocess.Popen(
            [
                "codex",
                "app-server",
                *flags,
                "-c",
                "mcp_servers={}",
                "-c",
                "features.apps=false",
                "-c",
                "features.memories=false",
                "-c",
                "features.multi_agent=false",
                "-c",
                'web_search="disabled"',
                "-c",
                "project_doc_max_bytes=0",
            ],
            cwd=tmp,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            text=True,
            env={
                k: v
                for k, v in os.environ.items()
                if k in {"HOME", "PATH", "LANG", "TMPDIR", "USER", "SHELL"}
            },
        )
        q = queue.Queue()

        def reader():
            for line in p.stdout:
                q.put(json.loads(line))
            q.put(None)

        threading.Thread(target=reader, daemon=True).start()

        def send(i, method, **params):
            d = dict(method=method, params=params)
            if i:
                d["id"] = i
            p.stdin.write(json.dumps(d) + "\n")
            p.stdin.flush()

        def get():
            d = q.get(timeout=100)
            if d is None:
                raise Exception("server died")
            if "error" in d:
                raise Exception(d["error"])
            return d

        def request(i, method, **params):
            send(i, method, **params)
            while True:
                d = get()
                if d.get("id") == i:
                    return d["result"]

        try:
            request(
                1,
                "initialize",
                clientInfo=dict(name="task_eval", title="Task evaluation", version="1"),
                capabilities={"experimentalApi": True},
            )
            send(None, "initialized")
            r = request(
                2,
                "thread/start",
                model=model,
                allowProviderModelFallback=False,
                cwd=tmp,
                ephemeral=True,
                approvalPolicy="never",
                sandbox="read-only",
                baseInstructions=system,
                developerInstructions="",
                environments=[],
                dynamicTools=dyn,
                config={
                    "memories.use_memories": False,
                    "memories.generate_memories": False,
                },
            )
            if r["model"] != model:
                raise ValueError("Evaluation model did not match request")
            t = r["thread"]["id"]
            if r["thread"].get("turns"):
                raise ValueError("Evaluation thread already has history")
            history = [
                dict(
                    type="message",
                    role=m["role"],
                    content=[
                        dict(
                            type="input_text" if m["role"] == "user" else "output_text",
                            text=m["content"],
                        )
                    ],
                )
                for m in messages[1:-1]
            ]
            if history:
                request(3, "thread/inject_items", threadId=t, items=history)
            send(
                4,
                "turn/start",
                threadId=t,
                model=model,
                effort="low",
                input=[dict(type="text", text=messages[-1]["content"])],
                outputSchema=payload.get("format"),
            )
            calls = []
            reads = []
            usage = None
            usage_events = []
            item_types = []
            status = None
            content = ""
            while True:
                d = get()
                method = d.get("method")
                a = d.get("params", {})
                if method == "item/completed":
                    item_types.append(a["item"]["type"])
                if method == "item/completed" and a["item"]["type"] == "agentMessage":
                    content = a["item"]["text"]
                if method == "thread/tokenUsage/updated":
                    usage = a["tokenUsage"]["total"]
                    # Events can trail calls or repeat. Store counters, not
                    # event payloads. Use the last total for the whole thread.
                    point = dict(input=usage.get("inputTokens"), output=usage.get("outputTokens"),
                                 cached=usage.get("cachedInputTokens"),
                                 last_input=(a["tokenUsage"].get("last") or {}).get("inputTokens"),
                                 observed_reads=len(reads))
                    if not usage_events or point != usage_events[-1]:
                        usage_events.append(point)
                if method == "item/tool/call":
                    call = dict(function=dict(name=a["tool"], arguments=a["arguments"]))
                    if (not calls and payload.get("read_fixture")
                            and len(reads) < payload.get("read_budget", 2)):
                        try:
                            result = payload["read_fixture"](call)
                        except (ValueError, KeyError, TypeError):
                            result = None
                        if result is not None:
                            reads.append(call)
                            reply = dict(
                                id=d["id"],
                                result=dict(
                                    success=True,
                                    contentItems=[
                                        dict(
                                            type="inputText",
                                            text=(payload["task_json"](result)
                                                  if "task_json" in payload and a["tool"] != "read"
                                                  else json.dumps(result, ensure_ascii=False)),
                                        )
                                    ],
                                ),
                            )
                            p.stdin.write(json.dumps(reply) + "\n")
                            p.stdin.flush()
                            continue
                    calls.append(call)
                    if len(calls) == 1:
                        # Allow the usage event to arrive. Missing usage fails this trial.
                        time.sleep(1.5)
                        send(5, "turn/interrupt", threadId=t, turnId=a["turnId"])
                if method == "error" and not a.get("willRetry"):
                    raise Exception(a["error"]["message"])
                if method == "turn/completed":
                    status = a["turn"]["status"]
                    if status == "failed":
                        raise Exception(a["turn"]["error"])
                    break
            if (
                not usage
                or not usage.get("inputTokens")
                or status != ("interrupted" if calls else "completed")
            ):
                raise RuntimeError(f"Missing usage or unexpected turn status {status}")
            return dict(
                live_reads=reads,
                usage_events=usage_events,
                item_types=item_types,
                message=dict(content=content, tool_calls=calls),
                prompt_eval_count=usage["inputTokens"],
                eval_count=usage["outputTokens"],
                thread_fingerprint=hashlib.sha256(t.encode()).hexdigest()[:16],
            )
        finally:
            p.terminate()
            try:
                p.wait(timeout=3)
            except subprocess.TimeoutExpired:
                p.kill()
                p.wait()
