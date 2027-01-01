"""Leader-facing function views over the canonical Task command table."""
from copy import deepcopy

GROUPS = {
    "task_create": (("create",), "Register new authorized work outside a task room. Reuse existing work."),
    "task_status": (("get",), "Inspect current task status or missing evidence by public ID."),
    "task_plan": (("plan", "amend"), "Plan once. Amend unfinished steps or add new deliverables only. For corrections to accepted work use rework in task_review. Only assign Workers."),
    "task_review": (("accept", "reject", "rework", "recover_review"),
                    "Review a submission on its execution. Accept verified work, reject pending defects, "
                    "rework the accepted producer to rerun dependent steps automatically, or recover delivery of a failed review notification."),
    "task_recovery": (("request_blocker_review", "retry_execution"),
                      "Escalate uncertain external effects or retry a stopped execution verified safe to replay."),
    "task_persist": (("persist",), "Start or update authorized ongoing checks with follow_up. After reviewing a complete PR snapshot use wait_for_pr_change when only external changes remain. Stop monitoring with off."),
    "task_files": (("files_list", "files_read", "files_get"), "List task artifacts, read bounded text, or materialize a verified local copy."),
    "task_finish": (("complete", "cancel", "force_finish"), "Complete verified work, cancel an explicit withdrawal, or record an irrecoverable outcome with evidence. Preserve approvals."),
}


TARGETS = {
    "task_status": "Task whose state you need.",
    "task_plan": "Main task for an initial graph or appended work. Execution for changes to a step.",
    "task_review": "Execution that owns the submission.",
    "task_recovery": "Execution whose generation you verified. Pass its parent ID in main.",
    "task_persist": "Main task whose supervision you are managing.",
    "task_files": "Task that owns the artifact or attachment.",
    "task_finish": "Main task whose outcome you are recording.",
}


def functions(cli, prefix=""):
    """Project only applicable fields. The original role and API checks still apply."""
    props = cli["schema"]("leader")["inputSchema"]["properties"]
    result = []
    for name, (actions, description) in GROUPS.items():
        fields = set()
        required = None
        for action in actions:
            mandatory, optional, repeated = cli["_ACTIONS"][action]
            fields.update((*mandatory, *optional, *repeated))
            common = set(mandatory)
            # Prepared native turns bind these before invoking the CLI.
            # model_get consumes node paging before calling the CLI.
            if action == "get":
                fields.update(("offset", "limit"))
            if action in ("accept", "reject"):
                common.discard("submissionId")
            if action == "amend":
                fields.update(("resolvedBy", "title"))
                common.discard("spec")
            if action != "create":
                fields.add("taskId")
                if action != "files_read":
                    common.add("taskId")
            required = common if required is None else required & common
        if len(actions) > 1:
            fields.add("action")
            required.add("action")
        selected = {key: deepcopy(value) for key, value in props.items() if key in fields}
        if "action" in selected:
            selected["action"] = {"type": "string", "enum": list(actions)}
        if "taskId" in selected:
            selected["taskId"]["description"] = TARGETS[name]
        if "team" in required:
            selected["team"]["description"] = "Registered team that owns the execution."
        result.append(dict(type="function", function=dict(name=prefix + name, description=description,
                           parameters=dict(type="object", properties=selected, required=sorted(required),
                                           additionalProperties=False))))
    return result


def canonical(name, arguments):
    """Translate a grouped function call without guessing a missing choice."""
    actions, _ = GROUPS[name]
    selector = arguments.get("action", actions[0] if len(actions) == 1 else None)
    if selector not in actions:
        raise ValueError(f"Unknown operation for {name}")
    return {**arguments, "action": selector}
