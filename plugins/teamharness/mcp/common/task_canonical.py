"""Controller-backed fence for canonical CLI effects, shared by every Harness.

The ledger is separate from generic execution operations, so it never blocks a
canonical submit's own transaction. Absence of a visible change is not proof
that an ambiguous request had no effect.
"""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import urllib.request
import urllib.error

if __package__:
    from . import task_receipt as receipts
else:
    import task_receipt as receipts

_MUTATIONS = frozenset({'create', 'plan', 'begin', 'submit', 'accept', 'reject', 'complete', 'cancel', 'force_finish', 'amend', 'rework', 'files_put'})


def _token():
    token = os.getenv('AGENTTEAMS_AUTH_TOKEN') or Path(
        os.getenv('AGENTTEAMS_AUTH_TOKEN_FILE') or '/var/run/secrets/agentteams/token').read_text().strip()
    return token


def request(payload):
    token = _token()
    target = os.environ['AGENTTEAMS_CONTROLLER_URL'].rstrip('/') + '/api/v1/tasks/native-operations'
    req = urllib.request.Request(target, data=json.dumps(payload).encode(), method='POST',
        headers={'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json',
                 'X-AgentTeams-Process-ID': os.getenv('AGENTTEAMS_PROCESS_ID', '')})
    try:
        with urllib.request.urlopen(req, timeout=2 if payload.get('optionalIntermediate') else 15) as response:
            result = json.load(response)
    except urllib.error.HTTPError as error:
        # Only this Controller's explicit pre-ledger rejection is correctable.
        # A status code alone says nothing about an earlier durable operation; the
        # mode gate is not needed because the effect/error tuple below is the
        # authoritative marker that nothing was durably applied (plan included).
        if error.code in {403, 409}:
            result = json.load(error)
            if (isinstance(result, dict) and result.get('ok') is False
                    and result.get('effect') == 'none'
                    and result.get('error') in {'invalid_task_handoff', 'invalid_task_plan_assignee', 'invalid_task_target', 'repeated_task_request'}):
                return result
        raise
    if not isinstance(result, dict):
        raise ValueError('invalid canonical operation ledger response')
    return result


def _failure(authority=None, *, action=None, stage=None, http_status=None):
    message = ("Outcome unconfirmed. Check the saved receipt with task get or the original request record. "
               "Use an existing receipt if present. Retry only after confirming no effect.")
    if action in {'amend', 'rework'}:
        message = ("Dispatch is unconfirmed. Check task get once for the saved change. "
                   "If still unconfirmed, stop and report the blocker in the task room. "
                   "Do not issue another mutation or bypass the task tool.")
    if action == 'plan':
        message = ("Check the original main task with task get. If planId or saved nodes exist, use that plan. "
                   "If it is still planned with no planId and no nodes, correct the arguments and retry plan "
                   "on the same taskId. If verification fails, report the uncertainty.")
    result = {'ok': False, 'effect': 'unknown', 'error': 'canonical_operation_requires_verification',
              'message': message}
    if authority is not None:
        result['authority'] = authority
    if stage is not None:
        result['failureStage'] = stage
    if type(http_status) is int and 400 <= http_status <= 599:
        result['httpStatus'] = http_status
    return result


def receipt(arguments, result):
    action, task = arguments.get('action'), arguments.get('taskId')
    if action == 'create':
        return receipts.creation_receipt(result, (arguments.get('_nativeSource') or {}).get('eventId'))
    if action == 'plan':
        return receipts.planning_receipt(result, task)
    if action in {'accept', 'reject'}:
        return receipts.review_receipt(result, task, arguments.get('submissionId'), action)
    return receipts.task_receipt(result, task, action)


def confirmed(arguments, result):
    if not isinstance(result, dict) or result.get('ok') is False:
        return False
    if arguments['action'] == 'create':
        source = arguments.get('_nativeSource') or {}
        if source and receipts.refresh_creation_inputs(result, [source], source.get('eventId')):
            return True  # Successful API control result explicitly registered no Task.
    if arguments['action'] in {'create', 'plan', 'submit', 'accept', 'reject', 'complete', 'force_finish', 'rework'}:
        return receipt(arguments, result) is not None
    task = result.get('task') or {}
    if arguments['action'] == 'begin':
        return task.get('id') == arguments.get('taskId') and task.get('status') == 'in_progress'
    if arguments['action'] == 'amend':
        if 'title' in arguments:
            return (result.get('effect') == 'committed' and task.get('id') == arguments.get('taskId')
                    and task.get('title') == arguments['title'])
        if arguments.get('resolvedBy'):
            resolution = result.get('amendment') or {}
            return (task.get('status') in ('blocked', 'revision') and result.get('effect') == 'committed'
                    and task.get('id') == arguments.get('taskId') and bool(resolution.get('id'))
                    and resolution.get('resolvedBy') == arguments['resolvedBy'])
        if task.get('status') == 'blocked':
            resolution = result.get('amendment') or {}
            return (result.get('effect') == 'committed' and task.get('id') == arguments.get('taskId')
                    and bool(resolution.get('id')) and arguments.get('remove') is True and resolution.get('remove') is True)
        if arguments.get('remove') is True:
            return (result.get('effect') == 'committed' and task.get('id') == arguments.get('taskId')
                    and task.get('status') == 'revision' and (result.get('amendment') or {}).get('remove') is True)
        return (result.get('effect') == 'committed' and task.get('id') == arguments.get('taskId')
                and (task.get('spec') == arguments.get('spec') or
                     bool(arguments.get('replacementNodes') and result.get('correctionId'))))
    if arguments['action'] == 'cancel':
        return task.get('id') == arguments.get('taskId') and task.get('status') == 'cancelled'
    return arguments['action'] == 'files_put' and bool(result.get('artifactId')) and bool(result.get('version'))


def _file_limit(timeout=10):
    """Only a missing endpoint identifies a legacy Controller."""
    url = os.environ['AGENTTEAMS_CONTROLLER_URL'].rstrip('/') + '/api/v1/files/policy'
    req = urllib.request.Request(url, headers={'Authorization': 'Bearer ' + _token()})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            policy = json.load(response)
    except urllib.error.HTTPError as error:
        if error.code == 404:
            return 64 << 20
        raise
    limit = policy.get('maxBytes') if isinstance(policy, dict) else None
    if type(limit) is not int or limit < 1:
        raise ValueError('invalid file policy')
    return limit


def _optional_intermediate(arguments):
    return (arguments.get('action') == 'files_put' and arguments.get('kind') == 'intermediate'
            and arguments.get('optional') is True)


def fingerprints(arguments):
    names = arguments.get('files', []) if arguments.get('action') == 'submit' else [arguments['source']] if arguments.get('action') == 'files_put' else []
    if not names:
        return {}
    root = Path(os.environ.get('TEAMHARNESS_SHARED_DIR') or os.environ['AGENTTEAMS_SHARED_DIR']).resolve() / 'tasks' / arguments['taskId'] / 'workspace'
    limit = _file_limit(timeout=2) if _optional_intermediate(arguments) else _file_limit()
    label = f'{limit >> 20} MiB' if limit % (1 << 20) == 0 else f'{limit} bytes'
    found = {}
    for name in names:
        target = (root / name).resolve()
        if Path(name).is_absolute() or '..' in Path(name).parts or not target.is_relative_to(root):
            raise ValueError('output escapes prepared Task directory')
        if not target.is_file():
            raise ValueError('task output must be a regular file')
        digest = hashlib.sha256()
        with target.open('rb') as source:
            size = os.fstat(source.fileno()).st_size
            if size > limit:
                raise ValueError(f'{name} is {size} bytes, exceeding the {label} task file limit')
            total = 0
            for chunk in iter(lambda: source.read(1024 * 1024), b''):
                total += len(chunk)
                if total > limit:
                    raise ValueError(f'task file exceeds {label}')
                digest.update(chunk)
        found[name] = digest.hexdigest()
    return found


def run(arguments, call, *, validate=None, rpc=None):
    if arguments.get('action') not in _MUTATIONS or not os.getenv('AGENTTEAMS_CONTROLLER_URL'):
        return call(arguments)
    # Known pre-validation failures happen before any durable start or CLI.
    try:
        if validate:
            validate(arguments)
        content = fingerprints(arguments)
    except (OSError, ValueError, KeyError) as error:
        return {'ok': False, 'effect': 'none', 'error': 'invalid_task_arguments', 'message': f'{error}. No change was made. Correct the arguments and retry the same operation.'}
    rpc = rpc or request
    payload = {'arguments': arguments, 'contentFingerprints': content}
    if _optional_intermediate(arguments):
        payload['optionalIntermediate'] = True
    try:
        admission = rpc(dict(payload, mode='begin'))
    except (OSError, ValueError) as error:
        return _failure(action=arguments['action'], stage='begin', http_status=getattr(error, 'code', None))
    if admission.get('effect') == 'none' and admission.get('ok') is False:
        return admission
    if admission.get('mode') == 'recovered':
        result = admission.get('result')
        return result if confirmed(arguments, result) else _failure(action=arguments['action'])
    if admission.get('mode') != 'execute' or not admission.get('operationId'):
        return _failure(admission.get('authority'), action=arguments['action'])
    payload['operationId'] = admission['operationId']
    stage, http_status = 'cli', None
    try:
        result = call(arguments)
        if confirmed(arguments, result):
            stage = 'finish'
            saved = rpc(dict(payload, mode='finish', result=result))
            if saved.get('mode') == 'verified':
                return result
        elif isinstance(result, dict) and result.get('ok') is False:
            http_status = result.get('httpStatus')
        else:
            stage = 'receipt'
    except (OSError, ValueError) as error:
        http_status = getattr(error, 'code', None)
    # A failed marker write cannot authorize replay: the earlier start remains.
    try:
        rpc(dict(payload, mode='unknown'))
    except (OSError, ValueError):
        pass
    return _failure(action=arguments['action'], stage=stage, http_status=http_status)


def admit(context, *, rpc=None):
    if not os.getenv('AGENTTEAMS_CONTROLLER_URL'):
        return {'ok': True, 'receipts': []}
    rpc = rpc or request
    requests = []
    if context.get('role') in {'manager', 'leader', 'team_leader'}:
        requests.extend({'action': 'create', '_nativeSource': {key: source[key] for key in ('eventId', 'roomId', 'userId')}}
                        for source in context.get('sources') or [])
    ids = [context.get('execution'), context.get('completion'), *(context.get('planning') or [])]
    review = context.get('review')
    if isinstance(review, (list, tuple)) and review:
        ids.append(review[0])
    prepared = context.get('context') or {}
    team = context.get('team') or prepared.get('team') or (prepared.get('task') or {}).get('team')
    requests.extend(dict({'action': 'get', 'taskId': identity}, **({'team': team} if team else {}))
                    for identity in dict.fromkeys(identity for identity in ids if identity))
    facts = []
    for arguments in requests:
        try:
            admission = rpc({'mode': 'admit', 'arguments': arguments})
        except (OSError, ValueError):
            return _failure()
        if admission.get('mode') == 'verify':
            # The fence ledger holds a prior operation for this scope that
            # never reached verified state; the controller refuses a fresh
            # execute slot until its effect is confirmed. Admitting the
            # session keeps the conversation alive instead of killing it
            # (: the fatal path turned one unknown outcome into
            # an unbounded Matrix redelivery loop). run() re-checks begin
            # before any CLI call and returns the same authority refusal,
            # so the unverified mutation cannot be replayed from here.
            identity = arguments.get('taskId') or (arguments.get('_nativeSource') or {}).get('eventId') or 'unknown'
            facts.append({'receiptId': f"fence-verify-{arguments.get('action')}-{identity}",
                          'fact': (f"Task fence: a prior '{arguments.get('action')}' operation for "
                                   f"'{identity}' is not yet verified; re-execution is blocked until its "
                                   f"effect is confirmed (controller fence mode='verify').")})
            continue
        if admission.get('mode') != 'admitted':
            return _failure(admission.get('authority'), action=arguments['action'])
        facts.extend(admission_receipts(admission, arguments.get('taskId')))
    return {'ok': True, 'receipts': facts}


def admission_receipts(admission, task_id=None):
    if not isinstance(admission, dict) or not admission.get('result'):
        return []
    original = {'action': admission.get('action'), 'taskId': task_id,
                'submissionId': admission.get('submissionId'),
                '_nativeSource': {'eventId': admission.get('sourceEventId')}}
    saved = receipt(original, admission['result'])
    return [{'receiptId': saved[0], 'fact': saved[1]}] if saved else []
