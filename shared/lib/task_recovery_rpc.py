"""JSON/stdin bridge for native Harnesses using the shared recovery contract."""
import json
import os
from pathlib import Path
import sys
import subprocess

from task_recovery import Recovery, RecoveryConflict, RecoveryUnavailable, enabled


def owned(recovery, identity, snapshot):
    task = recovery.current(identity['task_id'], identity['team_id'], snapshot=snapshot)
    execution = task.get('execution', {}) if task else {}
    if (execution.get('process_id') != recovery.process
            or execution.get('generation') != identity['generation']
            or execution.get('instance_id') != identity['instance_id']):
        raise RecoveryConflict('Task was cancelled, reassigned or replaced')
    return task


def native_reply_plan(checkpoint, request, bind):
    from worker_matrix_delivery import confirm_bound, plan_saved
    mode, pending = plan_saved(checkpoint, request['text'], request['sender'], request['device'])
    if pending is not None:
        committed = bind(pending)
        confirm_bound(committed["execution"], request["identity"], request["runtime"], pending)
    return {'mode': mode, 'reply_txn': checkpoint['reply_txn'], 'legacy': not checkpoint.get('reply_attempt')}


def canonical_receipts(admission, task_id):
    if admission.get('action') not in {'create', 'plan', 'submit', 'accept', 'reject', 'complete', 'rework'} or not admission.get('result'):
        return []
    try:
        process = subprocess.run([sys.executable, '/opt/agentteams/plugins/teamharness/mcp/common/task_native.py'],
            input=json.dumps({'operation': 'canonical_receipts', 'admission': admission, 'taskId': task_id}),
            capture_output=True, text=True, timeout=20, check=True)
        result = json.loads(process.stdout)
        if not isinstance(result.get('receipts'), list):
            raise ValueError('invalid canonical receipt projection')
        return result['receipts']
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        raise RecoveryUnavailable('Canonical receipt projection unavailable; do not enter normal inference') from error


def execute(request):
    if request.get('action') == 'task_run_id':
        from runtime_control import task_run_id
        return task_run_id(request['team_id'], request['task_id'], request['generation'])
    if request.get('action') == 'tool_policy':
        from task_operation import tool_policy
        return tool_policy(request.get('registration'))
    if request.get('action') == 'approval_mode':
        from runtime_control import approval_mode
        return approval_mode(request.get('config') or {})
    if request.get('action') == 'mcp_approval':
        from runtime_control import mcp_approval
        return mcp_approval(request.get('config') or {}, request['server_name'])
    if not enabled():
        raise RecoveryConflict('Worker process recovery is not configured')
    recovery = Recovery(device_delivery=request.get("device_delivery") is True)
    action = request['action']
    if not isinstance(action, str):
        raise ValueError('Recovery action must be a string')
    if action == 'recovery.scanned':
        from worker_handoff import recovery_scanned
        recovery_scanned()
        return True
    if action.startswith('session.'):
        from worker_sessions import WorkerSessions
        sessions = WorkerSessions(request['runtime'], recovery=recovery)
        if action == 'session.load':
            return sessions.load(request['work'])
        if action == 'session.usable':
            return sessions.usable(request['snapshot'], request.get('native_ref'), request.get('native_digest'))
        if action == 'session.remember':
            return sessions.remember(request['work'], request['snapshot'], request['identity'],
                                     request['native_ref'], request['native_digest'], request['expires_at'])
        raise ValueError('Unsupported session action')
    if action.startswith('matrix.'):
        from worker_matrix_state import WorkerMatrix
        matrix = WorkerMatrix(request['runtime'], recovery=recovery)
        if action == 'matrix.group.room':
            from group_matrix import _config
            return request['room_id'] == (_config().get("team") or {}).get("teamRoomId") and matrix.load().get("group_control_version") == 1
        if action == 'matrix.group.start':
            from group_matrix import GroupRun
            group = GroupRun.start(request['runtime'], request['room_id'], request['sender'], request['message_run'],
                                   task=request.get('task'), steer_media=request.get('steer_media') is True)
            return group.scope if group else None
        if action == 'matrix.group.task_stop':
            scope = request['scope']
            identity = scope['task']
            task = recovery.tools_current(identity, verification=True)
            if task.get('room_id') != scope['room'] or task.get('status') != 'in_progress':
                raise RecoveryConflict("The stopped execution is no longer current in this Task room")
            common = Path(os.getenv('AGENTTEAMS_PLUGIN_DIR', '/opt/agentteams/plugins/teamharness')) / 'mcp/common'
            sys.path.insert(0, str(common))
            from task_cli import run
            from task_receipt import task_receipt
            task_id = identity['task_id']
            result = run({'action': 'submit', 'taskId': task_id, 'team': identity['team_id'],
                          'status': 'BLOCKED', 'summary': 'An authorized operator stopped the current execution.'})
            return (task_receipt(result, task_id, 'submit') is not None
                    and result['task'].get('resultStatus') == 'BLOCKED')
        if action in {'matrix.group.poll', 'matrix.group.finish', 'matrix.group.close'}:
            from group_matrix import GroupRun
            group = GroupRun(request['runtime'], request['scope'], ledger=matrix)
            if action == 'matrix.group.poll':
                controls = group.poll()
                return {'scope': group.scope, 'controls': controls}
            if action == 'matrix.group.finish':
                group.settle(request['control'], request['status'], request.get('reason', ""))
                if group.results:
                    raise RecoveryUnavailable("Group control acknowledgement is pending")
            else:
                group.close(request['status'])
            return True
        if action == 'matrix.load':
            return matrix.load()
        if action == 'matrix.start':
            return matrix.start()
        if action == 'matrix.ingest':
            return matrix.ingest(request['snapshot'], request.get('consumer'), request['inputs'], request.get('rooms'))
        if action == 'matrix.accept':
            return matrix.accept(request['room_id'], request['event_id'], request['source'],
                                 request['intent'], task_id=request.get('task_id'))
        if action == 'matrix.consumer':
            return matrix.consumer(request['snapshot'], account=request['account'],
                                   device=request.get('device', ''), format=request['format'])
        if action == 'matrix.prepare':
            from worker_matrix_state import display_only_progress, matrix_event_key
            from leader_room_input import is_automatic_delegation_return
            from task_coordination import IgnoredNotification, notification
            room = request['room_id']
            result = []
            events = [item for item in request['events'] if not display_only_progress(item['input'])]
            keys = [matrix_event_key(room, item['event_id']) for item in events
                    if item['input']['type'] != 'com.agentteams.group_control']
            cached = matrix.read_batch(keys, enabled=True) if len(keys) > 1 else {}
            for item in events:
                event_id, source = item['event_id'], item['input']
                if source['type'] == 'com.agentteams.group_control':
                    prepared = matrix.prepare_group_input(room, request['account'], {**source, 'event_id': event_id})
                    if prepared:
                        result.append(prepared)
                    continue
                intent, task_id = item.get('intent'), None
                leader_intake = False
                key = matrix_event_key(room, event_id)
                previous = cached[key] if key in cached else matrix.input(key)
                if previous:
                    intent = previous['intent']
                elif is_automatic_delegation_return(room, source, request['account']):
                    continue
                elif source['content'].get('org.agentteams.coordination') is not None:
                    try:
                        packet = notification(source['content'], room, source['sender'], request['account'], event_id=event_id)
                    except IgnoredNotification:
                        continue
                    if not packet:
                        continue
                    meta = packet['meta']['teamharness_coordination']
                    if meta['kind'] == 'task_assigned':
                        intent, task_id = 'task_notification', meta['task_id']
                    else:
                        intent = 'message'
                elif item.get('leader_candidate'):
                    from leader_room_input import managed_leader_room_input
                    leader_intake = bool(managed_leader_room_input(room, source, request['account']))
                    if leader_intake:
                        intent = 'message'
                if intent:
                    options = {"leader_intake": True} if leader_intake else {}
                    if cached:
                        options["cached"] = cached
                    result.append(matrix.prepare_input(room, event_id, source, intent, task_id=task_id, **options))
            return result
        if action == 'matrix.sync':
            return matrix.sync(request['snapshot'], request['consumer'], request['next_batch'], request['timelines'])
        if action == 'matrix.sync.partial':
            return matrix.observe_sync(request['snapshot'], request['consumer'], request['timelines'])
        if action == 'matrix.pending':
            return matrix.pending({**request['snapshot'], 'input_batch': True})
        if action == 'matrix.inputs':
            keys = list(dict.fromkeys(request['keys']))
            rows = matrix.read_batch(keys, enabled=True)
            return {key: rows[key] if key in rows else matrix.input(key) for key in keys}
        if action == 'matrix.input':
            record = matrix.input(request['event_key'])
            if request.get('dispatch'):
                from worker_matrix_state import dispatch_input
                return dispatch_input(record)
            return record
        if action == 'matrix.backfill':
            return matrix.backfill(request['snapshot'], request['page'])
        if action == 'matrix.native.get':
            return matrix.native_input(request['event_key'])
        if action == 'matrix.native.ensure':
            key, expected = request['event_key'], request['expected']
            snapshot = matrix.native_input(key)
            source = snapshot['input']
            if (source['room_id'] != expected['room_id'] or source['event_id'] != expected['event_id']
                    or json.dumps(source['input'], sort_keys=True) != json.dumps(expected['input'], sort_keys=True)):
                raise RecoveryConflict('Matrix source changed during native persistence')
            ref, digest = request['native_ref'], request['native_digest']
            if not matrix.native_current(snapshot, ref, digest):
                matrix.native_committed(key, snapshot, ref, digest)
            return True
        if action == 'matrix.native.commit':
            return matrix.native_committed(request['event_key'], request['snapshot'], request['native_ref'], request['native_digest'])
        if action == 'matrix.native.current':
            return matrix.native_current(request['snapshot'], request.get('native_ref'), request.get('native_digest'))
        if action == 'matrix.leader_prompt':
            from leader_room_input import triage_prompt
            text = request['text']
            if request.get('runtime') == 'openhuman':
                text = ('For a room delegation use mcp_call_tool with server "teamharness", tool "message", '
                        'and arguments containing target, message, and replyToEventId. '
                        'Use your native task tool for formal Task operations.\n\n' + text)
            return triage_prompt(request['room_id'], request['event_id'], text)
        if action == 'matrix.message.leader_result':
            from leader_room_input import is_leader_intake, leader_result, quiet_leader_result
            identity = request['identity']
            row = matrix.input(identity['event_key'])
            if not row or not is_leader_intake(row):
                raise RecoveryConflict("Expected an admitted Leader input")
            text = request['text']
            if not request.get('saved'):
                text = leader_result(text)
            if not quiet_leader_result(text):
                return text
            if not request.get('saved'):
                matrix.message_save_reply(identity, "NO_REPLY")
            matrix.message_complete(identity)
            return None
        if action == 'matrix.message.get':
            return matrix.message(request['event_key'])
        if action == 'matrix.message.recovery_failed':
            matrix.message_recovery_failed(request['event_key'])
            return {}
        if action == 'matrix.message.claim':
            return matrix.message_claim(request['event_key'])
        if action == 'matrix.message.current':
            return matrix.message_current(request['identity'])
        if action == 'matrix.message.owned':
            return matrix._message_owned(request['identity'])
        if action == 'matrix.message.begin_tools':
            return matrix.message_begin_tools(request['identity'], request['calls'])
        if action == 'matrix.message.finish_tools':
            return matrix.message_finish_tools(request['identity'], request['operation_id'], request['results'])
        if action == 'matrix.message.plan_reply':
            identity = request['identity']
            entry = matrix._message_owned(identity)
            cp = entry['execution'].get('checkpoint') or {}
            return native_reply_plan(cp, request, lambda pending: matrix.message_checkpoint(identity, pending))
        if action == 'matrix.message.checkpoint':
            return matrix.message_checkpoint(request['identity'], request['checkpoint'], release=request.get('release', False))
        if action == 'matrix.message.save_reply':
            return matrix.message_save_reply(request['identity'], request['text'])
        if action == 'matrix.message.delivered':
            return matrix.message_delivered(request['identity'], request['event_id'])
        if action == 'matrix.message.cancel':
            return matrix.message_cancel(request['identity'])
        raise ValueError('Unsupported Matrix state action')
    if action == 'discover':
        return recovery.discover()
    if action == 'claim':
        claimed = recovery.claim(request['snapshot'], request['entry'])
        task = {**claimed['task'], 'team_id': request['entry']['team_id'], 'spec': claimed['spec']}
        return {**claimed, 'resume_text': Recovery.resume_text(task),
                'checkpoint_digest': Recovery.digest(task['execution'].get('checkpoint'))}
    identity = request['identity']
    snapshot = recovery.task_snapshot(identity['task_id'], identity['team_id'])
    task = owned(recovery, identity, snapshot)
    if action == 'admit_tools':
        from task_operation import admit
        task = recovery.tools_current(identity, snapshot=snapshot)
        admit(task['execution'].get('checkpoint'))
        receipts = []
        if task.get('task_plan_id'):
            canonical = recovery.request('POST', 'tasks/native-operations', {
                'mode': 'admit', 'arguments': {'action': 'get', 'taskId': identity['task_id'], 'team': identity['team_id']}})
            if canonical.get('mode') != 'admitted':
                raise RecoveryConflict('Canonical Task outcome requires authoritative verification; do not replay')
            receipts = canonical_receipts(canonical, identity['task_id'])
        return {'task': task, 'checkpoint_digest': Recovery.digest(task['execution'].get('checkpoint')), 'receipts': receipts}
    if action == 'begin_tools':
        return recovery.begin_tools(identity, request['calls'], snapshot=snapshot)
    if action == 'finish_tools':
        return recovery.finish_tools(identity, request['operation_id'], request['results'], snapshot=snapshot)
    if action == 'current':
        return {'task': task, 'checkpoint_digest': Recovery.digest(task['execution'].get('checkpoint'))}
    if action == 'plan_reply':
        cp = task['execution'].get('checkpoint') or {}
        return native_reply_plan(cp, request, lambda pending: recovery.checkpoint(
            identity['task_id'], identity['team_id'], pending,
            expected_identity=task['execution'], expected_digest=Recovery.digest(cp)))
    if action == 'prepare_reply':
        text = request['text']
        cp = task['execution'].get('checkpoint') or {}
        if not text and (task['status'] not in {'submitted', 'completed'} or not (task.get('result_path') or cp.get('result'))):
            raise RecoveryConflict('Native turn ended without a durable result')
        saved, text = recovery.prepare_reply(identity['task_id'], identity['team_id'], text,
                                             expected_generation=identity['generation'])
        return {'saved': saved, 'text': text}
    if action == 'delivered':
        return recovery.delivered(identity['task_id'], identity['team_id'], request['event_id'], task=task)
    if action == 'interrupted':
        return recovery.interrupted(identity['task_id'], identity['team_id'])
    raise ValueError('Unsupported recovery action')


def _response(data, *, matrix_only=False):
    try:
        request = json.loads(data)
        if matrix_only and not (isinstance(request, dict) and str(request.get('action')).startswith('matrix.')):
            raise ValueError('Expected Matrix action')
        return {'value': execute(request)}, 0
    except RecoveryConflict as error:
        return {'error': 'conflict', 'message': str(error)}, 3
    except RecoveryUnavailable as error:
        return {'error': 'unavailable', 'message': str(error)}, 4
    except (KeyError, TypeError, ValueError):
        return {'error': 'invalid_request'}, 2


def serve_matrix(source, output):
    # Each frame constructs fresh Recovery and WorkerMatrix objects. Only
    # imports and interpreter startup are shared between calls.
    from contextlib import redirect_stdout
    for line in source:
        with redirect_stdout(sys.stderr):
            result, _ = _response(line, matrix_only=True)
        print(json.dumps(result), file=output, flush=True)


if __name__ == '__main__':
    if sys.argv[1:] == ['--matrix-stream']:
        serve_matrix(sys.stdin, sys.stdout)
    else:
        result, code = _response(sys.stdin.read())
        print(json.dumps(result))
        sys.exit(code)
