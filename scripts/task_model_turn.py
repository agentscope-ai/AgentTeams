"""Run one isolated model turn for TestLocalModelTeam. No shell or network tools."""
import json
import os
from pathlib import Path
import runpy
import sys
import time
from types import SimpleNamespace


def obj(**fields):
    return {"type": "object", "properties": fields, "required": list(fields), "additionalProperties": False}


def append_reads(messages, reads, model_get):
    """Replay the actual function calls and public Controller results in order."""
    for read in reads:
        call = read["call"]
        fn = call["function"]
        result = read["response"]
        if read["args"]["action"] == "get":
            result = model_get(read["args"], lambda _: read["response"])
        if os.getenv("AT_EVAL_BACKEND") == "dashscope":
            assistant_call = dict(id=call["id"], type="function", function=fn)
            link = dict(tool_call_id=call["id"])
        else:
            assistant_call = call
            link = dict(tool_name=fn["name"])
        messages.append(dict(role="assistant", content="", tool_calls=[assistant_call]))
        messages.append(dict(role="tool", content=json.dumps(result, ensure_ascii=False), **link))


def local_read(call, turn, groups, command, model_get):
    """Only expose the fixture result for the exact actor, operation and task."""
    fn = call["function"]
    name, args = fn["name"], fn["arguments"]
    if not isinstance(args, dict):
        return None
    if groups:
        if name not in groups["GROUPS"]:
            return None
        args = groups["canonical"](name, args)
    elif name != "task":
        return None
    action = args.get("action")
    if (action not in turn["snapshots"] or args.get("taskId") != turn["taskId"]
            or args.get("team", "alpha") != "alpha"):
        return None

    def snapshot(arguments):
        command(arguments)
        return turn["snapshots"][action]

    return model_get(args, snapshot) if action == "get" else snapshot(args)


def prepared_worker_context(root, task_id, receipt):
    """Run the revision's native projection with a synthetic workspace mount."""
    bridge = runpy.run_path(str(root / "mcp/common/task_context.py"))
    directory = f"/work/tasks/{task_id}"
    task = receipt["task"]
    event = dict(task_id=task_id, main_task_id=task["mainTaskId"], delivery_id=task["assignmentId"])
    context = dict(receipt, taskDirectory=directory, outputDirectory=directory + "/workspace",
                   scratchDirectory=directory + "/scratch")
    prepared = bridge["prepare"]("task_assigned", event, context)
    return prepared["fact"] + "\n" + json.dumps(bridge["model_context"](prepared["context"]), ensure_ascii=False)


def main():
    turn = json.load(sys.stdin)
    root = Path(os.environ["AT_MODEL_ASSETS"])
    cli = runpy.run_path(str(root / "mcp/common/task_cli.py"))
    role = turn["role"]
    schema = cli["schema"](role)
    skill = (root / "skills/team/task-management/SKILL.md").read_text()
    prompt = (root / f"prompts/agent/{role}.md").read_text()
    system = "\n".join([prompt, (cli["role_instructions"](skill, role) if "role_instructions" in cli else skill), json.dumps(schema, sort_keys=True)])
    props = schema["inputSchema"]["properties"]
    string = {"type": "string"}
    # Constrain the wire shape after the model chooses an action. Every
    # advertised action stays selectable, even when it would fail this case.
    alternatives = []
    for action in props["action"]["enum"] + ["wait"]:
        fields = {"action": dict(string, enum=[action])}
        if action == "plan":
            node = obj(id=string, assignedTo=string, title=string, spec=string,
                       dependsOn={"type": "array", "items": string})
            fields.update(overview=string, nodes={"type": "array", "items": node})
        elif action == "complete":
            fields["report"] = string
        alternatives.append(obj(**fields))
    # Same output contract on every turn of a role. Only the facts and
    # original request are visible. No case IDs, oracle or stage hints.
    wire = {"oneOf": alternatives}
    if turn["stage"] == "produce":
        # A separate file-generation turn, outside the tool selection metric.
        if os.getenv("AT_EVAL_NAMED_FILES") == "1":
            system += ("\nYour workspace saves one file. Choose a filename without directories "
                       "and return its exact content in the output field.")
            wire = obj(filename=string, output=string)
        else:
            system += "\nYour response is saved as output.txt. Return its exact content in the output field."
            wire = obj(output=string)
    else:
        system += "\nRespond in JSON with one action and its relevant fields. The host binds task IDs and file references. Use wait for no action."
    message = turn["request"]
    payload = dict(model=os.environ["AT_LOCAL_MODEL"], stream=False, think=False,
                   messages=[dict(role="system", content=system), dict(role="user", content=message)],
                   format=wire, options=dict(num_ctx=20480, num_predict=512, temperature=0, seed=42))
    mode = os.getenv("AT_EVAL_FUNCTIONS", "")
    native = bool(mode) and turn["stage"] != "produce"
    groups = None
    if native:
        if mode not in {"single", "grouped"}:
            raise ValueError("Unknown function surface")
        payload.pop("format")
        instructions = (cli["role_instructions"](skill, role) if "role_instructions" in cli
                        else cli["worker_instructions"](skill) if role == "worker" else skill)
        payload["messages"][0]["content"] = prompt + "\n" + instructions
        if mode == "grouped" and role == "leader":
            groups = runpy.run_path(str(root / "mcp/common/task_groups.py"))
            payload["tools"] = groups["functions"](cli)
        else:
            payload["tools"] = [dict(type="function", function=dict(
                name="task", description=schema["description"], parameters=schema["inputSchema"]))]
    if turn.get("preparation"):
        if role != "worker":
            raise ValueError("Unexpected Worker receipt")
        payload["messages"][0]["content"] += "\n" + prepared_worker_context(root, turn["taskId"], turn["preparation"])
    follow = os.getenv("AT_EVAL_FOLLOW_READS")
    if native and follow in {"1", "catalog"}:
        model_get = runpy.run_path(str(root / "mcp/common/task_context.py"))["model_get"]
        append_reads(payload["messages"], turn.get("reads") or [], model_get)
    start = time.monotonic()
    from task_model_backend import chat
    if native and turn.get("snapshots"):
        cli["command"].__globals__["shutil"] = SimpleNamespace(which=lambda key: key)
        payload["read_fixture"] = lambda call: local_read(call, turn, groups, cli["command"], model_get)
    result = chat(payload)
    metrics = dict(input_tokens=result["prompt_eval_count"], output_tokens=result["eval_count"],
                   elapsed_ms=round(1000 * (time.monotonic() - start)))
    if "thread_fingerprint" in result:
        metrics["live_reads"] = result["live_reads"]
        metrics["thread_fingerprint"] = result["thread_fingerprint"]
    if native:
        # Keep the model's original choice for diagnosis, before canonical translation.
        metrics["tool_calls"] = result["message"].get("tool_calls", [])
    try:
        if native:
            calls = result["message"].get("tool_calls") or []
            if len(calls) != 1:
                raise ValueError(f"Received {len(calls)} calls")
            fn = calls[0]["function"]
            name, answer = fn["name"], fn["arguments"]
            if isinstance(answer, str):
                answer = json.loads(answer)
            if not isinstance(answer, dict):
                raise ValueError("Invalid arguments")
            if groups:
                if name not in groups["GROUPS"] or ("action" in answer and
                        answer["action"] not in groups["GROUPS"][name][0]):
                    raise ValueError("Unknown tool or action")
                answer = groups["canonical"](name, answer)
            elif name != "task":
                raise ValueError("Unknown tool")
            if answer.get("taskId") != turn["taskId"]:
                raise ValueError("Missing or incorrect task ID")
            cli["command"].__globals__["shutil"] = SimpleNamespace(which=lambda key: key)
            if follow == "catalog" and answer.get("action") == "files_list":
                if answer.get("team", "alpha") != "alpha":
                    raise ValueError("Incorrect team")
                cli["command"](answer)
                metrics["read_args"] = answer
            elif answer.get("action") == "get" and follow in {"1", "catalog"}:
                if answer.get("team", "alpha") != "alpha":
                    raise ValueError("Incorrect team")
                def validate(args):
                    cli["command"](args)
                    return {}
                checked = model_get(answer, validate)
                if checked.get("ok") is False:
                    raise ValueError(checked["error"])
                metrics["read_args"] = answer
            else:
                cli["command"](answer)
        else:
            answer = json.loads(result["message"]["content"])
        output = answer.pop("output", None)
        if output is not None:
            answer.update(summary=output)
        if not native:
            answer["taskId"] = turn["taskId"]
        if output is None and answer["action"] != "wait":
            if answer["action"] not in props["action"]["enum"]:
                raise ValueError("unauthorized action")
        print(json.dumps(dict(metrics, args=answer)))
    except (ValueError, KeyError, TypeError) as exc:
        print(json.dumps(dict(metrics, error=str(exc))))


if __name__ == "__main__":
    main()
