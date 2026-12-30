"""Leader-facing function views over the canonical Task command table."""
from copy import deepcopy

GROUPS = {
    "task_create": (("create",), "Register new authorized work outside a task room. Reuse existing work."),
    "task_status": (("get",), "Inspect current task status or missing evidence by public ID."),
    "task_plan": (("plan", "amend"), "Plan the first registered graph or amend existing work. Only assign Workers."),
    "task_review": (("accept", "reject", "rework"), "Accept verified pending work, reject pending defects, or rework an accepted result."),
    "task_recovery": (("recover_review", "request_blocker_review", "retry_execution"),
                      "Recover failed review delivery, escalate uncertain effects, or retry a stopped execution verified safe to replay."),
    "task_persist": (("persist",), "Start or update authorized ongoing checks with follow_up. Stop the watch with off without cancelling work."),
    "task_files": (("files_list", "files_read", "files_get"), "List task artifacts, read bounded text, or materialize a verified local copy."),
    "task_finish": (("complete", "cancel", "force_finish"), "Complete verified work, cancel an explicit withdrawal, or record an irrecoverable outcome with evidence. Preserve approvals."),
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
            if action == "amend":
                fields.update(("resolvedBy", "title"))
                common.discard("spec")
            if action != "create":
                fields.add("taskId")
                common.add("taskId")
            required = common if required is None else required & common
        if len(actions) > 1:
            fields.add("action")
            required.add("action")
        selected = {key: deepcopy(value) for key, value in props.items() if key in fields}
        if "action" in selected:
            selected["action"] = {"type": "string", "enum": list(actions)}
        for key, value in selected.items():
            value.pop("description", None)
            for item in value.get("items", {}).get("properties", {}).values():
                item.pop("description", None)
        if "taskId" in selected:
            selected["taskId"]["description"] = "Public ID of the target task or execution."
        result.append(dict(type="function", function=dict(name=prefix + name, description=description,
                           parameters=dict(type="object", properties=selected, required=sorted(required),
                                           additionalProperties=False))))
    return result


def canonical(name, arguments):
    """Translate a grouped function call without guessing a missing choice."""
    actions, _ = GROUPS[name]
    if len(actions) == 1:
        return {**arguments, "action": actions[0]}
    return dict(arguments)
