"""Local fixture for TestWorkerAPIHigress. No model accounts or Matrix service required."""
import json
import os
from pathlib import Path
from http.server import BaseHTTPRequestHandler, HTTPServer
from threading import Thread
from worker_api import listener


class Model(BaseHTTPRequestHandler):
    def do_POST(self):
        assert self.headers["Authorization"] == "Bearer probe-only"
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))))
        if self.path == "/v1/chat/completions":
            assert not body.get("tools")
            result = dict(id="fixture", object="chat.completion", created=1, model=body["model"],
                          choices=[dict(index=0, finish_reason="stop",
                                        message=dict(role="assistant", content="worker-api-ok"))],
                          usage=dict(prompt_tokens=1, completion_tokens=2, total_tokens=3))
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps(result).encode())
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        if self.path.startswith("/v1/messages"):
            assert not body.get("tools")
            message = dict(id="msg_test", role="assistant", type="message", model="claude-sonnet-4-6",
                           content=[], stop_reason=None, usage=dict(input_tokens=8, output_tokens=0))
            for event in [
                dict(type="message_start", message=message),
                dict(type="content_block_start", index=0, content_block=dict(type="text", text="")),
                dict(type="content_block_delta", index=0, delta=dict(type="text_delta", text="worker-api-ok")),
                dict(type="content_block_stop", index=0),
                dict(type="message_delta", delta=dict(stop_reason="end_turn"), usage=dict(output_tokens=4)),
                dict(type="message_stop"),
            ]:
                self.wfile.write(("event: " + event["type"] + "\ndata: " + json.dumps(event) + "\n\n").encode())
            return
        assert self.path == "/v1/responses"
        # Codex may offer its user-facing progress message channel.
        assert all(tool.get("name") == "message_user" for tool in body.get("tools", []))
        item = {"type": "message", "id": "item_1", "role": "assistant",
                "content": [{"type": "output_text", "text": "worker-api-ok"}]}
        events = [
            {"type": "response.created", "response": {"id": "resp_1"}},
            {"type": "response.output_item.added", "item": {**item, "content": []}},
            {"type": "response.output_text.delta", "delta": "worker-api-ok"},
            {"type": "response.output_item.done", "item": item},
            {"type": "response.completed", "response": {"id": "resp_1", "status": "completed", "output": [item]}},
        ]
        for data in events:
            self.wfile.write(b"data: " + json.dumps(data).encode() + b"\n\n")


if __name__ == "__main__":
    name = os.environ["AGENTTEAMS_WORKER_CR_NAME"]
    assert name.startswith("at-invoke-probe-")
    import tempfile
    runtime = os.getenv("PROBE_RUNTIME", "codex")
    os.environ.update(AGENTTEAMS_WORKER_NAME=name, AGENTTEAMS_WORKER_GATEWAY_KEY="probe-only",
                      AGENTTEAMS_WORKER_MATRIX_TOKEN="not-used", HOME=tempfile.mkdtemp())
    os.environ["AGENTTEAMS_WORKER_HOME"] = os.environ["HOME"]
    path = Path(os.environ["HOME"]) / "runtime/runtime.yaml"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps({
        "kind": "MemberRuntimeConfig", "apiVersion": "agentteams.io/v1beta1",
        "storage": {"memberPrefix": "agents/" + name},
        "member": {"runtime": runtime, "runtimeName": name, "matrixUserId": "@unused:invalid"},
        "matrix": {"transport": {"homeserver": "https://invalid.invalid"}},
        "desired": {"model": {"model": "gpt-5" if runtime == "codex" else "claude-sonnet-4-6",
                              "gatewayUrl": "http://127.0.0.1:18962/v1"}},
    }))
    model = HTTPServer(("127.0.0.1", 18962), Model)
    Thread(target=model.serve_forever, daemon=True).start()
    if os.getenv("PROBE_NATIVE_ONLY"):
        from worker_api_adapters import adapter_for
        assert adapter_for(runtime)([{"role": "user", "content": "hello"}]) == "worker-api-ok"
        print(runtime, "native probe passed")
    else:
        listener(runtime).serve_forever()
