"""Serve one deterministic tool call to the real bundled Claude Code CLI."""
import glob
import json
import os
import subprocess
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def run_bash(command):
    class Messages(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            done = "tool_result" in json.dumps(payload.get("messages", []))
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()

            def send(kind, **kwargs):
                data = json.dumps(dict(type=kind, **kwargs))
                self.wfile.write(f"event: {kind}\ndata: {data}\n\n".encode())

            send("message_start", message=dict(type="message", id="msg_test", role="assistant",
                 model=payload.get("model"), content=[], stop_reason=None,
                 usage=dict(input_tokens=10, output_tokens=0)))
            if done:
                block = dict(type="text", text="")
                delta = dict(type="text_delta", text="done")
            else:
                block = dict(type="tool_use", name="Bash", id="toolu_test", input={})
                delta = dict(type="input_json_delta", partial_json=json.dumps({"command": command}))
            send("content_block_start", index=0, content_block=block)
            send("content_block_delta", index=0, delta=delta)
            send("content_block_stop", index=0)
            send("message_delta", delta=dict(stop_reason="end_turn" if done else "tool_use"),
                 usage=dict(output_tokens=10))
            send("message_stop")

    server = ThreadingHTTPServer(("127.0.0.1", 0), Messages)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    cli, = glob.glob("/usr/local/lib/python*/site-packages/claude_agent_sdk/_bundled/claude")
    env = dict(os.environ, ANTHROPIC_BASE_URL=f"http://127.0.0.1:{server.server_port}",
               ANTHROPIC_API_KEY="dummy", CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1")
    try:
        subprocess.run([cli, "-p", "Run the offline fixture", "--no-session-persistence",
                        "--tools", "Bash", "--allowedTools", "Bash", "--max-turns", "3"],
                       env=env, check=True, timeout=30)
    finally:
        server.shutdown()
        server.server_close()
