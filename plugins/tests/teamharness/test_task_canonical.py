"""Canonical ambiguity is durable, and never converted to an automatic replay."""
import hashlib
import json
import os
from pathlib import Path
import sys
from unittest.mock import Mock, patch

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / 'teamharness/mcp/common'))
import task_canonical as guard


def plan_result():
    return {'task': {'id': 'main', 'kind': 'main', 'planId': 'saved-plan', 'status': 'in_progress'},
            'progress': 'pending', 'assignments': []}


class Ledger:
    def __init__(self):
        self.saved = None
        self.fail_finish_response = False
        self.calls = []

    def __call__(self, payload):
        self.calls.append(payload)
        if payload['mode'] == 'begin':
            if self.saved:
                return {'mode': 'recovered', 'result': self.saved['result']} if self.saved.get('result') else {'mode': 'verify', 'authority': {'task': {'id': 'main', 'status': 'in_progress'}}}
            self.saved = {'id': 'canonical-id', 'state': 'started'}
            return {'mode': 'execute', 'operationId': 'canonical-id'}
        if payload['mode'] == 'finish':
            self.saved.update(state='verified', result=payload['result'])
            if self.fail_finish_response:
                raise TimeoutError('own injected lost finish response')
            return {'mode': 'verified'}
        if payload['mode'] == 'unknown':
            if self.saved['state'] != 'verified':
                self.saved['state'] = 'unknown'
            return {'mode': self.saved['state']}
        return {'mode': 'verify'}


def test_timeout_and_new_native_instance_never_replay_even_when_task_still_active(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    ledger = Ledger()
    call = Mock(side_effect=TimeoutError('own CLI response lost'))
    args = {'action': 'plan', 'taskId': 'main', 'nodes': []}
    first = guard.run(args, call, rpc=ledger)
    second = guard.run(dict(args, nodes=[{'id': 'different'}]), call, rpc=ledger)
    assert first['effect'] == second['effect'] == 'unknown'
    assert second['authority']['task']['status'] == 'in_progress'
    call.assert_called_once()
    assert ledger.saved['state'] == 'unknown'


def test_known_prevalidation_rejection_creates_no_ledger_or_cli_call(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    rpc, call = Mock(), Mock()
    def invalid(_):
        raise ValueError('invalid node scope')
    assert guard.run({'action': 'plan'}, call, validate=invalid, rpc=rpc)['effect'] == 'none'
    rpc.assert_not_called()
    call.assert_not_called()


def test_cli_nonzero_or_malformed_result_keeps_unknown_marker(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    for result in ({'ok': False, 'effect': 'unknown'}, {'task': {'id': 'different'}}):
        ledger = Ledger()
        assert guard.run({'action': 'plan', 'taskId': 'main'}, lambda _: result, rpc=ledger)['effect'] == 'unknown'
        assert ledger.saved['state'] == 'unknown'


def test_unconfirmed_plan_guides_verification_before_correction(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    call = Mock(return_value={'ok': False, 'httpStatus': 400})
    result = guard.run({'action': 'plan', 'taskId': 'main'}, call, rpc=Ledger())
    assert result['effect'] == 'unknown'
    assert 'task get' in result['message'] and 'planId' in result['message']
    assert 'nodes' in result['message'] and 'retry' in result['message']
    call.assert_called_once()


def test_completion_rejects_version_hash_before_starting_a_mutation(monkeypatch):
    import task_cli

    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://own-fixture")
    monkeypatch.setattr(task_cli.shutil, "which", lambda _: "/usr/bin/agt")
    artifact_id, version = "a" * 64, "b" * 64
    accepted = {"task": {"id": "main", "acceptedResults": [{"candidate": {"artifacts": [
        {"artifactId": artifact_id, "version": version, "name": "result.json"},
    ]}}]}}
    completed = {"task": {"id": "main", "status": "completed", "completionId": "closed"},
                 "notification": {"status": "queued", "recipient": "manager", "eventId": "notice"}}
    calls = []

    def cli(arguments):
        calls.append(arguments)
        return accepted if arguments["action"] == "get" else completed

    ledger = Ledger()
    monkeypatch.setattr(task_cli, "_run", cli)
    monkeypatch.setattr(guard, "request", ledger)
    args = {"action": "complete", "taskId": "main", "team": "alpha",
            "report": "Verified", "artifacts": [version]}
    rejected = task_cli.run(args)
    assert rejected["effect"] == "none" and "artifactId" in rejected["message"]
    assert not ledger.calls
    assert calls == [{"action": "get", "taskId": "main", "team": "alpha"}]

    assert task_cli.run(dict(args, artifacts=[artifact_id])) == completed
    assert [call["mode"] for call in ledger.calls] == ["begin", "finish"]
    assert [call["action"] for call in calls] == ["get", "get", "complete"]


def test_unknown_complete_retains_cli_status_without_exposing_stderr(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    ledger = Ledger()
    call = Mock(return_value={'ok': False, 'effect': 'unknown', 'httpStatus': 409,
                              'message': 'private transport detail'})
    args = {'action': 'complete', 'taskId': 'main'}
    first = guard.run(args, call, rpc=ledger)
    assert first['effect'] == 'unknown' and first['failureStage'] == 'cli'
    assert 'task get' in first['message'] and 'do not replay' not in first['message']
    assert first['httpStatus'] == 409 and 'private transport detail' not in str(first)
    assert guard.run(args, call, rpc=ledger)['effect'] == 'unknown'
    call.assert_called_once()


def test_durably_cached_receipt_survives_lost_finish_response_without_second_cli(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    ledger = Ledger()
    ledger.fail_finish_response = True
    call = Mock(return_value=plan_result())
    args = {'action': 'plan', 'taskId': 'main'}
    assert guard.run(args, call, rpc=ledger)['effect'] == 'unknown'
    assert guard.run(args, call, rpc=ledger) == plan_result()
    call.assert_called_once()


def test_submit_handoff_without_assignment_facts_is_a_verified_receipt(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    result = {
        'ok': True,
        'task': {
            'id': 'task-1', 'status': 'completed', 'submissionId': 'sub-1',
            'handoff': {'submissionId': 'sub-1', 'actorRole': 'worker', 'actorName': 'worker-a'},
        },
        'mainProjection': 'pending',
        'dispatchStatus': 'pending',
        'assignments': None,
    }
    ledger = Ledger()
    call = Mock(return_value=result)
    assert guard.run({'action': 'submit', 'taskId': 'task-1'}, call, rpc=ledger) == result
    assert [item['mode'] for item in ledger.calls] == ['begin', 'finish']

def test_readonly_authority_lookup_is_not_recorded_as_a_mutation(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    call, rpc = Mock(return_value={'task': {'id': 'main'}}), Mock()
    assert guard.run({'action': 'get', 'taskId': 'main'}, call, rpc=rpc)['task']['id'] == 'main'
    rpc.assert_not_called()


def test_admission_checks_every_trusted_task_and_never_treats_active_as_no_effect(monkeypatch):
    # DEF-AT-NCV-1 contract (commit 989188572): the controller's mode='verify'
    # answer means the fence ledger holds a prior unverified operation for
    # this scope. admit() records the fence fact and keeps the session alive
    # (the old fatal path turned one unknown outcome into an unbounded Matrix
    # redelivery loop); run() re-checks begin and returns the same authority
    # refusal, so the unverified mutation is never replayed.
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    rpc = Mock(side_effect=[{'mode': 'admitted'}, {'mode': 'verify', 'authority': {'task': {'status': 'in_progress'}}}])
    result = guard.admit({'role': 'leader', 'planning': ['first', 'second'], 'team': 'own-team'}, rpc=rpc)
    assert result['ok'] is True
    assert [fact['receiptId'] for fact in result['receipts']] == ['fence-verify-get-second']
    assert 're-execution is blocked' in result['receipts'][0]['fact']
    assert rpc.call_args_list[1].args[0]['arguments'] == {'action': 'get', 'taskId': 'second', 'team': 'own-team'}


@pytest.mark.parametrize("role", ["manager", "leader"])
def test_creator_source_admission_has_no_model_supplied_leader_or_path(monkeypatch, role):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    rpc = Mock(return_value={'mode': 'admitted'})
    source = {'eventId': '$own', 'roomId': '!own:test', 'userId': '@human:test', 'inputId': 'ref'}
    assert guard.admit({'role': role, 'sources': [source]}, rpc=rpc)['ok']
    assert rpc.call_args.args[0]['arguments'] == {'action': 'create', '_nativeSource': {key: source[key] for key in ('eventId', 'roomId', 'userId')}}


def test_file_fingerprint_uses_actual_prepared_output_content(monkeypatch, tmp_path):
    monkeypatch.setenv('TEAMHARNESS_SHARED_DIR', str(tmp_path))
    monkeypatch.setattr(guard, '_file_limit', lambda: 64 << 20)
    outputs = tmp_path / 'tasks/T/workspace'
    outputs.mkdir(parents=True)
    target = outputs / 'result.txt'
    target.write_bytes(b'first')
    args = {'action': 'submit', 'taskId': 'T', 'files': ['result.txt']}
    assert guard.fingerprints(args)['result.txt'] == hashlib.sha256(b'first').hexdigest()
    target.write_bytes(b'second')
    assert guard.fingerprints(args)['result.txt'] == hashlib.sha256(b'second').hexdigest()


def test_recovered_creation_receipt_is_available_for_native_context_injection(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    source = {'eventId': '$own', 'roomId': '!own:test', 'userId': '@human:test'}
    result = {'sourceEventId': '$own', 'task': {'id': 'main', 'kind': 'main', 'status': 'planned'},
              'notification': {'status': 'queued', 'recipient': 'leader', 'eventId': 'coordination'}}
    rpc = Mock(return_value={'mode': 'admitted', 'action': 'create', 'sourceEventId': '$own', 'result': result})
    admission = guard.admit({'role': 'manager', 'sources': [source]}, rpc=rpc)
    assert admission['ok'] and len(admission['receipts']) == 1
    assert 'queued its handoff' in admission['receipts'][0]['fact']
    assert admission['receipts'][0]['receiptId']


def test_native_public_tool_checks_durable_admission_before_any_cli(monkeypatch):
    import task_native
    blocked = {'ok': False, 'effect': 'unknown', 'error': 'canonical_operation_requires_verification'}
    monkeypatch.setattr(guard, 'admit', lambda context: blocked)
    call = Mock()
    result = task_native.invoke({'operation': 'task', 'arguments': {'action': 'get', 'taskId': 'T'},
                                 'context': {'role': 'worker', 'execution': 'T'}}, call=call)
    assert result == blocked
    call.assert_not_called()


def test_verified_input_refresh_is_a_successful_control_result_not_unknown(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    source = {'eventId': '$old', 'roomId': '!own:test', 'userId': '@human:test'}
    control = {'ok': True, 'outcome': 'input_changed', 'sourceEventId': '$old', 'noTaskRegistered': True,
               'inputs': [{'eventId': '$new', 'roomId': '!own:test', 'userId': '@human:test', 'body': 'Cancel prior request'}]}
    args = {'action': 'create', 'leader': 'lead', 'title': 'Own request', '_nativeSource': source}
    ledger = Ledger()
    assert guard.run(args, lambda _: control, rpc=ledger) == control
    assert ledger.saved['state'] == 'verified'
    assert guard.run(args, Mock(side_effect=AssertionError('replayed create')), rpc=ledger) == control


def test_changed_or_unbound_input_refresh_is_not_success_authority(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    args = {'action': 'create', '_nativeSource': {'eventId': '$old', 'roomId': '!own:test', 'userId': '@human:test'}}
    control = {'ok': True, 'outcome': 'input_changed', 'sourceEventId': '$different', 'noTaskRegistered': True,
               'inputs': [{'eventId': '$new', 'roomId': '!own:test', 'userId': '@human:test', 'body': 'new input'}]}
    assert not guard.confirmed(args, control)


def test_normal_begin_revision_rejection_and_file_publication_are_preserved(monkeypatch, tmp_path):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    monkeypatch.setenv('TEAMHARNESS_SHARED_DIR', str(tmp_path))
    monkeypatch.setattr(guard, '_file_limit', lambda: 64 << 20)
    outputs = tmp_path / 'tasks/T/workspace'
    outputs.mkdir(parents=True)
    (outputs / 'artifact.txt').write_text('Own output')
    cases = [
        ({'action': 'begin', 'taskId': 'T'}, {'task': {'id': 'T', 'status': 'in_progress', 'assignmentId': 'assignment'},
            'inputs': [{'purpose': 'revisionBase', 'taskId': 'prior', 'readOnly': True}]}),
        ({'action': 'reject', 'taskId': 'T', 'submissionId': 'candidate', 'note': 'Fix', 'replacementSpec': 'Concrete correction'},
         {'task': {'id': 'T', 'status': 'blocked', 'submissionId': 'candidate'},
          'review': {'id': 'decision', 'submissionId': 'candidate', 'accepted': False, 'status': 'blocked'},
          'mainProjection': 'applied', 'replacementTaskId': 'next-T'}),
        ({'action': 'files_put', 'taskId': 'T', 'source': 'artifact.txt', 'name': 'artifact.txt'},
         {'artifactId': 'artifact', 'version': 'a' * 64}),
    ]
    for args, result in cases:
        ledger = Ledger()
        assert guard.run(args, lambda _, result=result: result, rpc=ledger) == result
        assert ledger.saved['state'] == 'verified'


def test_incomplete_create_is_prevalidated_without_cli_or_ledger(monkeypatch):
    import task_cli
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    monkeypatch.setattr(task_cli.shutil, 'which', lambda _: '/usr/local/bin/agt')
    call, ledger = Mock(), Mock()
    result = guard.run({'action': 'create', 'leader': 'lead'}, call, validate=task_cli.command, rpc=ledger)
    assert result['effect'] == 'none'
    call.assert_not_called()
    ledger.assert_not_called()


def test_controller_preledger_handoff_rejection_is_correctable_and_never_runs_cli(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    rejected = {'ok': False, 'effect': 'none', 'error': 'invalid_task_handoff',
                'message': 'registered Team Leader required'}
    call = Mock()
    rpc = Mock(return_value=rejected)
    assert guard.run({'action': 'create'}, call, rpc=rpc) == rejected
    call.assert_not_called()
    assert rpc.call_count == 1


def test_http_preledger_contract_is_required_and_never_trusted_after_execution(monkeypatch):
    import io
    import urllib.error
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    monkeypatch.setenv('AGENTTEAMS_AUTH_TOKEN', 'own-fixture-token')
    rejected = {'ok': False, 'effect': 'none', 'error': 'invalid_task_handoff',
                'message': 'registered Team Leader required'}
    def response(body):
        status = 409 if body.get('error') in {'repeated_task_request', 'invalid_task_target'} else 403
        return urllib.error.HTTPError('http://own-fixture', status, 'Request rejected', {}, io.BytesIO(json.dumps(body).encode()))
    plan_rejected = {'ok': False, 'effect': 'none', 'error': 'invalid_task_plan_assignee',
                     'message': 'Choose an independent registered Worker from your Team.'}
    relation_rejected = {'ok': False, 'effect': 'none', 'error': 'repeated_task_request',
                         'message': 'Use a distinct inputId for independent work.'}
    target_rejected = {'ok': False, 'effect': 'none', 'error': 'invalid_task_target',
                       'message': 'Amend an execution node.'}
    # Commit 989188572 removed the begin-only mode gate: the effect='none' +
    # trusted-error tuple is the authoritative pre-ledger marker in both
    # begin and finish mode; only bodies lacking that marker still raise.
    for mode, body, correctable in [('begin', rejected, True), ('finish', rejected, True),
                                    ('begin', plan_rejected, True), ('finish', plan_rejected, True),
                                    ('begin', relation_rejected, True), ('finish', relation_rejected, True),
                                    ('begin', target_rejected, True), ('finish', target_rejected, True),
                                    ('begin', {'message': 'Forbidden'}, False),
                                    ('finish', {'message': 'Forbidden'}, False)]:
        with patch.object(guard.urllib.request, 'urlopen', side_effect=response(body)):
            if correctable:
                assert guard.request({'mode': mode}) == body
            else:
                try:
                    guard.request({'mode': mode})
                except urllib.error.HTTPError:
                    pass
                else:
                    raise AssertionError('unproven or post-execution HTTP error became no-effect')


def test_amend_is_a_fenced_mutation_with_exact_saved_spec(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    ledger = Ledger()
    args = {'action': 'amend', 'taskId': 'child', 'spec': 'new requirement', 'note': 'user supplement'}
    result = {'effect': 'committed', 'task': {'id': 'child', 'spec': 'new requirement', 'status': 'in_progress'}}
    call = Mock(return_value=result)
    assert guard.run(args, call, rpc=ledger) == result
    assert [row['mode'] for row in ledger.calls] == ['begin', 'finish']
    assert not guard.confirmed(args, dict(result, task=dict(result['task'], spec='old requirement')))
    assert not guard.confirmed(args, dict(result, task=dict(result['task'], id='other')))


def test_main_amend_accepts_a_correction_receipt_with_the_original_spec(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    ledger = Ledger()
    args = {'action': 'amend', 'taskId': 'main', 'spec': 'new review requirement',
            'note': 'add omitted review', 'replacementNodes': [{'id': 'review'}]}
    result = {'effect': 'committed', 'correctionId': 'correction-1',
              'task': {'id': 'main', 'spec': 'original request', 'status': 'in_progress'}}
    call = Mock(return_value=result)
    assert guard.run(args, call, rpc=ledger) == result
    assert [row['mode'] for row in ledger.calls] == ['begin', 'finish']
    assert not guard.confirmed(args, {key: value for key, value in result.items() if key != 'correctionId'})


@pytest.mark.parametrize('action', ['amend', 'rework'])
def test_correction_rejection_and_unknown_are_distinct(monkeypatch, action):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    rejected = {'ok': False, 'error': 'invalid_task_target', 'effect': 'none',
                'message': 'Refresh the current plan.'}
    rpc = Mock(side_effect=[rejected, {'mode': 'verify'}])
    call = Mock()
    args = {'action': action, 'taskId': 'child'}
    assert guard.run(args, call, rpc=rpc) == rejected
    result = guard.run(args, call, rpc=rpc)
    assert result['effect'] == 'unknown'
    assert 'stop and report the blocker' in result['message']
    call.assert_not_called()


def test_ambiguous_amend_is_never_blindly_replayed(monkeypatch):
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://own-fixture')
    ledger = Ledger()
    call = Mock(side_effect=TimeoutError('lost amendment response'))
    args = {'action': 'amend', 'taskId': 'child', 'spec': 'new requirement', 'note': 'supplement'}
    assert guard.run(args, call, rpc=ledger)['effect'] == 'unknown'
    assert guard.run(args, call, rpc=ledger)['effect'] == 'unknown'
    call.assert_called_once()


@pytest.mark.parametrize('action', ['files_put', 'submit'])
def test_oversize_rejected_before_admission(monkeypatch, tmp_path, action):
    monkeypatch.setenv('TEAMHARNESS_SHARED_DIR', str(tmp_path))
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'http://unused.invalid')
    monkeypatch.setattr(guard, '_file_limit', lambda: 64 << 20)
    directory = tmp_path / 'tasks/T/workspace'
    directory.mkdir(parents=True)
    with (directory / 'probe.bin').open('wb') as probe:
        probe.truncate((64 << 20) + 1)
    args = {'action': action, 'taskId': 'T'}
    args.update({'files': ['probe.bin']} if action == 'submit' else {'source': 'probe.bin'})
    call, rpc = Mock(), Mock()
    result = guard.run(args, call, rpc=rpc)
    assert not result['ok'] and result['effect'] == 'none'
    assert '64 MiB' in result['message']
    call.assert_not_called()
    rpc.assert_not_called()


def test_file_policy_is_authenticated_and_refreshes_before_admission(monkeypatch, tmp_path):
    from io import BytesIO
    monkeypatch.setenv('AGENTTEAMS_CONTROLLER_URL', 'https://controller.test')
    monkeypatch.setenv('AGENTTEAMS_AUTH_TOKEN', 'fixture')
    monkeypatch.setenv('TEAMHARNESS_SHARED_DIR', str(tmp_path))
    directory = tmp_path / 'tasks/T/workspace'
    directory.mkdir(parents=True)
    (directory / 'a').write_bytes(b'12345')
    args = {'action': 'files_put', 'taskId': 'T', 'source': 'a'}
    def policy(request, timeout):
        assert request.full_url == 'https://controller.test/api/v1/files/policy'
        assert request.get_header('Authorization') == 'Bearer fixture'
        return BytesIO(json.dumps({'maxBytes': limit}).encode())
    monkeypatch.setattr(guard.urllib.request, 'urlopen', policy)
    limit = 4
    call, rpc = Mock(), Mock()
    result = guard.run(args, call, rpc=rpc)
    assert result['effect'] == 'none' and '4 bytes' in result['message']
    rpc.assert_not_called()
    call.assert_not_called()
    limit = 5
    assert guard.fingerprints(args)['a'] == hashlib.sha256(b'12345').hexdigest()
    for code in (404, 503):
        error = guard.urllib.error.HTTPError('https://controller.test', code, 'fixture', {}, None)
        monkeypatch.setattr(guard.urllib.request, 'urlopen', Mock(side_effect=error))
        if code == 404:
            assert guard._file_limit() == 64 << 20
        else:
            assert guard.run(args, call, rpc=rpc)['effect'] == 'none'
            rpc.assert_not_called()


def test_remove_step_is_explicit_and_requires_a_removal_receipt(monkeypatch):
    import task_cli
    monkeypatch.setattr(task_cli.shutil, "which", lambda _: "/bin/agt")
    args = dict(action="amend", taskId="exec-123", note="duplicate", remove=True)
    argv, _ = task_cli.command(args)
    assert argv == ["/bin/agt", "task", "amend", "exec-123", "--note", "duplicate", "--remove"]
    for extra in ({"remove": "true"}, {"spec": "change"}, {"replacementNodes": []}, {"remove": False}):
        with pytest.raises(ValueError):
            task_cli.command({**args, **extra})
    result = dict(effect="committed", task=dict(id="exec-123", status="revision"))
    assert not guard.confirmed(args, result)
    assert guard.confirmed(args, {**result, "amendment": {"remove": True}})
