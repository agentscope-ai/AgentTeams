"""Shared Task tool entry. Business rules stay in the public agt CLI/API."""
from __future__ import annotations

import json
import copy
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys


# Required fields, optional fields, and repeated flags. No caller-supplied
# executable, shell, environment, storage path, recipient or Project routing.
_ACTIONS = {
    "create": (("leader", "title"), ("spec", "inputId"), {"relatedInputIds": "related-input-id"}),
    "plan": (("nodes",), ("team", "overview", "workbenches"), {}),
    "recover_review": (("submissionId", "eventId"), ("team",), {}),
    "retry_execution": (("team", "main", "generation", "reason"), ("instructions",), {}),
    "request_blocker_review": (("team", "main", "generation", "reason", "reviewToken"), (), {}),
    "amend": (("spec", "note"), ("team", "replacementNodes", "remove"), {}),
    "rework": (("submissionId", "spec", "note"), ("team",), {}),
    "get": ((), ("team",), {}),
    "begin": ((), ("team",), {}),
    "submit": (("summary",), ("report", "status", "team", "handoff"), {"files": "file"}),
    "accept": (("submissionId", "note"), ("team",), {}),
    "reject": (("submissionId", "note"), ("team", "replacementSpec", "replacementNodes", "resumeInput"), {}),
    "complete": (("report",), ("team",), {"artifacts": "artifact"}),
    "persist": (("mode",), ("team", "goal", "generation", "deadline", "maxTokens", "prReport", "delivery"), {}),
    "cancel": (("reason",), ("team",), {}),
    "force_finish": (("report", "reason"), ("team",), {"artifacts": "artifact"}),
    "files_list": ((), ("team",), {}),
    "files_read": ((), ("team", "name", "artifactId", "version", "offset", "limit"), {}),
    "files_get": ((), ("team", "name", "artifactId", "version"), {}),
    "files_put": (("source", "name"), ("kind", "team", "optional"), {}),
}
_FLAGS = {"prReport": "pr-report", "resolvedBy": "resolved-by", "resumeInput": "resume-input", "eventId": "event", "submissionId": "submission", "artifactId": "artifact", "replacementSpec": "replacement-spec", "inputId": "input-id", "reviewToken": "review-token"}
_ID = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
_READ_ONLY_ACTIONS = {"get", "files_list", "files_read"}

TASK_SCHEMA = {
    "description": (
        "Operate on tasks through the common task-system CLI/API. Interpret Human intent before choosing an operation. "
        "Manager/Leader: create only when current Human intent authorizes dispatch; honor explicit confirmation boundaries and do not invent preparation Tasks. Manager/Leader: cancel the intended existing main task; "
        "Leader: use amend on an unfinished execution to update its requirements, or on a planned main Task with replacementNodes only for new deliverables. Rework an accepted producer for repeated fixes and rechecks. Use local node IDs, with dependsOn=[] on entry nodes. Verify all required work before completion. "
        "Worker: begin and submit truthful outputs; write all generated files under the prepared outputDirectory and temporary files under scratchDirectory; keep inputs read-only. Normal planned SUCCESS hands off directly to ready downstream Workers. Use REVISION_NEEDED for failed checks, not SUCCESS. Use task IDs and artifact IDs, not Project or storage paths. "
        "The task system prepares rooms and dispatches dependencies. For amendments, the task system persists and delivers the supplement. "
        "Do not send a separate @ notification or post stage files to the room. The system sends one acceptance report "
        "to the original conversation with only explicitly selected final files. "
        "files_read returns bounded text; files_get returns a verified local path. "
        "This tool has no arbitrary shell execution."
    ),
    "inputSchema": {
        "type": "object", "required": ["action"], "additionalProperties": False,
        "properties": {
            "action": {"type": "string", "enum": list(_ACTIONS)},
            "mode": {"type": "string", "enum": ["follow_up", "off", "wait_for_pr_change"]},
            "prReport": {"type":"string","enum":["quiet","zh","en"],"description":"For wait_for_pr_change only. Default to quiet unless the Human asks for unchanged status lines."},
            "delivery": {"type":"string","description":"Bound automatically for a reviewed PR observation. Omit this field."},
            "deadline": {"type": "string", "description": "Explicit follow_up cutoff in RFC3339 with timezone."},
            "maxTokens": {"type": "integer", "minimum": 1, "maximum": 9007199254740991,
                          "description": "Explicit follow_up budget for reported main Task model tokens. Checked before scheduling, not a billing cap."},
            "generation": {"type": "string", "description": "Observed executionGeneration for recovery or persist.generation for stopping a goal."},
            "main": {"type": "string", "description": "Owning main Task ID for recovery."},
            "reviewToken": {"type": "string", "description": "Current recovery.reviewToken from get."},
            "instructions": {"type": "string", "description": "Changed method and evidence for a safe retry."},
            "goal": {"type": "string", "description": "The Human's goal, conditions, scope and restrictions in their own words. Omit when following the existing task."},
            "resolvedBy": {"type": "string", "description": "Leader amend only. For an already reviewed obsolete blocker, provide a completed successor execution ID from the same plan and a note explaining coverage. Omit spec."},
            "resumeInput": {"type": "string", "description": "Leader reject only. If the only blocker is one named main attachment, wait for that exact file and retry once. Omit replacementSpec."},
            "remove": {"type": "boolean", "description": "Leader amend only. With execution taskId and note, retire an obsolete planned step, reviewed blocker or independent submitted proposal, including pending or rejected approval. Explain what changed. Never drop a required gate or accept discarded results."},
            "taskId": {"type": "string", "description": "Required except create. Use the public Task ID. For amend, use an execution ID to update its requirements or the main Task ID with replacementNodes to add missing steps."},
            "leader": {"type": "string", "description": "For create: registered Leader name."},
            "title": {"type": "string", "description": "For create: concise original request title. To rename your main Task use amend with taskId, title and note alone. No spec."},
            "inputId": {"type": "string", "description": "For create: source input reference supplied by the framework; required when more than one message could be the original request. This is not a room, Project or storage path."},
            "relatedInputIds": {"type": "array", "items": {"type": "string"}, "description": "For create: later corrections or supplements to this same request, in supplied input order; same Human conversation only. Never use this field to merge distinct work requests merely because their text matches. The task system captures their exact bodies automatically."},
            "spec": {"type": "string", "description": "For amend unless renaming, resolving or removing: required full updated requirements of this unfinished execution, preserving all unchanged requirements. For create: only necessary earlier context outside the supplied inputs. Bind supplied corrections with relatedInputIds; never put only their paraphrase here. The task system captures original Human bodies automatically."},
            "workbenches": {"type": "array", "items": {"type": "string", "enum": ["ppt", "video", "music", "development"]},
                            "description": "First plan only. Select views by deliverable. Use development for code changes or pull requests. Omit for automatic discovery, [] for none."},
            "overview": {"type": "string", "description": "For plan: concise room message with the task goal, requirements, acceptance criteria, planned responsibilities and final deliverables. Publish once after planning, before assigning the first node. Never repeat the full original request or embed tool/control receipts."},
            "nodes": {"type": "array", "description": "For plan: complete execution DAG; no source routes or execution Task IDs.",
                      "items": {"type": "object", "additionalProperties": False, "required": ["id", "assignedTo", "spec", "dependsOn"],
                                "properties": {"id": {"type": "string", "description": "Use a short ASCII ID like compute. Put localized names in title."}, "title": {"type": "string"},
                                               "assignedTo": {"type": "string", "description": "Registered Worker name. Your own coordination, acceptance and delivery happen outside the execution graph."},
                                               "spec": {"type": "string", "description": "Only this node responsibility, inputs, outputs and acceptance checks. The original Human request is attached automatically; do not copy it or other nodes into each spec."},
                                               "requireHumanApproval": {"type": "boolean", "description": "Set true on the step producing a candidate for Human approval. Make later work that needs this approval depend on that step. Rework retains existing approval requirements."},
                                               "dependsOn": {"type": "array", "items": {"type": "string"}, "description": "Required on every node. List all upstream local node IDs whose completed outputs this node needs; use [] only for independent work."}}}},
            "summary": {"type": "string", "description": "For submit: actual result and validation summary."},
            "handoff": {"type": "string", "description": "On successful submit write one short, natural transition from your result to the next action or final review. No @ recipients or list of earlier tasks. The system handles delivery."},
            "report": {"type": "string", "description": "For submit: optional detailed report. For complete or force_finish: final report of verified findings."},
            "status": {"type": "string", "enum": ["SUCCESS", "SUCCESS_WITH_NOTES", "REVISION_NEEDED", "BLOCKED", "INTERRUPTED"]},
            "files": {"type": "array", "items": {"type": "string"}, "description": "For submit: JSON array of filenames relative to this task's prepared output directory, even for one file."},
            "artifacts": {"type": "array", "items": {"type": "string"}, "description": "For complete with accepted files, explicitly select artifacts or pass [] for report-only delivery. For force_finish, selection is optional. Only for files requested in chat, select their accepted artifactId values. Keep internal evidence in task storage."},
            "submissionId": {"type": "string", "description": "For accept/reject: exact candidate ID. For rework: exact accepted submission ID of the selected execution."},
            "replacementSpec": {"type": "string", "description": "For reject only: optional explicit corrections to dispatch a new execution of the same step, preserving the rejected attempt."},
            "note": {"type": "string", "description": "For amend: required explanation of the requirements change. When adding steps to a main task, write your complete public reply in note. In the task room this ends your turn after successful dispatch. Answer any other requests first. The room posts it once before the assignments. For accept/reject: evidence or rejection reason. Naming a teammate here assigns nobody. For a prerequisite and retry include replacementSpec and replacementNodes in the same reject."},
            "reason": {"type": "string", "description": "For force_finish: explain the abnormality and unresolved items. For cancel: explicit reason for cancelling this exact main Task. Saved results are retained; cancellation does not confirm a running tool has stopped."},
            "team": {"type": "string", "description": "Only when the task system reports an ambiguous task ID."},
            "name": {"type": "string", "description": "For files_put: task-local artifact name, defaulting to the source filename. With artifactId, this is an optional consistency check and must match that artifact."},
            "eventId": {"type": "string", "description": "Exact failed notifications.submitted.eventId from task get."},
            "artifactId": {"type": "string", "description": "For files_read or files_get, select a file by artifactId or name from the same taskId. Use files_list to discover selectors."},
            "version": {"type": "string", "description": "For a specific revision, copy version from that file reference."},
            "offset": {"type": "integer", "description": "For get: zero-based node offset. Follow nextOffset until absent. For files_read: nonnegative byte offset."},
            "limit": {"type": "integer", "description": "For get: nodes per page (up to 6). For files_read: maximum number of bytes, from 4 to 32768."},
            "source": {"type": "string", "description": "For files_put: file relative to your prepared task output directory, including scratch intermediates. The Controller sets the per-file limit. For capacity checks use GET /api/v1/files/policy and local file sizes. Do not create or publish large dummy test files."},
            "kind": {"type": "string", "enum": ["output", "intermediate"]},
            "optional": {"type": "boolean", "description": "Only for best-effort intermediate uploads. On failure skip the upload and continue the task without retrying."},
        },
    },
}


TASK_SCHEMA["inputSchema"]["properties"]["replacementNodes"] = {
    **copy.deepcopy(TASK_SCHEMA["inputSchema"]["properties"]["nodes"]),
    "description": "Use local IDs only. With an execution ID, amend or reject can replace that unfinished or failed step. With a main Task ID, amend only appends missing steps with fresh IDs. It never replaces the active plan. Main amendment entries inherit accepted outputs unless acceptedInputIds is provided. To drop an obsolete planned step use its execution ID with remove=true and note only. Read back the plan before reporting changes. For amend provide spec; for reject provide replacementSpec. The Task retains its prior attempts.",
}


TASK_SCHEMA["inputSchema"]["properties"]["replacementNodes"]["items"]["properties"]["acceptedInputIds"] = {
    "type": "array", "items": {"type": "string"}, "uniqueItems": True, "maxItems": 50,
    "description": "Main Task amend only. List just the completed execution IDs needed as inputs. Use [] for independent work. Omission on entry nodes consumes ALL completed results and couples their future rework to this chain.",
}


_LEADER_SECTIONS = {
    "Plan as Leader", "Review as Leader", "Correct an existing Task",
    "Recover a stalled review as Leader", "Force completion as Leader",
    "Complete as Leader", "Retry a stalled execution as its Leader",
}


def role_instructions(text: str, role: str) -> str:
    """Render a stable role contract. Never infer authority from the event or phase."""
    role = {"team_leader": "leader", "standalone": "worker"}.get(role, role)
    wanted = {"Read artifacts"}
    if role in {"worker", "remote-member"}:
        wanted.add("Execute as Worker")
    elif role == "manager":
        wanted.add("Manager intake")
    elif role == "leader":
        wanted.update(_LEADER_SECTIONS)
        wanted.add("Leader intake")
    else:
        raise ValueError("unknown Task role")
    header, *parts = re.split(r"^## ", text, flags=re.MULTILINE)
    selected = [header]
    for part in parts:
        title = part.partition("\n")[0]
        if title == "Manager intake" and role == "leader":
            boundary, manager = part.split("### Team routing", 1)
            _, shared = manager.split("### Input references", 1)
            part = boundary.replace(title, "Leader intake", 1) + "### Input references" + shared
            title = "Leader intake"
        if title in wanted:
            wanted.remove(title)
            selected.append("## " + part)
    if wanted:
        raise ValueError(f"Task skill is missing {role} sections: {sorted(wanted)}")
    return "".join(selected).strip()


def worker_instructions(text: str) -> str:
    return role_instructions(text, "worker").split("# Task Collaboration", 1)[-1].strip()


def role_actions(role: str) -> tuple[str, ...]:
    """Share the operation allowlist across schema, MCP and native dispatch."""
    allowed = {
        "manager": {"create", "get", "cancel", "files_list", "files_read", "files_get"},
        "leader": {"persist", "recover_review", "retry_execution", "request_blocker_review", "amend", "rework", "create", "plan", "get", "accept", "reject", "complete", "cancel", "force_finish", "files_list", "files_read", "files_get"},
        "worker": {"begin", "get", "submit", "files_list", "files_read", "files_get", "files_put"},
        "remote-member": {"begin", "get", "submit", "files_list", "files_read", "files_get", "files_put"},
    }.get(role, set())
    return tuple(action for action in _ACTIONS if action in allowed)


def schema(role: str) -> dict:
    """Present each runtime role's operations. API authorization remains final."""
    allowed = role_actions(role)
    result = copy.deepcopy(TASK_SCHEMA)
    if role == "manager":
        result["description"] = (
            "Delegate new business work with action=create whenever a registered Team can handle it, "
            "including quick work that produces a file or other deliverable. The Task system delivers "
            "the accepted result to the original conversation. Use get to inspect an existing Task, "
            "cancel for its explicit withdrawal, and the file actions for its verified artifacts."
        )
    elif role == "leader":
        result["description"] = (
            "Create for your Team Admin outside Task rooms as yourself. Wait for admitted handoff. An existing main Task is already registered. "
            "Use get to check state, plan once with overview and nodes, amend to rename, revise unfinished work or add new scope with "
            "replacementNodes (acceptedInputIds selects historical inputs). Review exact submissionId: "
            "accept verified work, reject with corrections, rework defective accepted results. "
            "Use recover_review with submissionId and eventId only for failed notification delivery. "
            "For uncertain effects use request_blocker_review with reviewToken. Use retry_execution only "
            "after confirming the old run stopped and replay is safe. Wait for pending humanApproval. "
            "After PR review, persist wait_for_pr_change takes only taskId, mode, prReport and action. "
            "Use persist follow_up only on explicit Human request with original goal, off to stop monitoring "
            "or after verification. Never change the goal on scheduled checks. Complete verified delivery, "
            "cancel explicit withdrawals. Reserve force_finish for irrecoverable abnormal states with evidence "
            "and missing outputs in reason. Never bypass approval."
        )
    properties = result["inputSchema"]["properties"]
    if role == "leader":
        team_required = [action for action in allowed if "team" in _ACTIONS[action][0]]
        properties["team"]["description"] = (
            "Required for " + ", ".join(team_required) + ". Otherwise supply only to disambiguate a task ID."
        )
        plan_fields = ("action", "taskId", *_ACTIONS["plan"][0], *_ACTIONS["plan"][1])
        properties["action"]["description"] = (
            f"Plan fields: {', '.join(plan_fields)}. Use overview alone for the first public dispatch message. "
            "First graph only: plan the execution work. You review and deliver on readiness, outside the graph. Amend unfinished work or add missing scope. Rework the accepted producer for corrections, including new failure paths. Dependents rerun automatically. "
            "Ongoing follow-up, monitoring or turning it off: persist. Unknown state: get. "
            "Defective pending submission: reject. Defect after acceptance (completed step): rework. Failed review notification only: recover_review."
        )
        properties["taskId"]["description"] += " For rework, use the affected execution's taskId from the current plan."
        properties["spec"]["description"] += " For rework, supply all still-applicable corrections for the accepted execution. This replaces earlier correction notes and preserves the base requirements."
        note_actions = [action for action in allowed if "note" in _ACTIONS[action][0]]
        properties["note"]["description"] = (
            f"Only for {', '.join(note_actions)}. " + properties["note"]["description"]
            + " For rework, describe the observed defect and evidence."
        )
    if role in {"worker", "remote-member"}:
        result["description"] = (
            "Use the prepared begin receipt or begin your assigned execution once. "
            "Keep inputs read-only. Write outputs under outputDirectory and temporary files under scratchDirectory. "
            "Submit verified results and relative filenames. Report failed checks as REVISION_NEEDED. "
            "Use files_read for bounded text and files_get for a verified local path. "
            "These read published artifacts. Verify local work directly in outputDirectory before submission."
        )
        properties["taskId"]["description"] = (
            "Public Task ID for this operation. Submit under your execution ID. For an upstream file, "
            "pair its producer's inputs[].taskId with the artifactId or name from that same input's files."
        )
        properties["report"]["description"] = "Optional detailed submission report."
    fields = {"action", "taskId"}
    for action in allowed:
        required, optional, repeated = _ACTIONS[action]
        fields.update((*required, *optional, *repeated))
    if "amend" in allowed:
        fields.update(("resolvedBy","title"))
    result["inputSchema"]["properties"] = {key: value for key, value in properties.items() if key in fields}
    result["inputSchema"]["properties"]["action"]["enum"] = list(allowed)
    if "create" not in allowed:
        result["inputSchema"]["required"] = ["action", "taskId"]
    return result


def command(arguments: dict) -> tuple[list[str], dict[str, str]]:
    if not isinstance(arguments, dict):
        raise ValueError("task arguments must be an object")
    action = arguments.get("action")
    if not isinstance(action, str) or action not in _ACTIONS:
        raise ValueError("unknown task action")
    if action == "persist":
        if arguments.get("mode") not in ("follow_up", "off", "wait_for_pr_change"):
            raise ValueError("persist requires follow_up or off or wait_for_pr_change")
        if arguments["mode"] == "wait_for_pr_change":
            if (not arguments.get("delivery") or not arguments.get("generation")
                    or arguments.get("prReport") not in ("quiet", "zh", "en")
                    or {"goal", "deadline", "maxTokens"} & arguments.keys()):
                raise ValueError("reviewed PR snapshot and report preference required")
        elif {"delivery", "prReport"} & arguments.keys():
            raise ValueError("PR receipt only applies to wait_for_pr_change")
        if arguments["mode"] == "off" and arguments.get("goal"):
            raise ValueError("stop without a goal")
        if arguments["mode"] == "off" and {"deadline", "maxTokens"} & arguments.keys():
            raise ValueError("limits require follow_up")
    required, optional, repeated = _ACTIONS[action]
    if action == "amend" and "title" in arguments:
        required, optional = ("title", "note"), ("team",)
    elif action == "amend" and "remove" in arguments:
        if not isinstance(arguments["remove"], bool):
            raise ValueError("remove must be boolean")
        if arguments["remove"]:
            required, optional = ("note",), ("team", "remove")
    if action == "amend" and "resolvedBy" in arguments:
        required, optional = ("note", "resolvedBy"), ("team",)
    if action == "reject" and "resumeInput" in arguments and ("replacementNodes" in arguments or "replacementSpec" in arguments):
        raise ValueError("resumeInput cannot be combined with immediate replacement")
    allowed = {"action", *required, *optional, *repeated}
    if action != "create":
        allowed.add("taskId")
    else:
        allowed.add("_nativeSource")
    unsupported = set(arguments) - allowed
    if unsupported:
        public_fields = sorted(allowed - {"_nativeSource"})
        raise ValueError(f"unsupported arguments for task {action}: {', '.join(sorted(unsupported))}; "
                         f"allowed fields: {', '.join(public_fields)}")
    binary = shutil.which("agt")
    if not binary:
        raise ValueError("task CLI unavailable in this runtime")
    argv = [binary, "task"]
    if action in {"retry_execution", "request_blocker_review"}:
        argv.append("retry-execution")
    elif action == "recover_review":
        argv.append("recover-review")
    elif action == "force_finish":
        argv.append("complete")
    else:
        argv += ["files", action[6:]] if action.startswith("files_") else [action]
    if action != "create":
        task_id = arguments.get("taskId")
        if not isinstance(task_id, str) or not _ID.fullmatch(task_id):
            raise ValueError("valid taskId required")
        argv.append(task_id)
    for field in required:
        if field not in arguments or (field != "nodes" and (not isinstance(arguments[field], str) or not arguments[field].strip())):
            raise ValueError(field + " required")
    for field in (*required, *optional):
        if field not in arguments:
            continue
        value = arguments[field]
        if field == "workbenches":
            continue  # Encoded together with nodes in the plan.
        if field == "optional":
            if not isinstance(value, bool) or (value and arguments.get("kind") != "intermediate"):
                raise ValueError("optional uploads require kind=intermediate")
            continue  # Ledger metadata, not an agt flag.
        if field == "remove":
            if value:
                argv.append("--remove")
            continue
        if field in {"nodes", "replacementNodes"}:
            if not isinstance(value, list):
                raise ValueError("nodes must be an array")
            if field == "nodes":
                fields = TASK_SCHEMA["inputSchema"]["properties"]["nodes"]["items"]["properties"]
                for index, node in enumerate(value):
                    identity = node.get("id") if isinstance(node, dict) else None
                    if not isinstance(identity, str) or not _ID.fullmatch(identity) or len(identity) > 64:
                        raise ValueError(f"nodes[{index}].id must match [A-Za-z0-9][A-Za-z0-9._-]{{0,63}}. "
                                         "Use an ID like compute and put the display name in title. Update dependsOn to match.")
                    unsupported = node.keys() - fields.keys()
                    if unsupported:
                        raise ValueError(f"unsupported fields in nodes[{index}]: {', '.join(sorted(unsupported))}. "
                                         f"Allowed fields: {', '.join(sorted(fields))}")
            if field == "replacementNodes":
                requirements = arguments.get("spec" if action == "amend" else "replacementSpec", "")
                if not requirements.strip() or not 0 < len(value) <= 50:
                    raise ValueError("replacementNodes requires replacementSpec and 1 to 50 nodes")
                ids = [node.get("id") for node in value if isinstance(node, dict)]
                if len(ids) != len(value) or any(not isinstance(identity, str) or not _ID.fullmatch(identity) or len(identity) > 64 for identity in ids) or len(set(ids)) != len(ids):
                    raise ValueError("replacementNodes requires distinct local node IDs")
                pending = {}
                for node in value:
                    if (set(node) - {"id", "title", "assignedTo", "spec", "dependsOn", "requireHumanApproval", "acceptedInputIds"}
                            or any(not isinstance(node.get(key), str) or not node[key].strip() for key in ("assignedTo", "spec"))
                            or ("title" in node and not isinstance(node["title"], str))):
                        raise ValueError("replacementNodes requires assignedTo and spec, with only the public node fields")
                    if "acceptedInputIds" in node:
                        sources = node["acceptedInputIds"]
                        if (action != "amend" or not isinstance(sources, list) or len(sources) > 50
                                or any(not isinstance(source, str) or not _ID.fullmatch(source) for source in sources)
                                or len(set(sources)) != len(sources)):
                            raise ValueError("acceptedInputIds requires distinct execution IDs on main Task amend")
                    dependencies = node.get("dependsOn")
                    if (not isinstance(dependencies, list) or any(not isinstance(dep, str) or dep not in ids or dep == node["id"] for dep in dependencies)
                            or len(set(dependencies)) != len(dependencies)):
                        raise ValueError("replacementNodes dependsOn uses only local correction IDs; use [] for entry nodes")
                    pending[node["id"]] = set(dependencies)
                while pending:
                    ready = {identity for identity, dependencies in pending.items() if not dependencies}
                    if not ready:
                        raise ValueError("replacementNodes must be acyclic")
                    pending = {identity: dependencies - ready for identity, dependencies in pending.items() if identity not in ready}
            if field == "nodes":
                plan = {"nodes": value}
                if "workbenches" in arguments:
                    labels = arguments["workbenches"]
                    choices = TASK_SCHEMA["inputSchema"]["properties"]["workbenches"]["items"]["enum"]
                    if not isinstance(labels, list) or any(label not in choices for label in labels):
                        raise ValueError("workbenches must be an array of " + ", ".join(choices))
                    plan["workbenches"] = sorted(set(labels))
                argv += ["--json", json.dumps(plan, ensure_ascii=False)]
            else:
                argv += ["--replacement-nodes", json.dumps(value, ensure_ascii=False)]
        elif field == "maxTokens":
            if type(value) is not int or not 1 <= value <= 9007199254740991:
                raise ValueError("maxTokens must be a positive safe integer")
            argv += ["--max-tokens", str(value)]
        elif field in {"offset", "limit"}:
            if type(value) is not int:
                raise ValueError(field + " must be an integer")
            argv += ["--" + field, str(value)]
        else:
            if not isinstance(value, str):
                raise ValueError(field + " must be a string")
            if field == "source":
                shared = os.getenv("TEAMHARNESS_SHARED_DIR") or os.getenv("AGENTTEAMS_SHARED_DIR")
                if not shared or Path(value).is_absolute() or ".." in Path(value).parts:
                    raise ValueError("source must be relative to your prepared task output directory")
                root = Path(shared).resolve() / "tasks" / arguments["taskId"] / "workspace"
                source = (root / value).resolve()
                if root.resolve() != root or not source.is_relative_to(root):
                    raise ValueError("source escapes the prepared task output directory")
                value = str(source)
            flag = "force-finish-reason" if action == "force_finish" and field == "reason" else _FLAGS.get(field, field)
            argv += ["--" + flag, value]
    for field, flag in repeated.items():
        values = arguments.get(field, [])
        if not isinstance(values, list) or any(not isinstance(value, str) or not value for value in values):
            raise ValueError(field + " must be an array of nonempty strings")
        for value in values:
            argv += ["--" + flag, value]
    if action in {"complete", "force_finish"} and arguments.get("artifacts") == []:
        argv.append("--no-artifacts")
    if action in {"files_read", "files_get"} and not (arguments.get("name") or arguments.get("artifactId")):
        raise ValueError("name or artifactId required. Copy one from the file entry for this taskId, or use files_list to locate it. "
                         "For an input, use the upstream taskId with the name from its files.")
    env = os.environ.copy()
    if action == "create":
        source = arguments.get("_nativeSource")
        if (not isinstance(source, dict) or set(source) - {"eventId", "userId", "roomId", "relatedSources", "frontierEventId"} or not {"eventId", "userId", "roomId"}.issubset(source)
                or not all(isinstance(source.get(key), str) and source[key] for key in ("eventId", "userId", "roomId"))
                or not source["userId"].startswith("@") or not source["roomId"].startswith("!")):
            raise ValueError("native original-conversation context unavailable")
        env.update({"AGENTTEAMS_ORIGIN_EVENT_ID": source["eventId"], "AGENTTEAMS_REQUESTER_USER_ID": source["userId"],
                    "AGENTTEAMS_REQUESTER_ROOM_ID": source["roomId"]})
        if source.get("frontierEventId"):
            env["AGENTTEAMS_INPUT_FRONTIER"] = source["frontierEventId"]
        related = source.get("relatedSources", [])
        refs = arguments.get("relatedInputIds", [])
        if (not isinstance(related, list) or len(related) != len(refs)
                or len(set(refs)) != len(refs) or any(not isinstance(event, str) or not event.startswith("$") for event in related)):
            raise ValueError("related inputs do not match their native source binding")
        if refs:
            env["AGENTTEAMS_RELATED_INPUTS"] = json.dumps(dict(zip(refs, related)))
        if "inputId" in arguments:
            env["AGENTTEAMS_INPUT_ID"] = arguments["inputId"]
    return argv, env


def cli_http_status(message: str) -> int | None:
    first = message.strip().splitlines()[0] if message.strip() else ""
    status = re.match(r"^(?:Error: )?HTTP ([0-9]{3})(?::|\s|$)", first)
    return int(status.group(1)) if status else None


def retryable_cli_error(message: str) -> bool:
    """Classify the CLI transport status, never numbers inside a server message."""
    code = cli_http_status(message)
    if code is not None:
        return code == 429 or 500 <= code <= 599
    first = message.strip().splitlines()[0] if message.strip() else ""
    return bool(re.match(r'^(?:Error: )?(?:Get|Post|Put|Patch|Delete|Head) "https?://[^"\n]+": ', first))


def _run(arguments: dict, *, run_id=None, preview=False) -> dict:
    failure_effect = "none"
    try:
        argv, env = command(arguments)
        if run_id:
            env["AGENTTEAMS_RUN_ID"] = run_id
        if os.getenv("AGENTTEAMS_OTEL_ENABLED", "").lower() in {"true", "1"}:
            try:
                from opentelemetry.propagate import inject
            except ImportError:
                pass
            else:
                carrier = {}
                inject(carrier)
                for name in ("traceparent", "tracestate", "baggage"):
                    if carrier.get(name):
                        env["AT_OTEL_" + name.upper()] = carrier[name]
        if arguments["action"] not in _READ_ONLY_ACTIONS:
            failure_effect = "unknown"
        transfers = arguments['action'] in {'files_put', 'files_get', 'begin'} or arguments.get('files')
        timeout = 900 if transfers else 120
        if preview and arguments["action"] == "files_read":
            timeout = 2
        if arguments["action"] == "files_put" and arguments.get("optional") is True:
            timeout = 10
        process = subprocess.run(argv, env=env, capture_output=True, text=True, timeout=timeout)
        if process.returncode:
            failure = {"ok": False, "error": "task_operation_failed", "exitCode": process.returncode,
                       "message": process.stderr.strip()[:2048], "retryable": retryable_cli_error(process.stderr),
                       "effect": failure_effect}
            if (status := cli_http_status(process.stderr)) is not None:
                failure["httpStatus"] = status
            return failure
        result = json.loads(process.stdout)
        if not isinstance(result, dict):
            raise ValueError("task CLI returned an invalid receipt")
        return result
    except (OSError, ValueError, subprocess.TimeoutExpired) as error:
        return {"ok": False, "error": "task_operation_unavailable", "message": str(error)[:2048],
                "retryable": isinstance(error, subprocess.TimeoutExpired), "effect": failure_effect}


def preview_text(arguments: dict) -> dict:
    """Optional, read-only materialization for an already authorized Task view."""
    return _run({**arguments, "action": "files_read"}, preview=True)


def _validate_mutation(arguments: dict) -> None:
    command(arguments)
    selectors = arguments.get("artifacts")
    if arguments["action"] != "complete" or not selectors:
        return
    lookup = {"action": "get", "taskId": arguments["taskId"]}
    if "team" in arguments:
        lookup["team"] = arguments["team"]
    task = _run(lookup).get("task")
    if not isinstance(task, dict) or task.get("id") != arguments["taskId"]:
        raise ValueError("Could not read the accepted Task results. Retry before completing.")
    if "acceptedResults" not in task and not task.get("planId"):
        return  # Older main tasks do not expose the saved accepted-result projection.
    accepted = {artifact["artifactId"]: artifact["name"] for result in task.get("acceptedResults", [])
                for artifact in result["candidate"]["artifacts"]}
    if len(selectors) != len(set(selectors)) or any(ref not in accepted for ref in selectors):
        raise ValueError("Select distinct accepted artifactId values. Available artifactId and filename pairs: " +
                         json.dumps(accepted, ensure_ascii=False))


def run(arguments: dict) -> dict:
    call = _run
    if isinstance(arguments, dict) and arguments.get("action") == "files_put" and "name" not in arguments:
        source = arguments.get("source")
        if isinstance(source, str):
            arguments = {**arguments, "name": Path(source).name}
    if isinstance(arguments, dict) and "_nativeRunId" in arguments:
        arguments = dict(arguments)
        run_id = arguments.pop("_nativeRunId")
        if (arguments.get("action") not in {"plan", "accept", "reject", "amend"} or not isinstance(run_id, str)
                or not re.fullmatch(r"[!-~]{1,1024}", run_id)):
            return {"ok": False, "effect": "none", "error": "invalid_native_run_id"}
        # Execution correlation is transport metadata, outside the operation's durable identity.
        from functools import partial
        call = partial(_run, run_id=run_id)
    optional = (isinstance(arguments, dict) and arguments.get("action") == "files_put"
                and arguments.get("kind") == "intermediate" and arguments.get("optional") is True)
    if not os.getenv("AGENTTEAMS_CONTROLLER_URL"):
        if optional:
            return _skip_optional_upload({"ok": False, "effect": "none"})
        return call(arguments)
    if __package__:
        from . import task_canonical
    else:
        import task_canonical
    result = task_canonical.run(arguments, call, validate=_validate_mutation)
    if (arguments.get("action") == "begin" and result.get("ok") is False
            and os.getenv("AGENTTEAMS_PROCESS_ID") and arguments.get("taskId")):
        try:
            # Standalone native bridges run this script outside the supervisor's Python path.
            lib = "/opt/agentteams/scripts/lib"
            if lib not in sys.path and Path(lib).is_dir():
                sys.path.insert(0, lib)
            from task_recovery import Recovery
            Recovery().preparation_failed(arguments["taskId"], arguments.get("team"))
        except (ImportError, OSError, ValueError, KeyError):
            # Keep the original failure. A stale claim cannot report for its successor.
            result = {**result, "recoveryReportPending": True}
    if optional and result.get("ok") is False:
        return _skip_optional_upload(result)
    return result


def _skip_optional_upload(result):
    return {**result, "optional": True, "retryable": False,
            "message": "Optional upload not confirmed. Do not retry or fall back to a required upload. Continue normal work and final submission."}
