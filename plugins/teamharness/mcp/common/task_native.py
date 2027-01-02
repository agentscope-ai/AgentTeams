"""JSON-only native SDK bridge to the shared Task CLI and receipt validators.

Native bindings supply trusted context separately from model arguments. They
persist refreshed Human inputs and delivery acknowledgements in their own SDK.
"""
from __future__ import annotations

import json
import asyncio
import copy
import os
from pathlib import Path
import re
import sys
import time
import urllib.request
from urllib.parse import quote

if __package__:
    from . import task_handoff_context, phase_recovery, task_cli, task_context, task_roster, task_receipt as receipts
else:
    import task_handoff_context
    import task_cli
    import task_context
    import task_receipt as receipts
    import phase_recovery
    import task_roster


def controller_json(route, *, timeout=10):
    """Use operator-provided public API configuration, never model routing."""
    token = os.getenv("AGENTTEAMS_AUTH_TOKEN", "").strip()
    if not token:
        token = Path(os.getenv("AGENTTEAMS_AUTH_TOKEN_FILE") or "/var/run/secrets/agentteams/token").read_text().strip()
    url = os.environ["AGENTTEAMS_CONTROLLER_URL"].rstrip("/") + "/api/v1/" + route
    request = urllib.request.Request(url, headers={"Authorization": "Bearer " + token})
    with urllib.request.urlopen(request, timeout=timeout) as response:
        return json.load(response)


def dispatched_receipts(result, actor, get_json, *, wait_for_send=False):
    """Confirm actual Matrix sends for the authenticated outgoing Task events."""
    task = result["task"]
    notices = [(item["eventId"], item["taskId"], "task_assigned")
               for item in result.get("assignments", []) if item.get("status") == "queued" and item.get("eventId")]
    notice = result.get("notification") or {}
    if notice.get("status") == "queued" and notice.get("eventId"):
        notices.append((notice["eventId"], task["id"], "task_submitted"))
    confirmed = []
    # One dispatcher interval for the whole batch; never wait for downstream execution.
    deadline = time.monotonic() + 2.25 if wait_for_send else 0
    for event, identity, kind in notices:
        while True:
            try:
                saved = get_json("coordination/events/" + event)
            except (OSError, ValueError):
                saved = {}  # The canonical fact remains queued, not sent.
            # A receiver retry has its own wake ID. The sender reports the
            # original public handoff, including while the receiver is restarting.
            previous = saved.get("previous_native_ids") or []
            native = previous[0] if previous else saved.get("native_id", "")
            scope_matches = (saved.get("task_id") == identity and saved.get("kind") == kind)
            if kind == "task_submitted" and saved.get("kind") == "main_task_ready":
                scope_matches = saved.get("main_task_id") == task.get("mainTaskId")
            if saved.get("event_id") != event or saved.get("actor") != actor or not scope_matches:
                break
            if isinstance(native, str) and native.startswith("matrix:$"):
                break
            if time.monotonic() >= deadline:
                break
            time.sleep(0.15)
        if (saved.get("event_id") != event or saved.get("actor") != actor or not scope_matches
                or not isinstance(native, str) or not native.startswith("matrix:$")):
            continue
        confirmed.append({"receiptId": json.dumps(["dispatch", event, native], separators=(",", ":")),
                          "fact": "[Task handoff receipt]\n" + json.dumps({
                              "taskId": task["id"], "submissionId": task["submissionId"],
                              "downstreamTaskId": saved.get("task_id") or saved.get("main_task_id"),
                              "recipient": saved["recipient"], "roomId": saved["room_id"],
                              "eventId": event, "matrixEventId": native[7:], "status": "sent"},
                              ensure_ascii=False, separators=(",", ":")) + "\nAlready notified. No action or further reasoning is needed."})
    return confirmed


def native_role(value):
    role = {"team_leader": "leader", "standalone": "worker"}.get(value, value)
    if role not in {"manager", "leader", "worker", "remote-member"}:
        raise ValueError("native runtime role required")
    return role


def model_result(outcome):
    """Keep native terminal facts, without another copy of the Task snapshot."""
    if not outcome.get("phaseComplete"):
        result = task_context.model_context(outcome.get("result", outcome))
        return {**result, **{key: outcome[key] for key in ("receiptId", "fact", "extraReceipts") if key in outcome}}
    task = (outcome.get("result") or {}).get("task") or {}
    return {"phaseComplete": True,
            "task": {key: task[key] for key in ("id", "kind", "status", "submissionId", "completionId", "planId") if key in task},
            **{key: outcome["result"][key] for key in ("sourceEventId",) if key in (outcome.get("result") or {})},
            **{key: outcome[key] for key in ("receiptId", "fact", "extraReceipts") if key in outcome}}


def terminal_display(action, arguments, result):
    """Business presentation is separate from durable control facts."""
    task = result.get("task") or {}
    if action == "create" and task.get("roomId"):
        # Older controllers return a receipt without presentation text.
        return result.get("displayText") or "已受理「" + task.get("title", task["id"]) + "」，接下来在任务房间规划和执行。"
    if action == "rework":
        return "已发起返工，相关步骤将按依赖顺序重新执行。"
    if action == "force_finish":
        return task["summary"]
    if action == "complete":
        return arguments.get("report") or task.get("report") or result.get("report")
    if action == "submit":
        candidate = task.get("candidate") or {}
        summary = candidate.get("summary")
        if candidate.get("id") == task.get("submissionId") and isinstance(summary, str) and summary.strip():
            return summary.strip()


def _require_persist_admin(context, identity, get):
    room = _source_room(context)
    sources = context.get("sources") or []
    if not room or not identity or not sources:
        raise ValueError("Persist requires a current Task room input")
    binding = get("tasks/room-context?roomId=" + quote(room, safe=""))
    if binding.get("taskId") != identity or not binding.get("teamId"):
        raise ValueError("Persist requires the current room's main Task")
    team = task_roster._leader_resource_name(binding["teamId"])
    admin = get("teams/" + quote(team, safe="")).get("admin") or {}
    user = admin.get("matrixUserID") or admin.get("matrixUserId")
    actor = context.get("actor") or os.getenv("AGENTTEAMS_MATRIX_USER_ID", "")
    if not user and admin.get("name") and actor.startswith("@") and ":" in actor:
        user = "@" + admin["name"] + ":" + actor.split(":", 1)[1]
    if not user or not all(source.get("userId") == user and source.get("roomId") == room
                           and source.get("eventId") for source in sources):
        raise ValueError("Persist requires Team Admin input")


def _source_room(context):
    if context.get("sourceRoom"):
        return context["sourceRoom"]
    rooms = {source.get("roomId") for source in context.get("sources") or []}
    return rooms.pop() if len(rooms) == 1 else None


def _resume_leader_decision(context, arguments, call):
    """A room follow-up has no notification scope. Revalidate before any write."""
    room = _source_room(context)
    identity = arguments.get("taskId")
    if not room or not identity or any(context.get(k) for k in ("planning", "execution", "review", "completion")):
        return context
    lookup = {"action": "get", "taskId": identity}
    if arguments.get("team"):
        lookup["team"] = arguments["team"]
    result = call(lookup)
    if result.get("ok") is False:
        raise NativeTaskValidationError(result.get("message") or "Could not refresh the Task for review")
    task = result.get("task") or {}
    if task.get("id") != identity or task.get("roomId") != room:
        raise NativeTaskValidationError("Leader decisions require the current Task room")
    try:
        if arguments["action"] == "plan":
            if task.get("kind") != "main" or task.get("status") != "planned" or task.get("planId"):
                raise ValueError("Only an unplanned main Task can receive its first plan in this room")
            prepared = {"planning": [identity]}
        elif arguments["action"] == "complete":
            prepared = task_context.prepare("main_task_ready", {"main_task_id": identity}, result)
        else:
            if task.get("kind") != "execution" or not task.get("mainTaskId"):
                raise ValueError("review requires an execution in this Task room")
            if task.get("status") == "blocked" and arguments["action"] == "reject" and arguments.get("replacementSpec"):
                prepared = {"review": [identity, task.get("submissionId")]}
            else:
                prepared = task_context.prepare("task_submitted", {
                    "task_id": identity, "main_task_id": task["mainTaskId"],
                    "submission_id": arguments.get("submissionId"),
                }, result)
    except ValueError as error:
        raise NativeTaskValidationError(str(error)) from error
    return {**context, **prepared}


def _invoke(payload, *, call=None, get_json=None, notify=None):
    """Execute one bound operation without process-global context mutation."""
    if not isinstance(payload, dict):
        raise ValueError("native bridge request must be an object")
    call = call or task_cli.run
    operation = payload.get("operation")
    if operation == "confirmed_handoffs":
        verified = lambda result, actor: dispatched_receipts(result, actor, get_json or controller_json)
        return {"items": list(task_handoff_context.pending(verified, payload["runtime"]))}
    if operation == "canonical_receipts":
        if __package__:
            from . import task_canonical
        else:
            import task_canonical
        return {'receipts': task_canonical.admission_receipts(payload.get('admission'), payload.get('taskId'))}
    if operation == "canonical_admit":
        if __package__:
            from . import task_canonical
        else:
            import task_canonical
        return task_canonical.admit(payload.get("context") or {})
    if operation == "roster":
        return task_roster.roster(native_role(payload.get("role")), get_json or controller_json, payload.get("team"))
    if operation == "admit_event":
        event, native, action = payload.get("eventId"), payload.get("nativeEventId"), payload.get("action", "begin")
        if (not isinstance(event, str) or not re.fullmatch(r"[0-9a-f]{32}", event)
                or not isinstance(native, str) or not native or action not in {"begin", "retry"}):
            raise ValueError("verified notification and native delivery identity required")
        return asyncio.run((notify or phase_recovery.notify)(event, native, action))
    if operation == "sources":
        meta = payload.get("meta")
        if not isinstance(meta, dict):
            raise ValueError("trusted native source metadata required")
        return receipts.creation_sources(meta)
    if operation == "schema":
        role = native_role(payload.get("role"))
        result = task_cli.schema(role)
        if role == "leader" and payload.get("includeFunctionViews"):
            if __package__:
                from . import task_groups
            else:
                import task_groups
            result["functionViews"] = task_groups.functions(vars(task_cli))
        if payload.get("includeInstructions"):
            skill = Path(__file__).resolve().parents[2] / "skills/team/task-management/SKILL.md"
            text = skill.read_text(encoding="utf-8")
            if role in {"worker", "remote-member"}:
                result["workerInstructions"] = task_cli.worker_instructions(text)
            else:
                result["roleInstructions"] = task_cli.role_instructions(text, role)
        return result
    if operation == "model_context":
        if not isinstance(payload.get("context"), dict):
            raise ValueError("prepared Task context required")
        return task_context.model_context(payload["context"])
    if operation == "model_result":
        return model_result(payload["outcome"])
    if operation == "room_context":
        room = payload.get("room")
        if not isinstance(room, str) or not room.startswith("!"):
            raise ValueError("native Matrix room required")
        binding = (get_json or controller_json)("tasks/room-context?roomId=" + quote(room, safe=""))
        if not binding.get("taskId"):
            return {}
        result = call({"action": "get", "taskId": binding["taskId"]})
        if (result.get("ok") is False and result.get("httpStatus") == 503
                and binding.get("teamId") and not binding.get("executionTaskId")):
            # Keep the trusted room binding usable even when a child snapshot is
            # unavailable. Never turn it into prepared acceptance evidence.
            return {"context": {"task": {"id": binding["taskId"], "team": binding["teamId"], "roomId": room}},
                    "fact": "Task evidence is unavailable. Inspect the current state before deciding how to proceed."}
        if result.get("ok") is False or (result.get("task") or {}).get("roomId") != room:
            raise ValueError("Task room context unavailable")
        if binding.get("executionTaskId"):
            assigned = call({"action": "get", "taskId": binding["executionTaskId"]})
            if assigned.get("ok") is False or (assigned.get("task") or {}).get("roomId") != room:
                raise ValueError("Assigned execution context unavailable")
            execution = assigned["task"]
            if execution.get("kind") != "execution" or execution.get("mainTaskId") != binding["taskId"]:
                raise ValueError("Assigned execution context unavailable")
            # The binding is selected by Core for this caller, never by the
            # model. Prepare the same idempotent begin context before file tools,
            # rather than waiting until a later submit to discover its paths.
            prepared = task_context.prepare_event({
                "kind": "task_assigned", "task_id": binding["executionTaskId"],
                "main_task_id": binding["taskId"],
                "delivery_id": execution.get("assignmentId"),
            }, call)
            if prepared.get("ok") is False:
                raise ValueError("Assigned execution preparation unavailable")
            if prepared["context"]["task"].get("roomId") != room:
                raise ValueError("Assigned execution context unavailable")
            prepared["context"].update(mainTask=result["task"], currentExecution=execution)
            prepared["fact"] += "This continuation is in the current Task room. Use Task state, not Matrix chat history."
            return json.loads(json.dumps(prepared, default=str))
        return {"context": dict(result, _roomContinuation=True), "fact": "This is the current Task room. "
                "For feedback on existing work, including a new failing path, identify the responsible producer. "
                "Use get for its evidence and requirements. Rework its accepted taskId and submissionId with spec "
                "and note. Dependent QA, review and publication rerun automatically. Reject a pending defect or "
                "amend unfinished requirements. reworkDownstream counts dependent steps, affectedActive lists live ones. "
                "Reuse the latest matching producer. If concurrent work would be disrupted, wait for its receipt. "
                "Append only genuinely new deliverables with explicit minimal acceptedInputIds ([] if independent). "
                "Use the current specification, "
                "execution index and submission IDs below. This snapshot is context, not a new assignment "
                "or permission to repeat completed work. Do not reconstruct Task requirements from Matrix chat history."}
    if operation == "prepare_event":
        # Paths and tuples remain native in prepare(); JSON is this bridge's IO.
        prepared = task_context.prepare_event(payload.get("event"), call)
        read = task_cli.preview_text if call is task_cli.run else call
        return json.loads(json.dumps(task_context.with_ready_evidence(prepared, read), default=str))
    if operation == "delivery_context":
        room, middle = payload.get("room"), payload.get("middle")
        input_text = payload.get("inputText", "")
        if (not isinstance(room, str) or not room.startswith("!") or not isinstance(middle, dict)
                or not isinstance(input_text, str)):
            raise ValueError("native room and persisted delivery context required")
        facts, acknowledgements = receipts.delivery_context(middle, room, get_json or controller_json, input_text=input_text)
        return {"facts": facts, "acknowledgements": acknowledgements}
    if operation == "ack_delivery_context":
        middle, acknowledgements = payload.get("middle"), payload.get("acknowledgements")
        if (not isinstance(middle, dict) or not isinstance(acknowledgements, dict)
                or any(not isinstance(key, str) or not key or not isinstance(room, str) or not room.startswith("!")
                       for key, room in acknowledgements.items())):
            raise ValueError("persisted native context and exact delivery acknowledgements required")
        updated = copy.deepcopy(middle)
        receipts.ack_delivery_context(updated, acknowledgements)
        return updated
    if operation != "task":
        raise ValueError("unknown native bridge operation")
    arguments, context = payload.get("arguments"), payload.get("context")
    if not isinstance(arguments, dict) or not isinstance(context, dict):
        raise ValueError("model arguments and trusted native context required")
    if "_nativeSource" in arguments or "_nativeRunId" in arguments:
        raise ValueError("model arguments cannot supply native source or run identity")
    arguments = dict(arguments)
    if payload.get("functionName"):
        if native_role(context.get("role")) != "leader":
            raise ValueError("Unknown function for this role")
        if __package__:
            from . import task_groups
        else:
            import task_groups
        arguments = task_groups.canonical(payload["functionName"], arguments)
    action, identity = arguments.get("action"), arguments.get("taskId")
    allowed = task_cli.role_actions(native_role(context.get("role")))
    if action not in allowed:
        raise ValueError("task action unavailable to this runtime role")
    if action == "persist":
        turn = context.get("persistTurn")
        if turn:
            if arguments.get("mode") not in ("off", "wait_for_pr_change") or identity != turn.get("taskId") or not turn.get("generation"):
                raise ValueError("a scheduled turn can only stop its own goal")
            if arguments.get("mode") == "wait_for_pr_change":
                watch = (context.get("context") or {}).get("persist") or {}
                snapshot = watch.get("pullRequests") or {}
                if (watch.get("generation") != turn["generation"] or not watch.get("delivery")
                        or snapshot.get("delivery") != watch["delivery"] or snapshot.get("complete") is not True):
                    raise ValueError("current PR snapshot required")
                arguments["delivery"] = watch["delivery"]
                arguments.setdefault("prReport", "quiet")
            arguments["generation"] = turn["generation"]
        else:
            if arguments.get("mode") == "wait_for_pr_change":
                raise ValueError("scheduled PR review required")
            _require_persist_admin(context, identity, get_json or controller_json)
    # A review's file name refers to the exact submitted version, even if
    # a newer file has since replaced the task-local name.
    if action == "files_read" and context.get("review") and arguments.get("name"):
        reviewed, submission = context["review"]
        if identity == reviewed:
            task = context.get("context") or {}
            candidate = task.get("candidate") or {}
            if (task.get("id") != reviewed or task.get("submissionId") != submission
                    or not submission or candidate.get("id") != submission):
                raise ValueError("review does not match this submission")
            refs = [*(candidate.get("artifacts") or []), candidate.get("reportFile") or {}]
            matches = [ref for ref in refs if ref.get("name") == arguments["name"]]
            if len(matches) > 1:
                raise ValueError("ambiguous review file name; use artifactId and version")
            if matches:
                for field in ("artifactId", "version"):
                    exact = matches[0].get(field)
                    if not exact or arguments.get(field, exact) != exact:
                        raise ValueError("review file reference does not match the submitted version")
                    arguments[field] = exact
    if action == "files_read" and context.get("completion") and identity in (None, "", context["completion"]) and arguments.get("artifactId"):
        owners = set()
        for child in context.get("context", {}).get("acceptedResults", []):
            candidate = child.get("candidate") or {}
            refs = [*(candidate.get("artifacts") or []), candidate.get("reportFile") or {}]
            if any(ref.get("artifactId") == arguments["artifactId"] for ref in refs):
                owners.add(child["id"])
        if len(owners) == 1:
            arguments["taskId"] = owners.pop()
    if action in {"plan", "complete", "accept", "reject"}:
        context = _resume_leader_decision(context, arguments, call)
    review = context.get("review")
    if action in {"begin", "submit"} and not context.get("execution") and context.get("sourceRoom") and identity:
        snapshot = call({"action": "get", "taskId": identity}).get("task") or {}
        if snapshot.get("roomId") != context["sourceRoom"] or snapshot.get("kind") != "execution":
            raise ValueError("task continuation must belong to the current room")
        prepared = task_context.prepare_event({
            "kind": "task_assigned", "task_id": identity,
            "main_task_id": snapshot.get("mainTaskId", ""),
            "delivery_id": snapshot.get("assignmentId"),
        }, call)
        if prepared.get("ok") is False:
            return {"result": prepared["result"], "phaseComplete": False}
        context.update(prepared)
    if action in {"begin", "submit"} and (not context.get("execution") or identity != context["execution"]):
        raise ValueError("task operation does not match the current execution")
    if action == "plan" and identity not in (context.get("planning") or []):
        raise ValueError("task plan does not match the admitted handoff")
    if action == "plan" and context.get("runId"):
        overview = arguments.get("overview")
        if not isinstance(overview, str) or not overview.strip():
            raise ValueError("plan requires overview: summarize the goal, acceptance criteria, responsibilities and final files before dispatch")
    if action == "complete" and (not context.get("completion") or identity != context["completion"]):
        raise ValueError("task completion does not match the accepted main task")
    if action == "complete" and "artifacts" not in arguments:
        accepted = (context.get("context") or {}).get("acceptedResults") or []
        if any((child.get("candidate") or {}).get("artifacts") for child in accepted):
            raise NativeTaskValidationError(
                "No files selected. Completion sends only your report unless you select files. "
                "Check the original request and retry complete with artifacts containing the exact "
                "requested artifactId values from nodes[].artifacts. For report-only delivery "
                "explicitly pass artifacts: []. Never include internal evidence by default."
            )
    if action == "rework":
        if context.get("completion"):
            candidates = (context.get("context") or {}).get("acceptedResults", [])
            matches = [child for child in candidates if child.get("mainTaskId") == context["completion"]]
        elif identity and (turn := context.get("persistTurn")):
            main = call({"action": "get", "taskId": turn["taskId"], **({"team": arguments["team"]} if arguments.get("team") else {})}).get("task") or {}
            watch = main.get("persist") or {}
            matches = []
            if (main.get("kind") == "main" and main.get("id") == turn["taskId"]
                    and watch.get("generation") and watch["generation"] == turn.get("generation")
                    and watch.get("delivery") == ((context.get("context") or {}).get("persist") or {}).get("delivery")
                    and watch.get("delivery") and watch.get("state") not in {"expired", "budget_reached", "usage_unavailable"}):
                matches = [row for row in main.get("acceptedResults") or [] if row.get("mainTaskId") == main["id"]]
        elif identity and (room := _source_room(context)):
            child = call({"action": "get", "taskId": identity, **({"team": arguments["team"]} if arguments.get("team") else {})}).get("task") or {}
            matches = [child] if child.get("kind") == "execution" and child.get("roomId") == room else []
            # In the Leader's own inbox there is no prepared Task. Resolve the
            # active accepted result from the parent, never from chat history.
            if (not matches and context.get("role") in {"leader", "team_leader"}
                    and context.get("sourceRoom") == room == os.getenv("AGENTTEAMS_WORKER_ROOM_ID")
                    and not any(context.get(k) for k in ("planning", "review", "execution"))
                    and child.get("kind") == "execution" and child.get("id") == identity
                    and child.get("team") and child.get("mainTaskId")
                    and child.get("status") == "completed" and arguments.get("submissionId")
                    and child.get("submissionId") == arguments["submissionId"]):
                main = call({"action": "get", "taskId": child["mainTaskId"], "team": child["team"]}).get("task") or {}
                if (main.get("kind") == "main" and main.get("id") == child["mainTaskId"]
                        and main.get("team") == child["team"] and main.get("roomId")
                        and main["roomId"] == child.get("roomId")):
                    matches = [row for row in main.get("acceptedResults") or []
                               if row.get("mainTaskId") == main["id"]]
        else:
            matches = []
        if not any(child.get("id") == identity and child.get("submissionId") == arguments.get("submissionId")
                   and child.get("status") == "completed" for child in matches):
            raise ValueError("rework must point to an accepted result in the current main Task")
    if action in {"accept", "reject"}:
        arguments["submissionId"] = receipts.prepared_submission_id(arguments, review)
    source = ""
    sources = context.get("sources") or []
    if action == "create":
        if context.get("inputRefreshPending"):
            raise ValueError("native Human input checkpoint required before another task creation")
        if not isinstance(sources, list) or not sources:
            raise ValueError("native original-conversation context unavailable")
        selected = receipts.select_creation_source(sources, arguments.get("inputId"), arguments.get("relatedInputIds"))
        source = selected["eventId"]
        arguments["_nativeSource"] = selected
    if __package__:
        from . import task_canonical
    else:
        import task_canonical
    admission = task_canonical.admit(context)
    if admission.get('ok') is not True:
        return admission
    if action in {"plan", "accept", "reject", "amend"} and context.get("runId"):
        arguments["_nativeRunId"] = context["runId"]
    if action == "get":
        snapshot = task_context.model_get(arguments, call)
        prepared = context.get("context") or {}
        snapshot = task_context.reuse_ready_evidence(snapshot, prepared)
        task = snapshot.get("task") or {}
        if (identity and identity == context.get("execution") == task.get("id")
                and task.get("status") == "in_progress" and task.get("assignmentId")
                and task["assignmentId"] == (prepared.get("task") or {}).get("assignmentId")):
            if index := task_context.input_index(prepared):
                snapshot["inputIndex"] = index
        return {"result": snapshot, "phaseComplete": False}
    result = call(arguments)
    response = {"result": result, "phaseComplete": False}
    if action == "persist" and arguments.get("mode") == "wait_for_pr_change" and result.get("ok") is True:
        # A successful review ends this probe. Validate the authenticated
        # response before reducing it to the receipt the model needs.
        task = result.get("task") or {}
        watch = task.get("persist") or {}
        snapshot = watch.get("pullRequests") or {}
        if (task.get("id") == identity and watch.get("generation") == arguments["generation"]
                and watch.get("delivery") == snapshot.get("delivery") == arguments["delivery"]
                and snapshot.get("complete") is True and snapshot.get("steps")
                and snapshot["steps"] == snapshot.get("reviewedSteps")
                and snapshot.get("report") == arguments["prReport"]):
            return {"result": {"ok": True, "taskId": identity, "waitingFor": "pr_change",
                               "prReport": snapshot["report"]}, "phaseComplete": True,
                    "receiptId": "pr-wait-" + arguments["delivery"],
                    "fact": "[Task system receipt] PR review recorded. Monitoring continues. End this check without another lookup."}
    if action == "create":
        refreshed = receipts.refresh_creation_inputs(result, sources, source)
        if refreshed:
            updated = [*sources, *[{key: value for key, value in entry.items() if key != "body"} for entry in refreshed]]
            response.update(fact=receipts.input_refresh_context(result, refreshed, updated),
                            refreshedInputs=refreshed, requiresInputCheckpoint=True,
                            contextUpdate={"sources": updated, "inputRefreshPending": True})
            return response
        receipt = receipts.creation_receipt(result, source)
    elif action == "plan":
        receipt = receipts.planning_receipt(result, identity)
    elif action in {"accept", "reject"}:
        receipt = receipts.review_receipt(result, identity, review[1], action)
    elif (action == "amend" and arguments.get("replacementNodes") and arguments.get("note")
          and context.get("role") in {"leader", "team_leader"} and len(sources) <= 1
          and not context.get("inputRefreshPending")):
        receipt = receipts.room_amendment_receipt(result, identity, _source_room(context))
    else:
        receipt = receipts.task_receipt(result, identity, action)
    if receipt:
        response.update(receiptId=receipt[0], fact=receipt[1])
        if action == "plan":
            planned = sorted(set(context.get("planned") or []) | {identity})
            response["contextUpdate"] = {"planned": planned}
            response["phaseComplete"] = (set(context["planning"]).issubset(planned)
                                         and all(item["eventId"] in (context.get("registeredInputs") or []) for item in sources))
        elif action == "create":
            registered = sorted(set(context.get("registeredInputs") or []) | {source, *selected.get("relatedSources", [])})
            response["fact"] += receipts.creation_coverage_context(sources, set(registered))
            response["contextUpdate"] = {"registeredInputs": registered}
            inline = (result.get("notification") or {}).get("status") == "inline"
            task = result.get("task") or {}
            if inline and task.get("status") == "planned" and not task.get("planId"):
                response["contextUpdate"]["planning"] = sorted(set(context.get("planning") or []) | {task["id"]})
                return response
            # Release your intake turn before consuming the queued handoff.
            # Unhandled Human inputs must remain available in this turn.
            response["phaseComplete"] = (native_role(context.get("role")) == "leader"
                                         and all(item["eventId"] in registered for item in sources))
        else:
            response["phaseComplete"] = True
    if (receipt and response["phaseComplete"] and action == "submit" and context.get("actor")
            and (get_json or os.getenv("AGENTTEAMS_CONTROLLER_URL"))):
        if context.get("handoffTarget"):
            task_handoff_context.remember(result, context["actor"], context["handoffTarget"])
        else:
            response["extraReceipts"] = dispatched_receipts(result, context["actor"],
                get_json or (lambda route: controller_json(route, timeout=2)), wait_for_send=True)
    if receipt and response["phaseComplete"]:
        display = terminal_display(action, arguments, result)
        if display is not None:
            response["displayText"] = display
        elif action == "plan" and result.get("progress") != "ready":
            response["displayText"] = "任务规划已保存，调度尚未完成，请查看任务状态。"
    return response


class NativeTaskValidationError(ValueError):
    """A rejected native binding before any CLI/API call, never an unknown write."""
    effect = "none"


def invoke(payload, *, call=None, get_json=None, notify=None):
    started = False
    def invoke_cli(arguments):
        nonlocal started
        started = True
        return (call or task_cli.run)(arguments)
    try:
        # Only task operations need the write-attempt tracker. During
        # preparation keep the native read transport's short preview timeout.
        transport = call if isinstance(payload, dict) and payload.get("operation") == "prepare_event" else invoke_cli
        return _invoke(payload, call=transport, get_json=get_json, notify=notify)
    except (ValueError, KeyError, TypeError) as error:
        if isinstance(payload, dict) and payload.get("operation") == "task" and not started:
            raise NativeTaskValidationError(str(error)) from error
        raise


if __name__ == "__main__":
    try:
        print(json.dumps(invoke(json.load(sys.stdin)), ensure_ascii=False))
    except (OSError, ValueError, KeyError, TypeError) as error:
        print(json.dumps({"ok": False, "error": "native_task_context_unavailable", "message": str(error)[:2048],
                          "effect": getattr(error, "effect", "unknown")}))
        sys.exit(1)
