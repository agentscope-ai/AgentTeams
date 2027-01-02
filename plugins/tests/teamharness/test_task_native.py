"""Native bindings share one public protocol; no SDK or live state required."""
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import sys

import pytest

COMMON = Path(__file__).resolve().parents[3] / 'plugins/teamharness/mcp/common'


@pytest.fixture
def bridge(monkeypatch):
    monkeypatch.syspath_prepend(str(COMMON))
    spec = importlib.util.spec_from_file_location('native_bridge_fixture', COMMON / 'task_native.py')
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_create_uses_controller_presentation_with_legacy_fallback(bridge):
    result = {"task": {"id": "main", "title": "Report", "roomId": "!room:test"}}
    assert bridge.terminal_display("create", {}, result) == "已受理「Report」，接下来在任务房间规划和执行。"
    result["displayText"] = "Open [Report](#new-route)"
    assert bridge.terminal_display("create", {}, result) == result["displayText"]


def test_persist_requires_current_admin_and_room(bridge, monkeypatch):
    monkeypatch.setattr(bridge.task_roster, "_leader_resource_name", lambda name: name)
    get = {"tasks/room-context?roomId=%21room%3Atest": {"taskId": "main", "teamId": "team"},
           "teams/team": {"admin": {"matrixUserID": "@admin:test"}}}.__getitem__
    source = {"userId": "@admin:test", "roomId": "!room:test", "eventId": "$event"}
    context = {"sourceRoom": "!room:test", "sources": [source]}
    bridge._require_persist_admin(context, "main", get)
    for inputs, task in [([], "main"), ([source], "other"), ([dict(source, userId="@worker:test")], "main"),
                         ([source, dict(source, roomId="!other:test")], "main")]:
        with pytest.raises(ValueError):
            bridge._require_persist_admin(dict(context, sources=inputs), task, get)


def test_source_references_reuse_the_public_canonical_identity(bridge):
    meta = {'room_id': '!source:test', 'event_id': '$request', 'sender_id': '@human:test'}
    assert bridge.invoke({'operation': 'sources', 'meta': meta}) == bridge.receipts.creation_sources(meta)
    with pytest.raises(ValueError):
        bridge.invoke({'operation': 'sources', 'meta': {'event_id': '$unbound'}})


def test_model_result_retains_terminal_facts_without_repeating_canonical_snapshot(bridge):
    outcome = {'phaseComplete': True, 'receiptId': 'saved', 'fact': 'Submission queued',
               'extraReceipts': [{'receiptId': 'sent', 'fact': 'Actual send confirmed'}],
               'result': {'task': {'id': 'own', 'status': 'completed', 'spec': 'Large repeated request'},
                          'acceptedResults': [{'report': 'Large repeated report'}]}}
    projected = bridge.invoke({'operation': 'model_result', 'outcome': outcome})
    assert projected == {'phaseComplete': True, 'receiptId': 'saved', 'fact': 'Submission queued',
                         'extraReceipts': outcome['extraReceipts'],
                         'task': {'id': 'own', 'status': 'completed'}}
    assert outcome['result']['task']['spec'] == 'Large repeated request'
    for result in ({'ok': False, 'effect': 'none', 'message': 'Fix the input'},
                   {'task': {'id': 'own'}, 'files': [{'content': 'Requested file content'}]}):
        assert bridge.invoke({'operation': 'model_result', 'outcome': {'result': result}}) == result


def test_model_begin_result_keeps_prepared_paths_without_control_or_file_snapshots(bridge):
    result = {'task': {'id': 'own', 'spec': 'Current assignment'}, 'generation': 6,
              'checkpoint': {'operation': {'id': 'tools:internal', 'state': 'verified'},
                             'result': 'Repeated old result'},
              'outputDirectory': '/worker/task/output',
              'inputs': [{'directory': '/worker/task/inputs', 'files': [
                  {'artifactId': 'accepted', 'localPath': '/worker/task/inputs/report.md',
                   'preview': {'text': 'Repeated upstream report'}}]}]}
    projected = bridge.invoke({'operation': 'model_result', 'outcome': {'result': result}})
    assert 'checkpoint' not in projected and 'generation' not in projected
    assert projected['task'] == result['task']
    assert projected['outputDirectory'] == result['outputDirectory']
    assert projected['inputs'][0]['files'] == [
        {'artifactId': 'accepted', 'localPath': '/worker/task/inputs/report.md'}]
    assert result['checkpoint']['result'] == 'Repeated old result'
    assert result['inputs'][0]['files'][0]['preview']['text'] == 'Repeated upstream report'


def test_json_roster_uses_trusted_native_team_scope_once(bridge, monkeypatch):
    monkeypatch.delenv("TEAMHARNESS_RUNTIME_CONFIG", raising=False)
    calls = []
    def get(route):
        calls.append(route)
        return {'name': 'alpha', 'members': [{'name': 'dev', 'role': 'worker', 'matrixUserID': '@dev:test'}]}
    result = bridge.invoke({'operation': 'roster', 'role': 'leader', 'team': 'alpha'}, get_json=get)
    assert calls == ['teams/alpha']
    assert result['members'][0]['name'] == 'dev'


@pytest.mark.parametrize("display_name", ["it-teams", "IT运营测试"])
def test_json_roster_uses_projected_resource_name_not_display_name(bridge, monkeypatch, tmp_path, display_name):
    runtime = tmp_path / "runtime.yaml"
    runtime.write_text(
        f"team:\n  name: {display_name}\n  storageId: {display_name}\n  resourceName: it-teasm\n",
        encoding="utf-8",
    )
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(runtime))
    calls = []

    def get(route):
        calls.append(route)
        return {"name": "it-teasm", "teamName": display_name, "members": []}

    # DeepSeek, Hermes, OpenClaw and Claude Code use the bridge, and QwenPaw
    # loads its task_roster helper directly from the same packaged assets.
    assert bridge.invoke({"operation": "roster", "role": "team_leader", "team": display_name}, get_json=get)["team"] == "it-teasm"
    spec = importlib.util.spec_from_file_location("direct_runtime_roster", COMMON / "task_roster.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    assert module.roster("leader", get, display_name)["team"] == "it-teasm"
    assert calls == ["teams/it-teasm"] * 2


def test_roster_does_not_fall_back_from_bad_projected_resource_or_override_manager(bridge, monkeypatch, tmp_path):
    runtime = tmp_path / "runtime.yaml"
    runtime.write_text('{"team": {"name": "alpha", "resourceName": "../outside"}}')
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(runtime))
    calls = []
    with pytest.raises(ValueError, match="registered Leader Team scope required"):
        bridge.invoke({"operation": "roster", "role": "leader", "team": "alpha"}, get_json=calls.append)
    with pytest.raises(ValueError, match="Manager roster does not accept a Team override"):
        bridge.invoke({"operation": "roster", "role": "manager", "team": "alpha"}, get_json=calls.append)
    assert not calls


def test_only_pre_call_validation_is_proven_to_have_no_effect(bridge):
    payload = {'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 'foreign', 'summary': 'done'},
               'context': {'role': 'worker', 'execution': 'own'}}
    calls = []
    with pytest.raises(bridge.NativeTaskValidationError) as error:
        bridge.invoke(payload, call=lambda args: calls.append(args))
    assert error.value.effect == 'none' and calls == []
    payload['arguments']['taskId'] = 'own'
    def unknown(_):
        raise ValueError('invalid response after a possible write')
    with pytest.raises(ValueError) as error:
        bridge.invoke(payload, call=unknown)
    assert getattr(error.value, 'effect', 'unknown') == 'unknown'


def test_phase_admission_reuses_the_public_lifecycle_without_model(bridge):
    calls = []
    async def notify(*args):
        calls.append(args)
        return {'active': True, 'pending_task_ids': ['main']}
    payload = {'operation': 'admit_event', 'eventId': 'a' * 32, 'nativeEventId': 'matrix:$native'}
    assert bridge.invoke(payload, notify=notify)['pending_task_ids'] == ['main']
    assert calls == [('a' * 32, 'matrix:$native', 'begin')]
    for change in [{'eventId': '../foreign'}, {'nativeEventId': ''}, {'action': 'complete'}]:
        with pytest.raises(ValueError):
            bridge.invoke({**payload, **change}, notify=notify)
    assert len(calls) == 1


def test_report_only_completion_ignores_competing_output_names(bridge, monkeypatch):
    import task_canonical
    monkeypatch.setattr(task_canonical, 'admit', lambda _: {'ok': True})
    context = {'role': 'leader', 'completion': 'main', 'context': {'acceptedResults': [
        {'candidate': {'artifacts': [{'name': 'app.py', 'artifactId': 'old', 'version': 'v1'}]}},
        {'candidate': {'artifacts': [{'name': 'app.py', 'artifactId': 'final', 'version': 'v2'}]}}]}}
    arguments = {'action': 'complete', 'taskId': 'main', 'report': 'Final project'}
    calls = []
    def call(args):
        calls.append(args)
        return {'ok': False, 'effect': 'none'}
    with pytest.raises(bridge.NativeTaskValidationError, match='No files selected'):
        bridge.invoke({'operation': 'task', 'arguments': arguments, 'context': context}, call=call)
    assert calls == []
    bridge.invoke({'operation': 'task', 'arguments': {**arguments, 'artifacts': ['final']}, 'context': context}, call=call)
    assert calls[-1] == {**arguments, 'artifacts': ['final']}
    bridge.invoke({'operation': 'task', 'arguments': {**arguments, 'artifacts': []}, 'context': context}, call=call)
    assert calls[-1] == {**arguments, 'artifacts': []}


@pytest.mark.parametrize("role", ["manager", "leader"])
def test_creation_coverage_tracks_exact_sources_without_forcing_a_task_for_questions(bridge, role):
    sources = [
        {"inputId": "input-a", "eventId": "$first", "roomId": "!room:test", "userId": "@human:test"},
        {"inputId": "input-b", "eventId": "$second", "roomId": "!room:test", "userId": "@human:test"},
    ]
    context = {"role": role, "sources": sources}

    def call(arguments):
        return {"sourceEventId": arguments["_nativeSource"]["eventId"],
                "task": {"id": "main", "kind": "main", "status": "planned"},
                "notification": {"status": "queued", "recipient": "lead", "eventId": "notice"}}

    args = {"action": "create", "leader": "lead", "title": "Same business request", "inputId": "input-b"}
    second = bridge.invoke({"operation": "task", "arguments": args, "context": context}, call=call)
    assert 'supplied input IDs: ["input-a"]' in second["fact"]
    assert "Answer questions or handle withdrawals" in second["fact"]
    assert second["contextUpdate"] == {"registeredInputs": ["$second"]}
    assert second["phaseComplete"] is False

    first = bridge.invoke({"operation": "task", "arguments": {**args, "inputId": "input-a"},
                           "context": {**context, **second["contextUpdate"]}}, call=call)
    assert "[Task input coverage]" not in first["fact"]
    assert first["contextUpdate"] == {"registeredInputs": ["$first", "$second"]}
    assert first["phaseComplete"] is (role == "leader")

    amendment = bridge.invoke({"operation": "task",
                               "arguments": {**args, "inputId": "input-a", "relatedInputIds": ["input-b"]},
                               "context": context}, call=call)
    assert "[Task input coverage]" not in amendment["fact"]
    assert amendment["contextUpdate"] == first["contextUpdate"]
    assert amendment["phaseComplete"] is (role == "leader")


def test_handoff_uses_only_admitted_ids_without_another_task_call(bridge):
    def unexpected(_):
        pytest.fail('handoff must not call the Task CLI')
    response = bridge.invoke({'operation': 'prepare_event', 'event':
                             {'kind': 'handoff', 'pending_task_ids': ['main-a', 'main-b']}}, call=unexpected)
    assert response['planning'] == ['main-a', 'main-b']
    for pending in [None, [], ['../other'], ['main-a', 'main-a']]:
        with pytest.raises(ValueError):
            bridge.invoke({'operation': 'prepare_event', 'event':
                           {'kind': 'handoff', 'pending_task_ids': pending}}, call=unexpected)


def test_assignment_prepares_once_and_serializes_authoritative_io(bridge):
    calls = []
    def call(arguments):
        calls.append(arguments)
        return {'task': {'id': 't1', 'mainTaskId': 'main', 'projectId': '',
                         'status': 'in_progress', 'assignmentId': 'dispatch', 'assignedTo': 'dev'},
                'taskDirectory': '/fixture/tasks/t1', 'outputDirectory': '/fixture/tasks/t1/workspace',
                'scratchDirectory': '/fixture/tasks/t1/workspace/.scratch'}
    result = bridge.invoke({'operation': 'prepare_event', 'event':
                            {'kind': 'task_assigned', 'task_id': 't1', 'main_task_id': 'main',
                             'project_id': '', 'delivery_id': 'dispatch'}}, call=call)
    assert calls == [{'action': 'begin', 'taskId': 't1'}]
    assert result['execution'] == 't1'
    assert json.loads(json.dumps(result))['ack'][1] == '/fixture/tasks/t1'


def test_preparation_transport_failure_retains_retryability_without_execution_scope(bridge):
    failed = {'ok': False, 'retryable': True, 'error': 'task_operation_failed', 'message': 'HTTP 503'}
    result = bridge.invoke({'operation': 'prepare_event', 'event':
                            {'kind': 'task_assigned', 'task_id': 't1'}}, call=lambda _: failed)
    assert result == {'ok': False, 'retryable': True, 'result': failed}
    assert 'execution' not in result
    assert 'fact' not in result


@pytest.mark.parametrize('arguments,context', [
    ({'action': 'submit', 'taskId': 'other', 'summary': 'done'}, {'role': 'worker', 'execution': 't1'}),
    ({'action': 'accept', 'taskId': 't1', 'submissionId': 'stale', 'note': 'ok'},
     {'role': 'leader', 'review': ['t1', 'current']}),
    ({'action': 'plan', 'taskId': 'other', 'nodes': []}, {'role': 'leader', 'planning': ['main']}),
    ({'action': 'complete', 'taskId': 'other', 'report': 'done'}, {'role': 'leader', 'completion': 'main'}),
    ({'action': 'cancel', 'taskId': 'main', 'reason': 'stop'}, {'role': 'worker'}),
    ({'action': 'create', 'leader': 'lead', 'title': 'work', '_nativeSource': {}}, {'role': 'manager'}),
    ({'action': 'plan', 'taskId': 'main', 'nodes': [], '_nativeRunId': 'foreign'}, {'role': 'leader', 'planning': ['main']}),
])
def test_wrong_scope_or_model_private_fields_never_reach_cli(bridge, arguments, context):
    with pytest.raises(ValueError):
        bridge.invoke({'operation': 'task', 'arguments': arguments, 'context': context},
                      call=lambda _: pytest.fail('unbound operation executed'))


@pytest.mark.parametrize('action', ['accept', 'reject'])
def test_review_uses_prepared_submission_when_model_omits_it(bridge, action):
    arguments = {'action': action, 'taskId': 't1', 'note': 'Verified the file.'}
    calls = []

    def call(bound):
        calls.append(bound)
        return {'ok': False, 'effect': 'none'}

    bridge.invoke({'operation': 'task', 'arguments': arguments,
                   'context': {'role': 'leader', 'review': ['t1', 'current']}}, call=call)
    assert calls == [{**arguments, 'submissionId': 'current'}]
    assert 'submissionId' not in arguments


@pytest.mark.parametrize("role", ["manager", "leader"])
def test_create_keeps_source_binding_and_finishes_only_leader_intake(bridge, role):
    original = {'inputId': 'ref', 'eventId': '$source', 'roomId': '!room:test', 'userId': '@human:test'}
    calls = []
    def call(arguments):
        calls.append(arguments)
        return {'sourceEventId': '$source', 'task': {'id': 'main', 'kind': 'main', 'status': 'planned'},
                'notification': {'status': 'queued', 'recipient': 'lead', 'eventId': 'notice'}}
    args = {'action': 'create', 'leader': 'lead', 'title': 'work'}
    result = bridge.invoke({'operation': 'task', 'arguments': args,
                            'context': {'role': role, 'sources': [original]}}, call=call)
    assert calls[0]['_nativeSource'] == {'eventId': '$source', 'roomId': '!room:test', 'userId': '@human:test'}
    assert '_nativeSource' not in args
    assert result['fact'].startswith('[Task system receipt]')
    assert result['phaseComplete'] is (role == 'leader')


@pytest.mark.parametrize("role", ["manager", "leader"])
def test_late_inputs_remain_user_inputs_and_require_native_checkpoint(bridge, role):
    source = {'inputId': 'ref', 'eventId': '$source', 'roomId': '!room:test', 'userId': '@human:test'}
    update = {'ok': True, 'outcome': 'input_changed', 'noTaskRegistered': True,
              'sourceEventId': '$source', 'inputs': [{'eventId': '$new', 'roomId': '!room:test',
                                                    'userId': '@human:test', 'body': 'Unique amendment fixture 83f2'}]}
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'create', 'leader': 'lead', 'title': 'work'},
                            'context': {'role': role, 'sources': [source]}}, call=lambda _: update)
    assert result['phaseComplete'] is False
    assert result['refreshedInputs'][0]['body'] == 'Unique amendment fixture 83f2'
    assert 'Unique amendment fixture 83f2' not in result['fact']
    assert result['requiresInputCheckpoint'] is True
    assert result['phaseComplete'] is False
    with pytest.raises(ValueError, match='checkpoint'):
        bridge.invoke({'operation': 'task', 'arguments': {'action': 'create', 'leader': 'lead', 'title': 'work'},
                       'context': {'role': 'manager', 'sources': [source], 'inputRefreshPending': True}},
                      call=lambda _: pytest.fail('create before native checkpoint'))


def test_unverified_result_does_not_generate_a_completion_fact(bridge):
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 't1', 'summary': 'done'},
                            'context': {'role': 'worker', 'execution': 't1'}},
                           call=lambda _: {'ok': False, 'retryable': True, 'message': 'unavailable'})
    assert result['phaseComplete'] is False
    assert 'fact' not in result


def test_verified_submission_adds_the_shared_receipt_fact(bridge):
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 't1', 'summary': 'done'},
                            'context': {'role': 'worker', 'execution': 't1'}},
                           call=lambda _: {'task': {'id': 't1', 'status': 'submitted', 'submissionId': 's1'},
                                           'notification': {'status': 'queued', 'recipient': 'lead', 'eventId': 'notice'}})
    assert result['phaseComplete'] is True
    assert 'Delivery and acceptance are not yet confirmed' in result['fact']


def test_verified_submission_keeps_file_listing_out_of_business_message(bridge):
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 't1', 'summary': 'uncommitted wording'},
                            'context': {'role': 'worker', 'execution': 't1'}},
                           call=lambda _: {'task': {'id': 't1', 'status': 'submitted', 'submissionId': 's1',
                             'candidate': {'id': 's1', 'summary': '页面搜索功能已实现，独立检查通过。',
                               'artifacts': [{'artifactId': 'html', 'name': 'index.html'}], 'report': 'Large repeated report'}},
                             'notification': {'status': 'queued', 'recipient': 'lead', 'eventId': 'notice'}})
    assert result['phaseComplete'] is True
    assert result['displayText'] == '页面搜索功能已实现，独立检查通过。'
    assert 'index.html' not in result['displayText']
    assert 'uncommitted wording' not in result['displayText']
    assert 'Large repeated report' not in result['displayText']
    assert 'Task system receipt' not in result['displayText']


def test_direct_handoff_ends_worker_phase_without_notifying_leader(bridge):
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 't1', 'summary': 'done'},
                            'context': {'role': 'worker', 'execution': 't1'}},
        call=lambda _: {'task': {'id': 't1', 'status': 'completed', 'submissionId': 's1',
                                 'handoff': {'submissionId': 's1', 'actorName': 'dev', 'actorRole': 'worker'}},
                         'mainProjection': 'applied', 'dispatchStatus': 'ready',
                         'assignments': [{'taskId': 'review', 'status': 'queued', 'recipient': 'reviewer', 'eventId': 'notice'}]})
    assert result['phaseComplete'] is True
    assert 'immutable delivery' in result['fact']
    assert 'Do not notify the Leader' in result['fact']


def test_incomplete_handoff_proof_cannot_end_native_execution(bridge):
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 't1', 'summary': 'done'},
                            'context': {'role': 'worker', 'execution': 't1'}},
        call=lambda _: {'task': {'id': 't1', 'status': 'completed', 'submissionId': 's1',
                                 'handoff': {'submissionId': 'other', 'actorName': 'dev', 'actorRole': 'worker'}},
                         'mainProjection': 'applied', 'dispatchStatus': 'ready', 'assignments': []})
    assert result['phaseComplete'] is False


@pytest.mark.parametrize("overview", [None, "  "])
def test_room_plan_requires_visible_overview_before_dispatch(bridge, overview):
    payload = {"operation": "task", "context": {"role": "leader", "planning": ["main"], "runId": "native-run"},
               "arguments": {"action": "plan", "taskId": "main", "nodes": []}}
    if overview is not None:
        payload["arguments"]["overview"] = overview
    with pytest.raises(ValueError, match="overview"):
        bridge.invoke(payload, call=lambda _: pytest.fail("dispatched a plan without its overview"))


def test_planning_ends_only_after_every_admitted_request_is_planned(bridge):
    context = {'role': 'leader', 'planning': ['main-a', 'main-b']}
    def call(arguments):
        return {'task': {'id': arguments['taskId'], 'kind': 'main', 'planId': 'plan-one'},
                'progress': 'ready', 'assignments': []}
    first = bridge.invoke({'operation': 'task', 'arguments': {'action': 'plan', 'taskId': 'main-a', 'nodes': []},
                            'context': context}, call=call)
    assert first['phaseComplete'] is False
    context.update(first['contextUpdate'])
    second = bridge.invoke({'operation': 'task', 'arguments': {'action': 'plan', 'taskId': 'main-b', 'nodes': []},
                             'context': context}, call=call)
    assert second['phaseComplete'] is True
    assert 'displayText' not in second


def test_delivery_acknowledgement_is_returned_without_mutating_native_state(bridge):
    middle = {}
    queries = []
    def get(route):
        queries.append(route)
        return {'deliveries': [{'eventId': 'delivery', 'status': 'completed', 'roomId': '!room:test',
                                'taskId': 'main', 'reportMessageId': '$report', 'report': 'Accepted report',
                                'artifacts': []}]}
    result = bridge.invoke({'operation': 'delivery_context', 'middle': middle, 'room': '!room:test'}, get_json=get)
    assert queries == ['task-deliveries?roomId=%21room%3Atest']
    assert result['acknowledgements'] == {'delivery': '!room:test'}
    assert 'Accepted report' in result['facts'][0]
    assert middle == {}
    persisted = bridge.invoke({'operation': 'ack_delivery_context', 'middle': middle,
                              'acknowledgements': result['acknowledgements']})
    assert middle == {}
    assert persisted['teamharness.sent_deliveries']['!room:test']['delivery'] is True
    repeated = bridge.invoke({'operation': 'delivery_context', 'middle': persisted, 'room': '!room:test'}, get_json=get)
    assert repeated['facts'] == [] and repeated['acknowledgements'] == {}


def test_delivery_followup_rehydrates_seen_task_in_the_current_turn(bridge):
    task = 'task-' + 'a' * 32
    room = '!room:test'
    old = {'eventId': 'seen', 'status': 'completed', 'roomId': room, 'taskId': task,
           'reportMessageId': '$old', 'report': 'CSV report with 12 passing tests', 'artifacts': []}
    new = dict(old, eventId='new', taskId='task-' + 'b' * 32, report='Unrelated report',
               reportMessageId='$new', deliveredAt='2026-11-22T02:00:00Z')
    other_room = dict(old, eventId='outside', roomId='!outside:test', report='Unrelated private report')
    result = bridge.invoke({'operation': 'delivery_context', 'room': room,
                            'middle': {'teamharness.sent_deliveries': {room: {'seen': True}}},
                            'inputText': 'What was delivered for ' + task + '?'},
                           get_json=lambda _: {'deliveries': [new, other_room, old]})
    assert 'CSV report with 12 passing tests' in result['facts'][0]
    assert len(result['facts']) == 1
    assert result['acknowledgements'] == {}


@pytest.mark.parametrize('direct,configured,expected_path', [
    ('direct-token', None, None), ('', '/fixture/worker-token', '/fixture/worker-token'),
    ('', None, '/var/run/secrets/agentteams/token'),
])
def test_controller_auth_uses_worker_credentials(bridge, monkeypatch, direct, configured, expected_path):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://controller.fixture')
    monkeypatch.setenv('AGENTTEAMS_AUTH_TOKEN', direct)
    monkeypatch.delenv('AGENTTEAMS_AUTH_TOKEN_FILE', raising=False)
    if configured:
        monkeypatch.setenv('AGENTTEAMS_AUTH_TOKEN_FILE', configured)
    reads, requests = [], []
    def read(path):
        reads.append(str(path))
        return 'file-token\n'
    def open_request(request, **kwargs):
        requests.append(request)
        return io.BytesIO(b'{"deliveries":[]}')
    monkeypatch.setattr(bridge.Path, 'read_text', read)
    monkeypatch.setattr(bridge.urllib.request, 'urlopen', open_request)
    assert bridge.controller_json('task-deliveries?roomId=fixture') == {'deliveries': []}
    assert reads == ([] if expected_path is None else [expected_path])
    assert requests[0].get_header('Authorization') == 'Bearer ' + (direct or 'file-token')
    assert requests[0].full_url == 'http://controller.fixture/api/v1/task-deliveries?roomId=fixture'


def test_cli_is_json_only_and_unknown_operations_fail_closed():
    result = subprocess.run([sys.executable, str(COMMON / 'task_native.py')],
                            input=json.dumps({'operation': 'schema', 'role': 'manager'}),
                            text=True, capture_output=True)
    assert result.returncode == 0, result.stderr
    assert 'create' in json.loads(result.stdout)['inputSchema']['properties']['action']['enum']
    result = subprocess.run([sys.executable, str(COMMON / 'task_native.py')],
                            input=json.dumps({'operation': 'arbitrary_shell'}), text=True, capture_output=True)
    assert result.returncode != 0
    assert json.loads(result.stdout)['ok'] is False
    assert 'Traceback' not in result.stderr


def test_leader_inline_create_continues_to_plan_without_self_handoff(bridge):
    source = {'inputId': 'ref', 'eventId': '$source', 'roomId': '!room:test', 'userId': '@human:test'}
    context = {'role': 'leader', 'sources': [source]}
    created = {'sourceEventId': '$source', 'task': {'id': 'main', 'kind': 'main', 'status': 'planned', 'originEventId': '$source'},
               'notification': {'status': 'inline', 'recipient': 'lead'}}
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'create', 'leader': 'lead', 'title': 'work'},
                            'context': context}, call=lambda _: created)
    assert result['phaseComplete'] is False
    assert result['contextUpdate']['planning'] == ['main']
    context.update(result['contextUpdate'])
    planned = {'task': {'id': 'main', 'kind': 'main', 'status': 'in_progress', 'planId': 'plan'},
               'progress': 'ready', 'assignments': []}
    result = bridge.invoke({'operation': 'task', 'arguments': {'action': 'plan', 'taskId': 'main',
                            'nodes': [{'id': 'a', 'assignedTo': 'dev', 'spec': 'Work', 'dependsOn': []}]},
                            'context': context}, call=lambda _: planned)
    assert result['phaseComplete'] is True


def test_leader_creation_ends_intake_and_moves_planning_to_task_room(bridge):
    source = {'inputId':'ref','eventId':'$source','roomId':'!dm:test','userId':'@human:test'}
    created = {'sourceEventId':'$source','task':{'id':'main','kind':'main','title':'HTML page','status':'planned','roomId':'!task:test'},
               'displayText':'已受理「HTML page」，接下来在任务房间规划和执行。[查看任务](#workbench/tasks/main/collaboration?room=%21task%3Atest)',
               'notification':{'status':'queued','recipient':'lead','eventId':'event'}}
    result=bridge.invoke({'operation':'task','arguments':{'action':'create','leader':'lead','title':'HTML page'},
        'context':{'role':'leader','sources':[source]}},call=lambda _:created)
    assert result['phaseComplete'] is True
    assert 'planning' not in result['contextUpdate']
    assert 'HTML page' in result['displayText'] and '任务房间' in result['displayText']
    assert 'main/collaboration?room=' in result['displayText']
    assert 'Task system receipt' in result['fact']


def test_dispatch_receipts_confirm_actual_sender_event_without_a_model_turn(bridge):
    result={'task':{'id':'source','mainTaskId':'main','submissionId':'s1'},
            'assignments':[{'taskId':'next','status':'queued','eventId':'notice'}]}
    saved={'event_id':'notice','kind':'task_assigned','task_id':'next','actor':'@sender:test',
           'recipient':'@tester:test','room_id':'!task:test','native_id':'matrix:$sent'}
    rows=bridge.dispatched_receipts(result,'@sender:test',lambda _:saved)
    assert len(rows)==1
    assert '"status":"sent"' in rows[0]['fact'] and '"matrixEventId":"$sent"' in rows[0]['fact']
    for current in ["", "matrix:$internal-recovery"]:
        retried = {**saved, "previous_native_ids": ["matrix:$sent"], "native_id": current}
        assert bridge.dispatched_receipts(result, "@sender:test", lambda _: retried) == rows
    for change in [{'actor':'@another:test'},{'native_id':''},{'event_id':'foreign'},{'task_id':'other'}]:
        assert bridge.dispatched_receipts(result,'@sender:test',lambda _:{**saved,**change})==[]
    def unavailable(_):raise OSError('temporarily unavailable')
    assert bridge.dispatched_receipts(result,'@sender:test',unavailable)==[]


def test_model_context_bridge_uses_public_projection_and_rejects_unprepared_values(bridge):
    value={"spec":"Your node", "originalInputs":[{"body":"Original requirement"}],
           "inputs":[{"summary":"Reviewed", "files":[{"localPath":"/tmp/versioned/result.json", "preview":"large file body"}]}],
           "candidate":{"report":"large report body", "reportFile":{"artifactId":"report-id"}}}
    result=bridge.invoke({"operation":"model_context","context":value})
    assert result==bridge.task_context.model_context(value)
    assert "large file body" not in json.dumps(result)
    assert "large report body" not in json.dumps(result)
    assert value["candidate"]["report"]=="large report body"
    with pytest.raises(ValueError,match="prepared Task context"):
        bridge.invoke({"operation":"model_context","context":[]})


def test_dispatch_receipt_waits_for_actual_send_without_starting_another_turn(bridge,monkeypatch):
    result={"task":{"id":"source","mainTaskId":"main","submissionId":"s1"},
            "assignments":[{"taskId":"next","status":"queued","eventId":"notice"}]}
    saved={"event_id":"notice","kind":"task_assigned","task_id":"next","actor":"@sender:test",
           "recipient":"@tester:test","room_id":"!task:test","native_id":""}
    reads=[]
    def fetch(_):
        reads.append(1)
        return dict(saved,native_id="matrix:$sent" if len(reads)>1 else "")
    sleeps=[]
    monkeypatch.setattr(bridge.time,"sleep",sleeps.append)
    rows=bridge.dispatched_receipts(result,"@sender:test",fetch,wait_for_send=True)
    assert len(rows)==1 and len(reads)==2 and len(sleeps)==1
    assert '"status":"sent"' in rows[0]["fact"]


def test_dispatch_wait_expires_without_claiming_delivery(bridge,monkeypatch):
    result={"task":{"id":"source","submissionId":"s1"},"assignments":[{"taskId":"next","status":"queued","eventId":"notice"}]}
    saved={"event_id":"notice","kind":"task_assigned","task_id":"next","actor":"@sender:test","native_id":""}
    ticks=iter([0,1,3]);monkeypatch.setattr(bridge.time,"monotonic",lambda:next(ticks))
    monkeypatch.setattr(bridge.time,"sleep",lambda _:None)
    assert bridge.dispatched_receipts(result,"@sender:test",lambda _:saved,wait_for_send=True)==[]


def test_confirmed_handoff_only_reaches_the_submitting_native_session(bridge, tmp_path, monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_WORKER_HOME', str(tmp_path))
    result = {'task': {'id': 'stage', 'mainTaskId': 'main', 'submissionId': 's1', 'spec': 'private business input'},
              'assignments': [{'taskId': 'next', 'status': 'queued', 'eventId': 'dispatch'}]}
    owner = '@developer:test'
    target = {'runtime': 'hermes', 'session': 'native-session'}
    for _ in range(2):
        bridge.task_handoff_context.remember(result, owner, target)
    files = list((tmp_path / '.agentteams/native-handoffs').glob('*.json'))
    assert len(files) == 1 and 'private business input' not in files[0].read_text()
    receipt = {'event_id': 'dispatch', 'kind': 'task_assigned', 'task_id': 'next', 'actor': owner,
               'recipient': '@tester:test', 'room_id': '!room:test', 'native_id': ''}
    def read(runtime):
        return bridge.invoke({'operation': 'confirmed_handoffs', 'runtime': runtime}, get_json=lambda _: receipt)['items']
    assert read('hermes') == []
    receipt['native_id'] = 'matrix:$actual'
    assert read('openhuman') == []
    items = read('hermes')
    assert len(items) == 1 and items[0]['target'] == target
    assert (items[0]['taskId'], items[0]['submissionId']) == ('stage', 's1')
    assert len(items[0]['facts']) == 1 and '"matrixEventId":"$actual"' in items[0]['facts'][0]


@pytest.mark.parametrize("requested,expected", [("page", "dev"), ("test-report", "test"), ("shared", None), ("unknown", None)])
def test_final_review_reads_only_unambiguous_accepted_artifacts(bridge, monkeypatch, requested, expected):
    import task_canonical
    monkeypatch.setattr(task_canonical, "admit", lambda _: {"ok": True})
    accepted = [{"id": "dev", "candidate": {"artifacts": [{"artifactId": "page"}, {"artifactId": "shared"}]}},
                {"id": "test", "candidate": {"artifacts": [{"artifactId": "shared"}], "reportFile": {"artifactId": "test-report"}}}]
    calls = []
    def call(args):
        calls.append(args)
        return {"ok": False, "effect": "none"}
    bridge.invoke({"operation": "task", "arguments": {"action": "files_read", "artifactId": requested},
                   "context": {"role": "leader", "completion": "main", "context": {"acceptedResults": accepted}}}, call=call)
    assert calls[0].get("taskId") == expected
    for input_id, resolved in [("main", expected or "main"), ("explicit-child", "explicit-child")]:
        bridge.invoke({"operation": "task", "arguments": {"action": "files_read", "taskId": input_id, "artifactId": requested},
                       "context": {"role": "leader", "completion": "main", "context": {"acceptedResults": accepted}}}, call=call)
        assert calls[-1]["taskId"] == resolved

def test_plain_room_continuation_prepares_current_execution(bridge, monkeypatch, tmp_path):
    import task_canonical
    monkeypatch.setattr(task_canonical, 'admit', lambda _: {'ok': True})
    root = tmp_path / 'tasks' / 'exec-new'
    context = {'role': 'worker', 'sourceEvent': '$followup', 'sourceRoom': '!room:test'}
    task = {'id': 'exec-new', 'kind': 'execution', 'status': 'in_progress',
            'roomId': '!room:test', 'assignmentId': 'assignment-new',
            'assignedTo': 'dev', 'mainTaskId': 'main-one'}
    calls = []
    def call(args):
        calls.append(args['action'])
        if args['action'] == 'get':
            return {'task': task}
        if args['action'] == 'begin':
            return {'task': task, 'taskDirectory': str(root),
                    'outputDirectory': str(root / 'output'), 'scratchDirectory': str(root / 'scratch')}
        return {'ok': False, 'effect': 'none', 'message': 'fixture stops before committing'}
    bridge.invoke({'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 'exec-new', 'summary': 'done'},
                   'context': context}, call=call)
    assert calls == ['get', 'begin', 'submit']
    assert context['execution'] == 'exec-new'

def test_plain_room_continuation_rejects_other_room_before_begin(bridge):
    calls = []
    def call(args):
        calls.append(args['action'])
        return {'task': {'id': 'exec-other', 'kind': 'execution', 'roomId': '!elsewhere:test'}}
    with pytest.raises(ValueError, match='current room'):
        bridge.invoke({'operation': 'task', 'arguments': {'action': 'submit', 'taskId': 'exec-other', 'summary': 'done'},
                       'context': {'role': 'worker', 'sourceRoom': '!room:test'}}, call=call)
    assert calls == ['get']


def test_leader_can_rework_exact_accepted_result_in_ordinary_task_room(bridge, monkeypatch):
    import task_canonical
    monkeypatch.setattr(task_canonical, 'admit', lambda _: {'ok': True})
    calls = []
    task = {'id': 'exec-one', 'kind': 'execution', 'roomId': '!task:test',
            'mainTaskId': 'main', 'status': 'completed', 'submissionId': 'accepted-one'}

    def call(args):
        calls.append(args['action'])
        if args['action'] == 'get':
            return {'task': task}
        return {'ok': False, 'effect': 'none', 'reworkId': 'round-id', 'reworkedTaskId': 'exec-one'}

    payload = {'operation': 'task', 'context': {'role': 'leader', 'sourceRoom': '!task:test'},
               'arguments': {'action': 'rework', 'taskId': 'exec-one', 'submissionId': 'accepted-one',
                             'spec': 'Fix the accepted result', 'note': 'QA found an error'}}
    outcome = bridge.invoke(payload, call=call)
    assert not outcome['phaseComplete'] and 'displayText' not in outcome
    assert calls == ['get', 'rework']
    payload['context']['sourceRoom'] = '!other-task:test'
    with pytest.raises(ValueError, match='current main Task'):
        bridge.invoke(payload, call=call)
    assert calls == ['get', 'rework', 'get']


def test_task_room_context_reads_current_task_and_owned_execution_without_chat(bridge):
    calls = []
    def get(path):
        assert path.startswith("tasks/room-context?roomId=")
        return {"taskId": "main", "teamId": "alpha", "executionTaskId": "leaf"}
    def call(arguments):
        calls.append(arguments)
        task = {"id": arguments["taskId"], "roomId": "!task:test", "team": "alpha", "spec": "current requirement", "status": "in_progress",
                "kind": "execution" if arguments["taskId"] == "leaf" else "main", "mainTaskId": "main",
                "assignmentId": "dispatch", "assignedTo": "canonical-worker"}
        return {"task": task, **({"taskDirectory": "/shared/tasks/leaf", "outputDirectory": "/shared/tasks/leaf/workspace",
                                 "scratchDirectory": "/shared/tasks/leaf/workspace/scratch"} if arguments["action"] == "begin" else {})}
    result = bridge.invoke({"operation": "room_context", "room": "!task:test"}, call=call, get_json=get)
    assert [row["action"] for row in calls] == ["get", "get", "begin"]
    assert result["context"]["mainTask"]["id"] == "main"
    assert result["context"]["task"]["id"] == "leaf"
    assert result["context"]["currentExecution"]["id"] == "leaf"
    public = bridge.invoke({"operation": "model_context", "context": result["context"]})
    assert public["currentExecution"]["id"] == "leaf"
    assert "spec" not in public["currentExecution"]
    assert public["task"]["spec"] == public["mainTask"]["spec"] == "current requirement"
    assert result["context"]["currentExecution"]["spec"] == "current requirement"
    assert result["context"]["outputDirectory"] == "/shared/tasks/leaf/workspace"
    assert result["execution"] == "leaf"
    # This public bridge result is passed to native runtimes as JSON, just
    # like prepare_event; its internal Path/tuple acknowledgement cannot leak.
    transported = json.loads(json.dumps(result))
    assert transported["ack"] == ["leaf", "/shared/tasks/leaf", "canonical-worker", "dispatch"]
    assert "Matrix chat history" in result["fact"]


def test_task_room_without_owned_execution_does_not_prepare_or_assign_work(bridge):
    from unittest.mock import Mock
    call = Mock(return_value={"task": {"id": "main", "roomId": "!task:test", "status": "in_progress"}})
    result = bridge.invoke({"operation": "room_context", "room": "!task:test"}, call=call,
                           get_json=lambda path: {"taskId": "main"})
    call.assert_called_once_with({"action": "get", "taskId": "main"})
    assert "execution" not in result
    assert "outputDirectory" not in result["context"]


def test_personal_room_does_not_invent_a_task_and_foreign_task_room_is_rejected(bridge):
    from unittest.mock import Mock
    call = Mock()
    assert bridge.invoke({"operation": "room_context", "room": "!dm:test"}, call=call, get_json=lambda path: {}) == {}
    call.assert_not_called()
    with pytest.raises(ValueError, match="Task room context unavailable"):
        bridge.invoke({"operation": "room_context", "room": "!task:test"}, get_json=lambda path: {"taskId": "main"},
                      call=lambda args: {"task": {"id": "main", "roomId": "!foreign:test"}})


@pytest.mark.parametrize("grouped", [False, True])
def test_main_get_pages_match_prepared_context_and_keep_references(bridge, grouped):
    nodes = [{"id": str(i), "taskId": f"exec-{i}", "status": "completed",
              "spec": "repeated instructions"} for i in range(7)]
    accepted = [{"id": node["taskId"], "submissionId": "s" + node["id"], "resultStatus": "SUCCESS",
                 "candidate": {"summary": "论点" + node["id"], "report": "full report",
                               "reportFile": {"artifactId": "report-" + node["id"], "version": "rv"},
                               "artifacts": [{"name": "辩论.md", "artifactId": node["id"], "version": "v", "sha256": "v"}]}}
                for node in reversed(nodes)]
    task = {"id": "main", "kind": "main", "spec": "original", "nodes": nodes, "acceptedResults": accepted}
    snapshot = {"version": "v1", "task": task}

    def get(**page):
        calls = []
        payload = {"operation": "task", "context": {"role": "leader"},
                   "arguments": {"taskId": "main", **page}}
        if grouped:
            views = bridge.invoke({"operation": "schema", "role": "leader", "includeFunctionViews": True})
            status = next(view["function"] for view in views["functionViews"]
                          if view["function"]["name"] == "task_status")
            assert payload["arguments"].keys() <= status["parameters"]["properties"].keys()
            payload["functionName"] = status["name"]
        else:
            payload["arguments"]["action"] = "get"
        response = bridge.invoke(payload, call=lambda args: calls.append(args) or snapshot)
        assert calls == [{"action": "get", "taskId": "main"}]
        assert bridge.model_result(response) == response["result"]
        assert response["result"]["version"] == "v1"
        return response["result"]["task"]

    first = get(limit=6, offset=0)
    assert first == bridge.task_context.model_context(task)
    assert first == bridge.task_context.model_context({"mainTask": task})["mainTask"]
    assert first["nodeCount"] == 7 and first["nextOffset"] == 6
    assert len(first["nodes"]) == 6 and first["spec"] == "original"
    assert "repeated instructions" not in str(first) and "full report" not in str(first)
    last = get(offset=first["nextOffset"])
    assert "nextOffset" not in last
    assert [n["taskId"] for n in first["nodes"] + last["nodes"]] == [n["taskId"] for n in nodes]
    node = last["nodes"][0]
    assert node["summary"] == "论点6" and node["submissionId"] == "s6"
    assert node["reportFile"] == {"artifactId": "report-6", "version": "rv"}
    assert node["artifacts"] == [{"name": "辩论.md", "artifactId": "6", "version": "v"}]
    assert task["acceptedResults"][0]["candidate"]["report"] == "full report"
    assert len(task["nodes"]) == 7 and get(offset=2, limit=1)["nextOffset"] == 3


@pytest.mark.parametrize("page", [{"limit": 0}, {"offset": -1}, {"offset": True}, {"limit": "6"}])
def test_invalid_node_page_does_not_call_cli(bridge, page):
    result = bridge.invoke({"operation": "task", "context": {"role": "leader"},
                            "arguments": {"action": "get", "taskId": "main", **page}},
                           call=lambda args: pytest.fail("unexpected CLI call"))
    assert result["result"]["ok"] is False and result["result"]["effect"] == "none"


def ready_room_task():
    return {"id": "main", "roomId": "!task:test", "kind": "main", "status": "in_progress",
            "nodes": [{"taskId": "leaf", "status": "completed"}],
            "acceptedResults": [{"id": "leaf", "kind": "execution", "mainTaskId": "main",
                                 "status": "completed", "resultStatus": "SUCCESS", "submissionId": "s",
                                 "candidate": {"id": "s", "artifacts": []},
                                 "handoff": {"actorRole": "worker", "actorName": "dev", "submissionId": "s"}}]}


@pytest.mark.parametrize("room", [{"sourceRoom": "!task:test"}, {"sources": [
    {"roomId": "!task:test", "userId": "@admin:test", "eventId": "$request"}]}])
def test_leader_can_finish_in_task_room_after_notification_turn(bridge, room):
    calls = []
    def call(args):
        calls.append(args)
        if args["action"] == "get":
            return {"task": ready_room_task()}
        return {"task": {"id": "main", "status": "completed", "completionId": "c"},
                "notification": {"status": "queued", "recipient": "manager", "eventId": "notice"}}

    args = {"action": "complete", "taskId": "main", "report": "Verified"}
    outcome = bridge.invoke({"operation": "task", "context": {"role": "team_leader", **room},
                             "arguments": args}, call=call)
    assert calls == [{"action": "get", "taskId": "main"}, args]
    assert outcome["phaseComplete"] and outcome["receiptId"] and outcome["displayText"] == "Verified"


@pytest.mark.parametrize("case", ["foreign", "changed", "unfinished", "closed", "worker", "planning", "other"])
def test_room_completion_requires_current_verified_evidence_and_scope(bridge, case):
    task = ready_room_task()
    context = {"role": "leader", "sourceRoom": "!task:test"}
    if case == "foreign": task["roomId"] = "!foreign:test"
    if case == "changed": task["acceptedResults"][0]["candidate"]["id"] = "changed"
    if case == "unfinished": task["nodes"][0]["status"] = "assigned"
    if case == "closed": task["status"] = "completed"
    if case == "worker": context["role"] = "worker"
    if case == "planning": context["planning"] = ["main"]
    if case == "other": context["completion"] = "other"

    def read(args):
        assert args["action"] == "get"
        return {"task": task}

    with pytest.raises(bridge.NativeTaskValidationError):
        bridge.invoke({"operation": "task", "context": context,
                       "arguments": {"action": "complete", "taskId": "main", "report": "done"}}, call=read)


@pytest.mark.parametrize("action", ["accept", "reject"])
def test_room_review_requires_exact_current_submission(bridge, action):
    task = {"id": "leaf", "mainTaskId": "main", "kind": "execution", "roomId": "!task:test",
            "status": "submitted", "submissionId": "s", "candidate": {"id": "s", "artifacts": [],
            "reportFile": {"artifactId": "report-s"}}}
    calls = []
    def call(args):
        calls.append(args["action"])
        return {"task": task} if args["action"] == "get" else {"ok": False, "effect": "none"}

    payload = {"operation": "task", "context": {"role": "leader", "sourceRoom": "!task:test"},
               "arguments": {"action": action, "taskId": "leaf", "note": "Reviewed", "submissionId": "s"}}
    bridge.invoke(payload, call=call)
    assert calls == ["get", action]
    payload["arguments"]["submissionId"] = "stale"
    with pytest.raises(bridge.NativeTaskValidationError):
        bridge.invoke(payload, call=call)
    assert calls[-1] == "get"


def test_force_finish_requires_marked_success_receipt_without_ready_event(bridge):
    args = {"action": "force_finish", "taskId": "main", "reason": "Missing QA", "report": "Results"}
    payload = {"operation": "task", "context": {"role": "leader", "sourceRoom": "!task:test"}, "arguments": args}
    result = {"task": {"id": "main", "status": "completed", "resultStatus": "SUCCESS", "completionId": "c",
                       "forceFinishReason": "Missing QA", "summary": "Results\n\n强制完结 · Missing QA"},
              "notification": {"status": "pending"}}
    outcome = bridge.invoke(payload, call=lambda _: result)
    assert outcome["phaseComplete"] and outcome["displayText"] == result["task"]["summary"]
    del result["task"]["forceFinishReason"]
    assert not bridge.invoke(payload, call=lambda _: result)["phaseComplete"]
    payload["context"]["role"] = "worker"
    with pytest.raises(ValueError):
        bridge.invoke(payload, call=lambda _: pytest.fail("worker attempted forced closure"))


def test_unavailable_evidence_preserves_bound_room_for_diagnosis(bridge):
    result = bridge.invoke({"operation": "room_context", "room": "!task:test"},
                           get_json=lambda _: {"taskId": "main", "teamId": "alpha"},
                           call=lambda _: {"ok": False, "httpStatus": 503})
    assert result["context"]["task"]["id"] == "main"
    assert "unavailable" in result["fact"] and "completion" not in result


def test_plan_node_id_error_before_dispatch(bridge, monkeypatch):
    monkeypatch.setattr(bridge.task_cli.shutil, "which", lambda _: "/bin/agt")
    node = {"id": "核算节点", "assignedTo": "worker", "spec": "compute", "dependsOn": []}
    args = {"action": "plan", "taskId": "main", "nodes": [node]}
    with pytest.raises(ValueError, match=r"nodes\[0\].id.*title"):
        bridge.task_cli.command(args)
    node.update(id="compute", title="核算节点")
    bridge.task_cli.command(args)


@pytest.mark.parametrize("change", [{}, {"roomId": "!elsewhere"}, {"kind": "execution"},
                                    {"status": "completed"}, {"planId": "existing"}, {"id": "other"}])
def test_room_leader_can_resume_only_missing_initial_plan(bridge, change):
    task = {"id": "main", "kind": "main", "status": "planned", "roomId": "!room", **change}
    payload = {"operation": "task", "context": {"role": "leader", "sources": [{"roomId": "!room", "eventId": "$input"}]},
               "arguments": {"action": "plan", "taskId": "main", "nodes": [], "overview": "Compute"}}
    def call(args):
        if args["action"] == "get":
            return {"task": task}
        assert not change and args["action"] == "plan"
        return {"task": {**task, "planId": "saved"}, "progress": "ready", "assignments": []}

    if change:
        with pytest.raises(ValueError):
            bridge.invoke(payload, call=call)
    else:
        assert bridge.invoke(payload, call=call)["contextUpdate"]["planned"] == ["main"]
    payload["context"]["role"] = "worker"
    with pytest.raises(ValueError):
        bridge.invoke(payload, call=lambda _: pytest.fail("worker cannot plan"))


def test_leader_can_intervene_from_follow_up_without_a_prepared_review(bridge):
    calls = []
    args = {'action': 'recover_review', 'taskId': 't1', 'submissionId': 'current', 'eventId': 'failed'}
    result = {'status': 'submitted', 'notification': {'status': 'queued', 'eventId': 'new'}}
    response = bridge.invoke({'operation': 'task', 'arguments': args, 'context': {'role': 'leader'}},
                             call=lambda bound: calls.append(bound) or result)
    assert calls == [args]
    assert response['result'] == result and not response['phaseComplete']
    for action in ('approve', 'recover_review'):
        with pytest.raises(ValueError, match='unavailable'):
            bridge.invoke({'operation': 'task', 'arguments': {**args, 'action': action},
                           'context': {'role': 'leader' if action == 'approve' else 'worker'}},
                          call=lambda _: pytest.fail('unauthorized intervention'))


def test_scheduled_stop_binds_task_and_generation(bridge):
    context = {"role": "leader", "persistTurn": {"taskId": "main", "generation": "current"}}
    calls = []

    def call(arguments):
        calls.append(arguments)
        return {"task": {"id": "main", "kind": "main"}}

    def invoke(identity, mode):
        arguments = {"action": "persist", "taskId": identity, "mode": mode, "generation": "model"}
        return bridge.invoke({"operation": "task", "arguments": arguments, "context": context}, call=call)

    invoke("main", "off")
    for identity, mode in [("other", "off"), ("main", "follow_up")]:
        with pytest.raises(ValueError, match="only stop its own goal"):
            invoke(identity, mode)
    assert len(calls) == 1 and calls[0]["generation"] == "current"


def test_rework_from_leader_inbox_requires_current_parent_acceptance(bridge, monkeypatch):
    import task_canonical
    monkeypatch.setenv('AGENTTEAMS_WORKER_ROOM_ID', '!inbox:test')
    monkeypatch.setattr(task_canonical, 'admit', lambda _: {'ok': True})
    child = dict(id='exec-one', kind='execution', roomId='!task:test', mainTaskId='main',
                 team='alpha', status='completed', submissionId='accepted-one')
    main = dict(id='main', kind='main', roomId='!task:test', team='alpha', acceptedResults=[child])
    writes = []

    def call(args):
        if args['action'] == 'get':
            return {'task': {'main': main, 'exec-one': child}[args['taskId']]}
        writes.append(args['action'])
        return {'ok': False, 'effect': 'none'}

    payload = dict(operation='task', context=dict(role='team_leader', sourceRoom='!inbox:test'),
                   arguments=dict(action='rework', taskId='exec-one', submissionId='accepted-one',
                                  spec='Fix result', note='empty file'))
    bridge.invoke(payload, call=call)
    for change in [dict(team='other'), dict(roomId='!else:test'), dict(acceptedResults=[]),
                   dict(acceptedResults=[dict(child, submissionId='stale')])]:
        original = main.copy()
        main.update(change)
        with pytest.raises(ValueError, match='current main Task'):
            bridge.invoke(payload, call=call)
        main.update(original)
    assert writes == ['rework']


@pytest.mark.parametrize("role", ["worker", "remote-member", "standalone"])
def test_worker_context_only_contains_execution_and_artifact_guidance(bridge, role):
    schema = bridge.invoke({"operation": "schema", "role": role, "includeInstructions": True})
    instructions = schema.pop("workerInstructions")
    assert "## Execute as Worker" in instructions and "## Read artifacts" in instructions
    assert "outputDirectory" in instructions and "scratchDirectory" in instructions
    for section in ("## Manager intake", "## Plan as Leader", "## Review as Leader", "## Complete as Leader"):
        assert section not in instructions
    assert not any(term in json.dumps(schema) for term in ("force_finish", "replacementNodes", "Manager/Leader", "taskflow"))
    assert schema == bridge.invoke({"operation": "schema", "role": role})


@pytest.mark.parametrize("role", ["leader", "team_leader", "manager"])
def test_intake_projection_keeps_role_actions_and_hides_other_duties(bridge, role):
    payload = {"operation": "schema", "role": role}
    schema = bridge.invoke(dict(payload, includeInstructions=True))
    contract = schema.pop("roleInstructions")
    assert schema == bridge.invoke(payload)
    assert "## Execute as Worker" not in contract
    assert "### Input references" in contract and "## Read artifacts" in contract
    assert ("### Team routing" in contract) == (role == "manager")
    for section in ("Plan", "Review", "Complete"):
        assert (f"## {section} as Leader" in contract) == (role != "manager")


def test_grouped_registration_keeps_the_canonical_role_and_command(bridge):
    schema = {"operation": "schema", "role": "leader"}
    assert "functionViews" not in bridge.invoke(schema)
    for role in ("worker", "manager"):
        assert "functionViews" not in bridge.invoke(dict(schema, role=role, includeFunctionViews=True))
    views = bridge.invoke(dict(schema, includeFunctionViews=True))["functionViews"]
    assert len(views) == 8
    calls = []
    def run(args):
        calls.append(args)
        return {"task": {"id": "main"}}
    payload = {"operation": "task", "context": {"role": "leader"}, "arguments": {"taskId": "main"}}
    bridge.invoke(dict(payload, functionName="task_status"), call=run)
    bridge.invoke(dict(payload, arguments={"taskId": "main", "action": "get"}), call=run)
    assert len(calls) == 2 and calls[0] == calls[1]
    for change in ({"functionName": "task_status", "context": {"role": "worker"}},
                   {"functionName": "task_files", "arguments": {"taskId": "main", "action": "cancel"}},
                   {"functionName": "task_review", "arguments": {"action": "submit"}},
                   {"functionName": "task_status", "arguments": {"_nativeSource": {}}}):
        with pytest.raises(bridge.NativeTaskValidationError):
            bridge.invoke(dict(payload, **change), call=run)
    assert len(calls) == 2


def test_all_grouped_leader_calls_build_the_same_cli_invocation(bridge, monkeypatch):
    """Cover the full public partition including arguments bound by the native receipt."""
    import task_groups

    monkeypatch.setattr(bridge.task_cli.shutil, "which", lambda _: "agt")
    source = bridge.receipts.creation_sources(dict(event_id="$request", room_id="!team:test",
                                                   sender_id="@human:test"))
    review = dict(review=["work", "submission"])
    node = dict(id="audit", assignedTo="worker", spec="verify total", dependsOn=[])
    accepted = dict(mainTaskId="main", id="work", submissionId="submission", status="completed")
    ready = dict(completion="main", context=dict(acceptedResults=[accepted]))
    recovery = dict(taskId="work", team="alpha", main="main", generation="4", reason="interrupted")
    examples = {
        "create": (dict(sources=source), dict(leader="lead", title="Quarterly audit")),
        "get": ({}, dict(taskId="main", offset=0, limit=3)),
        "plan": (dict(planning=["main"]), dict(taskId="main", nodes=[node], overview="Verify accounts")),
        "amend": ({}, dict(taskId="main", spec="add audit", note="new scope", replacementNodes=[node])),
        "accept": (review, dict(taskId="work", note="total verified")),
        "reject": (review, dict(taskId="work", note="wrong total", replacementSpec="fix the total",
                                replacementNodes=[node])),
        "rework": (ready, dict(taskId="work", submissionId="submission", spec="revise", note="missing item")),
        "recover_review": ({}, dict(taskId="work", submissionId="submission", eventId="failed")),
        "request_blocker_review": ({}, dict(recovery, reviewToken="current")),
        "retry_execution": ({}, dict(recovery, instructions="use verified inputs")),
        "persist": (dict(persistTurn=dict(taskId="main", generation="watch")), dict(taskId="main", mode="off")),
        "files_list": ({}, dict(taskId="work")),
        "files_read": ({}, dict(taskId="work", artifactId="file", version="v1", offset=0, limit=512)),
        "files_get": ({}, dict(taskId="work", name="result.csv")),
        "complete": (ready, dict(taskId="main", report="verified", artifacts=[])),
        "cancel": ({}, dict(taskId="main", reason="withdrawn")),
        "force_finish": ({}, dict(taskId="main", reason="unrecoverable", report="incomplete")),
    }
    assert set(examples) == set(bridge.task_cli.role_actions("leader"))

    class Captured(Exception):
        pass

    def capture(arguments):
        argv, env = bridge.task_cli.command(arguments)
        raise Captured(argv, {k: v for k, v in env.items() if k.startswith("AGENTTEAMS_ORIGIN_")})

    for name, (actions, _) in task_groups.GROUPS.items():
        for action in actions:
            context, fields = examples[action]
            args = dict(fields, action=action)
            request = dict(operation="task", context=dict(context, role="leader"), arguments=args)
            with pytest.raises(Captured) as single:
                bridge.invoke(request, call=capture)
            with pytest.raises(Captured) as grouped:
                bridge.invoke(dict(request, functionName=name, arguments=fields if len(actions) == 1 else args),
                              call=capture)
            assert single.value.args == grouped.value.args, action


def test_ready_event_uses_optional_short_read_without_changing_explicit_tool(bridge, monkeypatch):
    import hashlib

    digest = hashlib.sha256(b"approved").hexdigest()
    file = dict(name="check.txt", kind="output", size=8, artifactId="art", sha256=digest, version=digest)
    child = dict(id="step", kind="execution", mainTaskId="main", status="completed", submissionId="s",
                 candidate=dict(id="s", artifacts=[file]), resultStatus="SUCCESS",
                 handoff=dict(actorRole="worker", actorName="editor", submissionId="s"))
    task = dict(id="main", kind="main", status="in_progress", nodes=[dict(taskId="step", status="completed")],
                acceptedResults=[child])
    calls = []

    def run(argv, **kwargs):
        calls.append((argv, kwargs["timeout"]))
        result = (dict(task=task) if "get" in argv else
                  dict(taskId="step", name=file["name"], version=digest, text="approved", truncated=False))
        return subprocess.CompletedProcess(argv, 0, json.dumps(result), "")

    monkeypatch.setattr(bridge.task_cli.shutil, "which", lambda _: "/bin/agt")
    monkeypatch.setattr(bridge.task_cli.subprocess, "run", run)
    prepared = bridge.invoke(dict(operation="prepare_event", event=dict(kind="main_task_ready", main_task_id="main")))
    assert "approved" in bridge.task_context.prepared_text(prepared)
    assert calls[1][0][:5] == ["/bin/agt", "task", "files", "read", "step"]
    assert "--artifact" in calls[1][0] and digest in calls[1][0]
    bridge.task_cli.run(dict(action="files_read", taskId="step", artifactId="art"))
    assert [timeout for _, timeout in calls] == [120, 2, 120]


def test_scheduled_rework_requires_current_watch_and_parent(bridge, monkeypatch):
    import task_canonical
    monkeypatch.setattr(task_canonical, 'admit', lambda _: {'ok': True})
    row = dict(id="step", mainTaskId="main", status="completed", submissionId="v1")
    watch = dict(generation="g", delivery="d")
    writes = []
    def call(args):
        if args["action"] == "get":
            return {"task": dict(kind="main", id="main", persist=watch, acceptedResults=[row])}
        writes.append(args["action"])
        return {"ok": False, "effect": "none"}
    payload = dict(operation="task", context=dict(role="leader", persistTurn=dict(taskId="main", generation="g"),
                   context=dict(persist=dict(watch))), arguments=dict(action="rework", taskId="step",
                   submissionId="v1", spec="Fix review", note="new comment"))
    bridge.invoke(payload, call=call)
    watch["delivery"] = "new"
    with pytest.raises(ValueError, match="current main Task"):
        bridge.invoke(payload, call=call)
    watch["delivery"] = "d"
    row["mainTaskId"] = "other"
    with pytest.raises(ValueError, match="current main Task"):
        bridge.invoke(payload, call=call)
    assert writes == ["rework"]


def test_room_feedback_exposes_accepted_producers_beyond_first_page(bridge):
    task = {"kind": "main", "id": "main", "roomId": "!task:test",
            "nodes": [{"taskId": str(i), "status": "completed", "spec": "long"} for i in range(27)],
            "acceptedResults": [{"id": "26", "submissionId": "current", "candidate": {"summary": "old report"}}]}
    prepared = bridge.invoke({"operation": "room_context", "room": "!task:test"},
                             get_json=lambda _: {"taskId": "main"}, call=lambda _: {"task": task})
    view = bridge.task_context.model_context(prepared["context"])
    assert view["task"]["nodes"][-1] == {"taskId": "26", "status": "completed", "submissionId": "current"}
    assert "acceptedResults" not in view["task"] and "_roomContinuation" not in view
    assert task["acceptedResults"][0]["candidate"]["summary"] == "old report"
    assert bridge.task_context.model_context({"task": task})["task"]["nextOffset"] < 27


def test_feedback_rework_counts_frozen_inputs_and_live_consumers_once(bridge):
    task = {"kind": "main", "nodes": [
        {"id": "a", "taskId": "a", "submissionId": "sa", "status": "completed"},
        {"id": "old-b", "taskId": "b", "acceptedInputIds": ["a"], "status": "completed"},
        {"taskId": "c", "dependsOn": ["a"], "status": "completed"},
        {"taskId": "qa", "dependsOn": ["b", "c"], "status": "in_progress"},
        {"taskId": "ship", "dependsOn": ["qa"], "status": "planned"},
        {"taskId": "parallel", "status": "in_progress"}],
        "acceptedResults": [{"id": "b", "submissionId": "sb"}]}
    view = bridge.task_context.model_context({"task": task, "_roomContinuation": True})
    a, b, *rest = view["task"]["nodes"]
    assert a["reworkDownstream"] == 4 and a["affectedActive"] == ["qa"]
    assert b["reworkDownstream"] == 2 and b["affectedActive"] == ["qa"]
    assert b["id"] == "old-b" and b["submissionId"] == "sb"
    assert all("reworkDownstream" not in row for row in rest)
    assert task["nodes"][0]["id"] == "a" and "affectedActive" not in task["nodes"][0]


def test_wait_for_pr_change_uses_admitted_observation(bridge):
    calls = []
    snapshot = dict(complete=True, delivery="verified")
    watch = dict(generation="g", delivery="verified", pullRequests=snapshot)
    context = dict(role="leader", persistTurn=dict(taskId="main", generation="g"), context=dict(persist=watch))
    args = dict(action="persist", mode="wait_for_pr_change", taskId="main", delivery="forged", prReport="zh")

    def run():
        return bridge.invoke(dict(operation="task", arguments=args, context=context),
                             call=lambda a: calls.append(a) or {"ok": True})

    run()
    assert calls == [dict(args, generation="g", delivery="verified")]
    snapshot["complete"] = False
    with pytest.raises(ValueError, match="current PR snapshot"):
        run()
    snapshot.update(complete=True, delivery="other")
    with pytest.raises(ValueError, match="current PR snapshot"):
        run()
    del context["persistTurn"]
    with pytest.raises(ValueError, match="scheduled PR review"):
        run()
    assert len(calls) == 1


def test_wait_receipt_closes_only_matching_probe_without_replaying_plan(bridge):
    watch = dict(generation="g", delivery="d", pullRequests=dict(delivery="d", complete=True, steps="v"))
    context = dict(role="leader", persistTurn=dict(taskId="main", generation="g"), context=dict(persist=watch))
    args = dict(action="persist", mode="wait_for_pr_change", taskId="main", prReport="zh")

    def run(**changes):
        snapshot = dict(watch["pullRequests"], **{"reviewedSteps": "v", "report": "zh", **changes})
        task = dict(id="main", persist=dict(watch, pullRequests=snapshot), nodes=["long report"] * 1000)
        return bridge.invoke(dict(operation="task", arguments=args, context=context),
                             call=lambda a: dict(ok=True, task=task))

    receipt = run()
    assert receipt["phaseComplete"] and receipt["receiptId"] == "pr-wait-d"
    assert "long report" not in str(receipt) and len(str(receipt)) < 400
    for wrong in [dict(delivery="old"), dict(complete=False), dict(reviewedSteps="old"), dict(report="quiet")]:
        assert not run(**wrong)["phaseComplete"]


@pytest.mark.parametrize("change,terminal", [
    ({}, True), ({"dispatchStatus": "pending"}, False), ({"effect": "unknown"}, False),
    ({"correctionId": ""}, False), ({"ok": False}, False),
    ({"roomId": "!another:test"}, False), ({"kind": "execution"}, False),
    ({"id": "other"}, False), ({"multiple": True}, False), ({"edit": True}, False),
])
def test_main_append_note_owns_only_its_own_room_reply(bridge, change, terminal):
    context = dict(role="leader", sourceRoom="!room:test", sourceEvent="$ask")
    if change.get("multiple"):
        context["sources"] = [{"eventId": "$ask"}, {"eventId": "$another"}]
    args = dict(action="amend", taskId="main", spec="Verify the fix", note="I'll have QA verify the fix.")
    if not change.get("edit"):
        args["replacementNodes"] = [dict(id="verify", assignedTo="qa", spec="Verify", dependsOn=[])]
    result = dict(task=dict(id="main", kind="main", roomId="!room:test", status="in_progress"),
                  effect="committed", dispatchStatus="ready", correctionId="a" * 64)
    for key in ("id", "kind", "roomId"):
        if key in change:
            result["task"][key] = change[key]
    result.update({k: change[k] for k in ("effect", "dispatchStatus", "ok", "correctionId") if k in change})
    outcome = bridge.invoke(dict(operation="task", context=context, arguments=args), call=lambda _: result)
    assert outcome["phaseComplete"] is terminal
    if terminal:
        assert outcome["receiptId"] and not outcome.get("displayText")
        assert args["note"] not in outcome["fact"]
