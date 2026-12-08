import asyncio
import base64
import json
import os
import pytest
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib/telemetry"))

from opentelemetry import trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
import at_telemetry as telemetry






def test_private_workspace_request_preserves_usage_without_exporting_content(monkeypatch):
    monkeypatch.setenv("AGENTTEAMS_OTEL_CAPTURE_CONTENT", "true")
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(telemetry.IdentityProcessor())
    provider.add_span_processor(SimpleSpanProcessor(telemetry.SanitizingExporter(exporter)))
    marker = "PRIVATE WORKSPACE PROMPT"
    token = telemetry._correlation.set({"agentteams.private_model_request": True})
    try:
        tracer = provider.get_tracer("workspace-prompt")
        with tracer.start_as_current_span("openai.chat", attributes={"gen_ai.operation.name": "chat"}) as span:
            span.set_attribute("gen_ai.system_instructions", marker)
            span.set_attribute("gen_ai.prompt.0.content", marker)
            span.set_attribute("gen_ai.usage.input_tokens", 12)
            span.add_event("gen_ai.system.message", {"content": marker})
            span.set_status(trace.Status(trace.StatusCode.ERROR, marker))
    finally:
        telemetry._correlation.reset(token)
        provider.shutdown()
    (span,) = exporter.get_finished_spans()
    assert span.attributes["gen_ai.usage.input_tokens"] == 12
    assert marker not in str(span.attributes)
    assert not span.events
    assert not span.status.description


def test_local_runtime_events_keep_model_tool_failures_without_content(tmp_path, monkeypatch):
    sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'shared/lib'))
    monkeypatch.setenv('AGENTTEAMS_LOG_DIR', str(tmp_path))
    monkeypatch.setenv('MODEL_API_KEY', 'secret-model-key')
    provider = TracerProvider()
    provider.add_span_processor(telemetry.RuntimeLogProcessor())
    tracer = provider.get_tracer('test')
    for kind, attrs, reason in [
        ('model', {'gen_ai.operation.name': 'chat', 'gen_ai.request.model': 'test-model'}, 'HTTP 401 api_key=secret-model-key'),
        ('tool', {'gen_ai.operation.name': 'execute_tool', 'gen_ai.tool.name': 'shell'}, 'command exited 127'),
    ]:
        with tracer.start_as_current_span(kind, attributes={**attrs, 'gen_ai.input.messages': 'PRIVATE PROMPT',
                                                           'gen_ai.tool.call.arguments': 'PRIVATE ARGUMENTS'}) as span:
            span.set_status(trace.Status(trace.StatusCode.ERROR, reason))
    records = [json.loads(line) for line in (tmp_path / 'events.jsonl').read_text().splitlines()]
    ends = [record for record in records if record['event'].endswith('.end')]
    assert [record['status'] for record in ends] == ['failed', 'failed']
    assert 'HTTP 401' in ends[0]['error']
    assert '127' in ends[1]['error']
    raw = json.dumps(records)
    for private in ['secret-model-key', 'PRIVATE PROMPT', 'PRIVATE ARGUMENTS']:
        assert private not in raw
    provider.shutdown()


def test_local_only_bootstrap_does_not_create_a_remote_exporter(tmp_path):
    environment = {**os.environ, 'AGENTTEAMS_OTEL_ENABLED': 'false', 'AGENTTEAMS_LOG_CAPTURED': '1',
                   'AGENTTEAMS_LOG_NATIVE_EVENTS': '1', 'AGENTTEAMS_OTEL_RUNTIME': 'hermes',
                   'AGENTTEAMS_LOG_DIR': str(tmp_path),
                   'PYTHONPATH': os.pathsep.join(str(Path(__file__).resolve().parents[1] / path)
                                               for path in ['shared/lib', 'shared/lib/telemetry'])}
    result = subprocess.run([sys.executable, '-c',
        'import at_telemetry as t; import os; '
        'assert os.environ["AGENTTEAMS_OTEL_CAPTURE_CONTENT"] == "false"; '
        'assert all(not isinstance(p, t.BatchSpanProcessor) for p in t._provider._active_span_processor._span_processors)'],
        env=environment, capture_output=True, text=True, timeout=15)
    assert result.returncode == 0, result.stderr


def test_team_identity_follows_projected_runtime_across_reassignment(tmp_path, monkeypatch):
    import at_runtime_adapters as adapters
    runtime = tmp_path / 'runtime.yaml'
    monkeypatch.setenv('TEAMHARNESS_RUNTIME_CONFIG', str(runtime))
    monkeypatch.setenv('AGENTTEAMS_TEAM_NAME', 'stale-team')
    runtime.write_text('team:\n  name: first-team\nmember:\n  role: worker\n')
    fields = adapters.enrich_task({}, None)
    assert fields['agentteams.team.id'] == 'first-team'
    runtime.write_text('team:\n  name: second-team\nmember:\n  role: worker\n')
    fields = adapters.enrich_task(fields, None)
    assert fields['agentteams.team.id'] == 'second-team'
    runtime.write_text('member:\n  role: standalone\n')
    assert 'agentteams.team.id' not in adapters.enrich_task(fields, None)


def test_adapter_installation_failure_is_reported_without_breaking_import(monkeypatch):
    import at_runtime_adapters as adapters
    monkeypatch.setattr(adapters, '_adapter_errors', [])
    monkeypatch.setattr(adapters.wrapt, 'register_post_import_hook', lambda callback, name: callback(object()))
    def incompatible(module):
        raise AttributeError('changed framework API')
    adapters.register_hook(incompatible, 'framework.module')
    assert adapters._adapter_errors == ['Telemetry adapter framework.module failed: AttributeError']




def test_unspanned_warnings_reach_stderr_fallback():
    # G-04 (DEF-COORD-503 follow-up, adjudicated 2026-11-28): with no active span
    # the TraceLogHandler used to drop WARNING+ records (the F7 "three surfaces
    # all blind" condition). They must now reach stderr.
    environment = {**os.environ, 'PYTHONPATH': str(Path(__file__).resolve().parents[1] / 'shared/lib/telemetry')}
    result = subprocess.run([sys.executable, '-c',
                            'import logging\nimport at_telemetry\n'
                            'at_telemetry.capture_logs()\n'
                            'logging.getLogger("probe.f7").warning("unspanned-warning-marker")\n'],
                            env=environment, capture_output=True, text=True, timeout=15)
    assert result.returncode == 0, result.stderr
    assert "unspanned-warning-marker" in result.stderr
    assert "WARNING probe.f7" in result.stderr


def test_startup_allows_runtime_to_configure_logging():
    environment = {**os.environ, 'AGENTTEAMS_OTEL_ENABLED': 'true', 'AGENTTEAMS_OTEL_RUNTIME': 'qwenpaw',
                   'PYTHONPATH': str(Path(__file__).resolve().parents[1] / 'shared/lib/telemetry')}
    result = subprocess.run([sys.executable, '-c', 'import logging; logging.basicConfig(level=logging.INFO); assert logging.getLogger().level == logging.INFO; import at_telemetry; at_telemetry.capture_logs(); at_telemetry.capture_logs(); assert sum(isinstance(h, at_telemetry.TraceLogHandler) for h in logging.getLogger().handlers) == 1'],
                            env=environment, capture_output=True, text=True, timeout=15)
    assert result.returncode == 0, result.stderr


def test_otlp_auth_credentials_are_redacted_even_when_decoded_from_headers(monkeypatch):
    from urllib.parse import quote
    secret = "sk-private-tracing-project"
    credential = base64.b64encode(("pk-project:" + secret).encode()).decode()
    headers = "Authorization=" + quote("Basic " + credential) + ",x-langfuse-ingestion-version=4"
    monkeypatch.setenv("OTEL_EXPORTER_OTLP_HEADERS", headers)
    source = {"tool_output": f"headers={headers}; decoded=Basic {credential}; secret={secret}",
              "OTEL_EXPORTER_OTLP_TRACES_HEADERS": headers}
    cleaned = json.dumps(telemetry.sanitize(source))
    assert secret not in cleaned
    assert credential not in cleaned
    assert headers not in cleaned
    assert source["OTEL_EXPORTER_OTLP_TRACES_HEADERS"] == headers


def test_sanitize_structured_content_and_boundaries(monkeypatch):
    monkeypatch.setenv("DEMO_LLM_API_KEY", "live-key-for-test-only")
    source = {"messages": [{"content": "result live-key-for-test-only"}],
              "api_key": "credential", "Authorization": "Bearer credential"}
    cleaned = telemetry.sanitize(source)
    assert cleaned["api_key"] == "[REDACTED]"
    assert "live-key-for-test-only" not in json.dumps(cleaned)
    assert source["api_key"] == "credential"
    bounded = telemetry.capture("x" * 300000)
    assert bounded["truncated"] and bounded["original_bytes"] == 300002
    assert len(bounded["sha256"]) == 64


@pytest.mark.parametrize('enabled', [True, False])
def test_large_model_and_tool_io_survive_export_with_redaction(monkeypatch, enabled):
    monkeypatch.setenv('AGENTTEAMS_OTEL_CAPTURE_CONTENT', str(enabled).lower())
    monkeypatch.setenv('MODEL_API_KEY', 'fixture-private-credential')
    payload = {'text': '完整输入输出' * 60000 + ' END-OF-NATIVE-CONTENT',
               'authorization': 'Bearer fixture-private-credential'}
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(telemetry.SanitizingExporter(exporter)))
    try:
        tracer = provider.get_tracer('test')
        with tracer.start_as_current_span('model', attributes={
            'gen_ai.operation.name': 'chat', 'gen_ai.input.messages': json.dumps(payload),
            'gen_ai.output.messages': json.dumps(payload), 'langfuse.trace.input': json.dumps(payload),
            'langfuse.trace.output': json.dumps(payload), 'diagnostic.note': 'x' * 300000,
        }):
            pass
        with tracer.start_as_current_span('tool') as span:
            telemetry.set_io(span, input=payload, output=payload)
        spans = exporter.get_finished_spans()
        assert len(spans) == 2
        for span in spans:
            for field in ('input', 'output'):
                key = 'langfuse.observation.' + field
                if enabled:
                    captured = json.loads(span.attributes[key])
                    assert captured['text'] == payload['text']
                    assert captured['authorization'] == '[REDACTED]'
                else:
                    assert key not in span.attributes
            assert 'fixture-private-credential' not in json.dumps(dict(span.attributes))
        assert json.loads(spans[0].attributes['diagnostic.note'])['truncated'] is True
        for field in ('input', 'output'):
            key = 'langfuse.trace.' + field
            if enabled:
                assert json.loads(spans[0].attributes[key])['text'] == payload['text']
            else:
                assert key not in spans[0].attributes
        assert payload['authorization'] == 'Bearer fixture-private-credential'
    finally:
        provider.shutdown()


def test_session_identity_and_causal_link_are_worker_scoped(monkeypatch):
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "one")
    one = telemetry.session_key("matrix:room", user_id="u")
    assert one == telemetry.session_key("matrix:room", user_id="u")
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "two")
    assert one != telemetry.session_key("matrix:room", user_id="u")
    assert one != telemetry.session_key("matrix:room", user_id="other")


def test_async_generator_context_is_detached_before_yield_and_close():
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(telemetry.IdentityProcessor())
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    tracer = provider.get_tracer("test")

    async def source():
        with tracer.start_as_current_span("child"):
            await asyncio.sleep(0)
        yield "first"
        yield "second"

    async def run():
        root = tracer.start_span("turn")
        stream = telemetry.trace_stream(source(), root, {"agentteams.task.id": "task"})
        assert await anext(stream) == "first"
        assert telemetry._correlation.get() == {}
        assert not trace.get_current_span().get_span_context().is_valid
        await asyncio.create_task(stream.aclose())

    asyncio.run(run())
    spans = exporter.get_finished_spans()
    assert {s.name for s in spans} == {"turn", "child"}
    assert next(s for s in spans if s.name == "turn").attributes["agentteams.outcome"] == "cancelled"


def test_returned_tool_errors_are_detected():
    assert telemetry.tool_error({'state': 'error', 'content': [{'type': 'text', 'text': 'File not found: /tmp/missing'}]}) == 'File not found: /tmp/missing'
    assert telemetry.tool_error('{"error":"file missing"}')
    assert telemetry.tool_error({"exit_code": 2, "stdout": ""})
    assert not telemetry.tool_error({"exit_code": 0, "stdout": "error count: 0"})


def test_denied_and_wrapped_tool_failures_are_detected():
    assert telemetry.tool_error({"state": "denied", "content": [{"type": "text", "text": "Approval timed out after 300s"}]}) == "Approval timed out after 300s"
    assert telemetry.tool_error({"ok": False})
    assert telemetry.tool_error({"content": [{"type": "text", "text": '{"ok": false, "tool": "taskflow", "error": "invalid artifact path"}'}]}) == "invalid artifact path"
    assert not telemetry.tool_error({"content": [{"type": "text", "text": "No error found"}]})
    assert not telemetry.tool_error({"content": [{"type": "text", "text": '{"ok": true}'}]})
    assert not telemetry.tool_error({"state": "success", "content": [{"type": "text", "text": '{"ok": false, "error": "example data"}'}]})


def test_runtime_handles_in_request_are_not_serialized_as_json():
    class Request:
        def model_dump(self, mode):
            assert mode == "python"
            return {"input": "hello", "channel_instance": object()}
    assert telemetry.capture(Request())["channel_instance"] == "<object>"


def test_matrix_carrier_links_workers_without_reusing_session(monkeypatch):
    from at_trace_transport import carrier, incoming, remember_reply, reply_context
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "sender")
    provider = TracerProvider()
    span = provider.get_tracer("test").start_span("turn")
    fields = {"agentteams.session.id": "sender-session", "agentteams.task.id": "sender-task",
              "agentteams.team.id": "team"}
    token = telemetry._correlation.set(fields)
    metadata = {"otel_delivery": {}}
    shallow_copy = dict(metadata)
    try:
        remember_reply(span, fields, metadata)
    finally:
        telemetry._correlation.reset(token)
    span.end()
    with reply_context(shallow_copy):
        received = incoming({"com.agentteams.trace": carrier()}, room_id="room", event_id="event")
        assert trace.get_current_span().get_span_context().trace_id == span.get_span_context().trace_id
    with provider.get_tracer("test").start_as_current_span("unrelated transport") as ambient:
        with reply_context(metadata):
            assert trace.get_current_span().get_span_context().trace_id == span.get_span_context().trace_id
        assert trace.get_current_span().get_span_context().trace_id == ambient.get_span_context().trace_id
    assert received["agentteams.upstream.trace_id"] == f"{span.get_span_context().trace_id:032x}"
    assert received["agentteams.upstream.task_id"] == "sender-task"
    assert "agentteams.session.id" not in received
    assert "agentteams.task.id" not in received
    assert telemetry._correlation.get() == {}


def test_delayed_receipt_preserves_origin_trace_across_failure_and_restart(monkeypatch, tmp_path):
    from at_trace_transport import remember_reply
    sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'shared/lib'))
    from agentteams_receipts import Receipts
    monkeypatch.setenv('AGENTTEAMS_OTEL_ENABLED', 'true')
    provider = TracerProvider()
    turn = provider.get_tracer('fixture').start_span('actual model turn')
    metadata = {'otel_delivery': {}}
    remember_reply(turn, {'agentteams.turn.id': 'actual-turn'}, metadata)
    turn.end()
    outbox = Receipts(tmp_path)
    outbox.enqueue('!room:test', '$input', 'completed', trace_context=metadata['otel_delivery'])
    seen = []
    def failed(*args):
        seen.append((args, trace.get_current_span().get_span_context().trace_id))
        raise OSError('own synthetic transport failure')
    with provider.get_tracer('fixture').start_as_current_span('unrelated configuration request') as ambient:
        outbox.flush(failed)
        Receipts(tmp_path).flush(lambda *args: seen.append((args, trace.get_current_span().get_span_context().trace_id)))
        assert trace.get_current_span().get_span_context().trace_id == ambient.get_span_context().trace_id
    assert len(seen) == 2 and seen[0] == seen[1]
    assert seen[0][1] == turn.get_span_context().trace_id


def test_receipt_without_origin_does_not_inherit_background_request(monkeypatch, tmp_path):
    sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'shared/lib'))
    from agentteams_receipts import Receipts
    monkeypatch.setenv('AGENTTEAMS_OTEL_ENABLED', 'true')
    outbox = Receipts(tmp_path)
    outbox.enqueue('!room:test', '$input', 'read')
    provider = TracerProvider()
    seen = []
    with provider.get_tracer('fixture').start_as_current_span('unrelated configuration request') as ambient:
        outbox.flush(lambda *args: seen.append(trace.get_current_span().get_span_context().is_valid))
        assert trace.get_current_span().get_span_context().trace_id == ambient.get_span_context().trace_id
    assert seen == [False]


def test_export_normalizes_returned_tool_error_and_redacts(monkeypatch):
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(telemetry.SanitizingExporter(exporter)))
    with provider.get_tracer("test").start_as_current_span("tool read", attributes={
        "gen_ai.operation.name": "execute_tool", "gen_ai.tool.call.result": '{"error":"missing file"}',
        "http.request.header.authorization": "credential",
        "langfuse.trace.tags": ["agentteams", "worker-turn"],
    }):
        pass
    recorded = exporter.get_finished_spans()[0]
    assert recorded.status.status_code.name == "ERROR"
    assert recorded.attributes["http.request.header.authorization"] == "[REDACTED]"
    assert list(recorded.attributes["langfuse.trace.tags"]) == ["agentteams", "worker-turn"]
    monkeypatch.setenv("AGENTTEAMS_OTEL_CAPTURE_CONTENT", "false")
    with provider.get_tracer("test").start_as_current_span("chat", attributes={"gen_ai.input.messages": "private"}):
        pass
    assert "gen_ai.input.messages" not in exporter.get_finished_spans()[-1].attributes


def test_native_model_metadata_does_not_turn_diagnostics_into_extra_generations():
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(telemetry.SanitizingExporter(exporter)))
    tracer = provider.get_tracer("native-boundaries")
    with tracer.start_as_current_span("native.turn", attributes={"langfuse.observation.type": "agent"}) as root:
        cases = [
            ("claude-code.model.response", {"gen_ai.response.model": "native-model"}, "span"),
            ("get_model_info", {"gen_ai.request.model": "native-model"}, "span"),
            ("native.request", {"gen_ai.operation.name": "chat", "gen_ai.request.model": "native-model"}, "generation"),
            ("native.tool", {"langfuse.observation.type": "tool"}, "tool"),
        ]
        for name, attrs, expected in cases:
            with tracer.start_as_current_span(name, attributes=attrs):
                pass
            recorded = exporter.get_finished_spans()[-1]
            assert recorded.attributes["langfuse.observation.type"] == expected
            assert recorded.parent.span_id == root.get_span_context().span_id
            assert recorded.context.trace_id == root.get_span_context().trace_id
            for key, value in attrs.items():
                assert recorded.attributes[key] == value
    assert sum(span.attributes["langfuse.observation.type"] == "generation"
               for span in exporter.get_finished_spans()) == 1


def test_agentloop_semantics_preserve_langfuse_io_and_content_controls(monkeypatch):
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(telemetry.SanitizingExporter(exporter)))
    tracer = provider.get_tracer("test")
    monkeypatch.setenv("AGENTLOOP_LICENSE_KEY", "private-license-key")
    attrs = {"agentteams.session.id": "worker:session", "agentteams.turn.id": "turn",
             "agentteams.worker.name": "worker", "langfuse.observation.type": "agent"}
    with tracer.start_as_current_span("worker.turn", attributes=attrs) as span:
        telemetry.set_io(span, input={"messages": [{"role": "user", "content": "hello private-license-key"}]}, output="done")
    root = exporter.get_finished_spans()[-1].attributes
    assert root["gen_ai.span.kind"] == "ENTRY"
    assert root["gen_ai.operation.name"] == "enter"
    assert root["gen_ai.session.id"] == "worker:session" and root["gen_ai.turn.id"] == "turn"
    assert json.loads(root["gen_ai.input.messages"])[0]["parts"][0]["content"] == "hello [REDACTED]"
    assert "langfuse.observation.input" in root
    assert telemetry.genai_messages([{"role": "user", "content": [{"type": "text", "text": "native text"}]}], "user")[0]["parts"] == [{"type": "text", "content": "native text"}]
    assert telemetry.genai_attributes({"gen_ai.system": "openai"}, "chat")["gen_ai.provider.name"] == "openai"
    with tracer.start_as_current_span("tool read", attributes={"gen_ai.operation.name": "execute_tool"}) as span:
        telemetry.set_io(span, input={"path": "demo"}, output={"error": "missing file"})
    tool = exporter.get_finished_spans()[-1]
    assert tool.attributes["gen_ai.span.kind"] == "TOOL"
    assert json.loads(tool.attributes["gen_ai.tool.call.arguments"]) == {"path": "demo"}
    assert tool.status.status_code.name == "ERROR"
    monkeypatch.setenv("AGENTTEAMS_OTEL_CAPTURE_CONTENT", "false")
    with tracer.start_as_current_span("worker.turn", attributes={**attrs, "langfuse.observation.input": "private", "gen_ai.input.messages": "private"}):
        pass
    assert not any(key.endswith((".input", ".messages")) for key in exporter.get_finished_spans()[-1].attributes)


def test_turns_do_not_inherit_long_lived_matrix_consumer_trace(monkeypatch):
    from at_runtime_adapters import start_turn
    provider = TracerProvider()
    tracer = provider.get_tracer("test")
    monkeypatch.setattr(trace, "get_tracer", lambda *args, **kwargs: tracer)
    with tracer.start_as_current_span("matrix.sync") as transport:
        first = start_turn({"agentteams.turn.id": "one"}, "first")
        second = start_turn({"agentteams.turn.id": "two"}, "second")
        assert first.parent is None and second.parent is None
        assert len({s.get_span_context().trace_id for s in (transport, first, second)}) == 3
        first.end(); second.end()


def test_matrix_edit_carrier_survives_normalizing_new_content(monkeypatch):
    from types import SimpleNamespace
    from at_trace_transport import matrix_client
    provider = TracerProvider()
    tracer = provider.get_tracer("test")
    monkeypatch.setattr(trace, "get_tracer", lambda *args, **kwargs: tracer)
    sent = []

    class Client:
        async def room_send(self, room_id, event_type, content):
            sent.append(content)
            return SimpleNamespace(event_id="event")

    module = SimpleNamespace(Client=Client)
    matrix_client(module, "Client.room_send", 2)
    original = {"body": "* update", "m.new_content": {"body": "update"}}
    async def send():
        with tracer.start_as_current_span("turn"):
            await Client().room_send("room", "m.room.message", original)
    asyncio.run(send())
    assert sent[0]["com.agentteams.trace"]["traceparent"]
    assert sent[0]["m.new_content"]["com.agentteams.trace"] == sent[0]["com.agentteams.trace"]
    assert "com.agentteams.trace" not in original


def test_child_propagation_preserves_an_explicit_empty_environment(monkeypatch):
    from types import SimpleNamespace
    from at_trace_transport import subprocesses
    monkeypatch.setenv("PRIVATE_CONTEXT", "must-not-inherit")
    captured = []

    class Popen:
        def __init__(self, command, env=None):
            captured.append(env)

    subprocesses(SimpleNamespace(Popen=Popen))
    with TracerProvider().get_tracer("test").start_as_current_span("tool"):
        Popen(["command"], env={})
    assert "PRIVATE_CONTEXT" not in captured[0]
    assert "AT_OTEL_TRACEPARENT" in captured[0]
    assert "AT_OTEL_TRACEPARENT" not in __import__("os").environ


def test_stream_lifecycle_failure_keeps_exception_stack():
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(telemetry.SanitizingExporter(exporter)))
    span = provider.get_tracer("test").start_span("worker.turn")
    async def source():
        raise ValueError("isolated lifecycle failure")
        yield
    async def run():
        try:
            async for _ in telemetry.trace_stream(source(), span, {}):
                pass
        except ValueError:
            pass
    asyncio.run(run())
    recorded = exporter.get_finished_spans()[0]
    assert recorded.status.status_code.name == "ERROR"
    assert "isolated lifecycle failure" in recorded.events[0].attributes["exception.stacktrace"]
    assert "exception.stacktrace" in recorded.attributes["langfuse.observation.metadata.events"]


def test_subagent_does_not_overwrite_gateway_reply_context():
    from at_trace_transport import _delivery, remember_reply, reply_context
    tracer = TracerProvider().get_tracer("test")
    parent = tracer.start_span("gateway turn")
    token = _delivery.set({})
    try:
        remember_reply(parent, {"agentteams.turn.id": "parent"})
        with tracer.start_as_current_span("child turn") as child:
            fields = {"agentteams.turn.id": "child", "agentteams.parent.turn.id": "parent"}
            remember_reply(child, fields)
            correlation = telemetry._correlation.set(fields)
            try:
                with reply_context():
                    assert trace.get_current_span() is child
            finally:
                telemetry._correlation.reset(correlation)
        with reply_context():
            assert trace.get_current_span().get_span_context().trace_id == parent.get_span_context().trace_id
    finally:
        _delivery.reset(token)
        parent.end()


def test_forwarded_baggage_is_accepted_only_for_this_worker(monkeypatch):
    from opentelemetry import baggage, context
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "local-worker")
    provider = TracerProvider()
    provider.add_span_processor(telemetry.IdentityProcessor())
    for worker in ("local-worker", "another-worker"):
        ctx = baggage.set_baggage("agentteams.worker.name", worker, context=context.Context())
        ctx = baggage.set_baggage("agentteams.task.id", "forwarded-task", context=ctx)
        span = provider.get_tracer("test").start_span("server", context=ctx)
        assert span.attributes["agentteams.worker.name"] == "local-worker"
        assert (span.attributes.get("agentteams.task.id") == "forwarded-task") == (worker == "local-worker")
        span.end()


def test_http_propagates_business_baggage_only_to_local_api(monkeypatch):
    from types import SimpleNamespace
    from at_runtime_adapters import httpx
    tracer = TracerProvider().get_tracer("test")
    monkeypatch.setattr(trace, "get_tracer", lambda *args, **kwargs: tracer)

    class Client:
        def send(self, request):
            return SimpleNamespace(status_code=200, headers={})
    class AsyncClient:
        async def send(self, request):
            return SimpleNamespace(status_code=200, headers={})
    httpx(SimpleNamespace(Client=Client, AsyncClient=AsyncClient))
    correlation = telemetry._correlation.set({"agentteams.turn.id": "turn"})
    try:
        remote = trace.NonRecordingSpan(trace.SpanContext(1, 2, is_remote=True, trace_flags=trace.TraceFlags(1)))
        with trace.use_span(remote):
            for host in ("localhost", "model.example"):
                request = SimpleNamespace(method="POST", url=SimpleNamespace(host=host, path="/api"), headers={})
                Client().send(request)
                assert "traceparent" in request.headers
                assert ("baggage" in request.headers) == (host == "localhost")
    finally:
        telemetry._correlation.reset(correlation)






@pytest.mark.parametrize('instrument_openai', [False, True])
def test_native_telemetry_contract_controls_sdk_hooks(monkeypatch, instrument_openai):
    from types import SimpleNamespace
    import at_runtime_adapters as adapters
    hooks, calls = [], []
    native = SimpleNamespace(PACKAGES=('native-sdk',), INSTRUMENT_OPENAI=instrument_openai,
                             install=lambda: calls.append('native'))
    monkeypatch.setitem(sys.modules, 'at_native_telemetry', native)
    monkeypatch.setitem(sys.modules, 'at_trace_transport', SimpleNamespace(install=lambda: calls.append('transport')))
    monkeypatch.setattr(adapters, '_runtime_packages', ())
    monkeypatch.setattr(adapters, 'register_hook', lambda callback, name: hooks.append(name))
    adapters.install()
    assert adapters._runtime_packages == ('native-sdk',)
    assert calls == ['native', 'transport']
    assert hooks == (['openai', 'httpx'] if instrument_openai else ['httpx'])


def test_broken_native_telemetry_dependency_is_not_silently_skipped(monkeypatch):
    import at_runtime_adapters as adapters
    def missing_dependency(name):
        raise ModuleNotFoundError('native SDK dependency missing', name='native_sdk')
    monkeypatch.setattr(adapters.importlib, 'import_module', missing_dependency)
    with pytest.raises(ModuleNotFoundError, match='native SDK dependency'):
        adapters.install()
