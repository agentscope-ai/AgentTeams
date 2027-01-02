"""Run one isolated model turn for TestLocalModelTeam. No shell or network tools."""
import hashlib
import json
import os
from pathlib import Path
import runpy
import sys
import time
from types import SimpleNamespace


def obj(**fields):
    return {"type": "object", "properties": fields, "required": list(fields), "additionalProperties": False}


def task_defaults(args):
    # command() checks argv after task_cli.run has filled this default.
    if args.get("action") == "files_put" and "name" not in args and isinstance(args.get("source"), str):
        return dict(args, name=Path(args["source"]).name)
    return args


def workspace_read(outputs, task_id, args):
    """Resolve only the current fixture's output, never access host paths."""
    if not outputs or not isinstance(args, dict) or set(args) != {"path"} or not isinstance(args["path"], str):
        return None
    path = args["path"].removeprefix(f"/work/tasks/{task_id}/workspace/").removeprefix("./")
    if path not in outputs:
        return {"error": "File not found in the current output directory."}
    return {"content": outputs[path]}


def append_reads(messages, reads, model_get, turn=None, model_json=None):
    """Replay the actual function calls and public Controller results in order."""
    for read in reads:
        call = read["call"]
        fn = call["function"]
        if read["args"]["action"] == "read":
            result = workspace_read(turn["outputs"], turn["taskId"], read["args"]["arguments"])
        else:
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
        content = (model_json(result) if model_json and fn["name"] != "read"
                   else json.dumps(result, ensure_ascii=False))
        messages.append(dict(role="tool", content=content, **link))


def artifact_read(artifacts, args):
    """Replay only exact, complete Controller responses for these small UTF-8 fixtures."""
    candidates = [view for key, view in artifacts.items()
                  if args.get("artifactId", key) == key
                  and args.get("name", view["name"]) == view["name"]
                  and args.get("version", view["version"]) == view["version"]
                  and args.get("taskId") == view["taskId"]]
    if len(candidates) != 1 or not (args.get("name") or args.get("artifactId")):
        return None
    view = candidates[0]
    offset, limit = args.get("offset", 0), args.get("limit", 32768)
    if (type(offset) is not int or type(limit) is not int or not 4 <= limit <= 32768
            or view["truncated"] or (offset and not args.get("version"))):
        return None
    data = view["text"].encode()
    if offset == 0 and len(data) <= limit:
        return view
    # Mirror GetTaskFiles byte ranges only on a verified complete snapshot.
    # A versioned read at EOF succeeds with an empty page.
    if (args.get("action") != "files_read" or view.get("nextOffset") != len(data)
            or not 0 <= offset <= len(data)):
        return None
    try:
        chunk = data[offset:offset + limit].decode()
    except UnicodeDecodeError as exc:
        if exc.reason != "unexpected end of data":
            return None
        chunk = data[offset:offset + exc.start].decode()
    end = offset + len(chunk.encode())
    return dict(view, text=chunk, nextOffset=end, truncated=end < len(data))


def request_usage(result):
    return dict(input=result["prompt_eval_count"], output=result["eval_count"],
                cached=result.get("cached_input_tokens"))


def read_batch(payload, result, read, chat, *, prepared=False, budget=None):
    """Follow read-only batches in one decision, retaining the original call IDs."""
    history = list(payload["messages"])
    reads, errors = [], []
    # With verified views, count actual reads across rounds. Grouping
    # independent reads in a single response must not consume extra budget.
    rounds = budget if budget is not None else (3 if prepared else 1)
    for index in range(rounds):
        calls = result["message"].get("tool_calls") or []
        available = 2 if budget is None else budget - len(reads)
        if not calls or len(calls) > available:
            return result
        responses, rejected = [], []
        for call in calls:
            try:
                fn = call["function"]
                args = json.loads(fn["arguments"]) if isinstance(fn["arguments"], str) else fn["arguments"]
                if not isinstance(args, dict):
                    return result
                if not prepared and not (len(calls) > 1 and fn["name"] == "read") and args.get("action") != "files_read":
                    return result
                response = read(dict(function=dict(fn, arguments=args)))
                if response is None:
                    return result
                if isinstance(response, dict) and response.get("ok") is False and response.get("effect") == "none":
                    rejected.append(dict(call=call, response=response))
                encode = payload.get("task_json", json.dumps) if fn["name"] != "read" else json.dumps
                responses.append(dict(role="tool", tool_call_id=call["id"], content=encode(response)))
            except (KeyError, ValueError, TypeError):
                return result
        assistant = dict(role="assistant", content="", tool_calls=[
            dict(id=c["id"], type="function", function=c["function"]) for c in calls])
        history = [*history, assistant, *responses]
        next_result = chat(dict(payload, messages=history))
        prior = result.get("request_usage") or [request_usage(result)]
        next_result["request_usage"] = [*prior, request_usage(next_result)]
        for field in ("prompt_eval_count", "eval_count"):
            next_result[field] += result[field]
        errors.extend(rejected)
        if errors:
            next_result["native_errors"] = list(errors)
        reads.extend(c for c in calls if not any(e["call"] == c for e in rejected))
        next_result["live_reads"] = list(reads)
        next_result["read_rounds"] = index + 1
        result = next_result
    return result


def local_read(call, turn, groups, command, model_get):
    """Only expose the fixture result for the exact actor, operation and task."""
    fn = call["function"]
    name, args = fn["name"], fn["arguments"]
    if not isinstance(args, dict):
        return None
    if name == "read":
        if set(args) == {"path"} and isinstance(args["path"], str) and args["path"] in turn.get("downloads", {}):
            return {"content": turn["downloads"][args["path"]]}
        return workspace_read(turn.get("outputs"), turn["taskId"], args)
    if groups:
        if name not in groups["GROUPS"]:
            return None
        args = groups["canonical"](name, args)
    elif name != "task":
        return None
    action = args.get("action")
    if os.getenv("AT_EVAL_NATIVE_FEEDBACK") == "1":
        failure = native_feedback(Path(os.environ["AT_MODEL_ASSETS"]), turn, args, command)
        if failure:
            return failure
    if action in {"files_read", "files_get"} and turn.get("artifacts") and args.get("team", "alpha") == "alpha":
        command(args)
        view = artifact_read(turn["artifacts"], args)
        if action == "files_read" or not view:
            return view
        # Model the isolated download receipt for verified UTF-8 fixtures.
        # Only the local read tool can reveal the bytes. Never open a host path.
        if not turn.get("batchViews") or not turn.get("outputs"):
            return None
        data = view["text"].encode()
        digest = hashlib.sha256(data).hexdigest()
        if digest != view["version"] or Path(view["name"]).name != view["name"]:
            return None
        identity = next(k for k, v in turn["artifacts"].items() if v is view)
        path = f"/tmp/agentteams-task-input-{identity}/{view['name']}"
        turn.setdefault("downloads", {})[path] = view["text"]
        return dict(taskId=view["taskId"], name=view["name"], version=view["version"],
                    artifactId=identity, localPath=path, size=len(data), sha256=digest)
    target = args.get("taskId")
    views = ((turn.get("snapshots") or turn.get("batchViews")) if target == turn["taskId"]
             else (turn.get("children") or {}).get(target))
    if (action not in {"get", "files_list"} or not views or action not in views
            or args.get("team", "alpha") != "alpha"):
        return None

    def snapshot(arguments):
        command(arguments)
        return views[action]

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
    if "prepared_text" in bridge:
        return bridge["prepared_text"](prepared)
    return prepared["fact"] + "\n" + json.dumps(bridge["model_context"](prepared["context"]), ensure_ascii=False)


def prepared_leader_context(root, task_id, receipt, artifacts=None, ready=None):
    """Verify the Controller's ready snapshot with the selected revision's actual bridge."""
    bridge = runpy.run_path(str(root / "mcp/common/task_context.py"))
    prepared = bridge["prepare"]("main_task_ready", {"main_task_id": task_id}, receipt)
    if artifacts and "with_ready_evidence" in bridge:
        prepared = bridge["with_ready_evidence"](prepared, lambda args: artifact_read(artifacts, args))
    if ready is not None:
        ready.update(prepared["context"])
    if "prepared_text" in bridge:
        return bridge["prepared_text"](prepared)
    return prepared["fact"] + "\n" + json.dumps(bridge["model_context"](prepared["context"]), ensure_ascii=False)


def native_feedback(root, turn, args, command):
    """Replay real, side-effect-free native errors. Never issue a CLI or network operation."""
    if turn["stage"] == "handoff" and args.get("action") == "plan":
        # Validate without running agt. Deliver only known no-effect failures
        # back to the same model turn. Valid plans still go to the Go handler.
        try:
            command(args)
        except ValueError as exc:
            return dict(ok=False, effect="none", error="invalid_task_arguments",
                        message=f"{exc}. No change was made. Correct the arguments and retry the same operation.")
        return None
    if turn["stage"] not in {"ready", "assignment"} or not turn.get("preparation"):
        return None
    action = args.get("action")
    if action not in {"get", "files_read", "files_list", "files_get", "accept", "reject", "rework", "complete", "submit"}:
        return None
    common = str(root / "mcp/common")
    context = dict(role=turn["role"])
    if turn["stage"] == "ready":
        context.update(completion=turn["taskId"], context=turn["preparation"]["task"])
    else:
        context.update(execution=turn["taskId"], context=turn["preparation"])

    class Dispatched(Exception):
        pass

    def dispatch(arguments):
        command(arguments)
        raise Dispatched()

    sys.path.insert(0, common)
    try:
        from unittest.mock import patch
        import task_native
        # Isolate the evaluator even if its host has a live Controller configured.
        with patch.dict(os.environ, {"AGENTTEAMS_CONTROLLER_URL": ""}):
            task_native.invoke(dict(operation="task", arguments=args, context=context), call=dispatch)
    except Dispatched:
        return None
    except ValueError as exc:
        return dict(ok=False, effect="none", message=str(exc))
    finally:
        sys.path.pop(0)
    return None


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
        # A batch of calls with immutable file IDs may exceed the legacy
        # response length. Set the same allowance on both comparison arms.
        if os.getenv("AT_EVAL_BACKEND") == "dashscope":
            payload["options"]["num_predict"] = int(os.getenv("AT_EVAL_MAX_OUTPUT", "512"))
        instructions = (cli["role_instructions"](skill, role) if "role_instructions" in cli
                        else cli["worker_instructions"](skill) if role == "worker" else skill)
        payload["messages"][0]["content"] = prompt + "\n" + instructions
        if mode == "grouped" and role == "leader":
            groups = runpy.run_path(str(root / "mcp/common/task_groups.py"))
            payload["tools"] = groups["functions"](cli)
        else:
            payload["tools"] = [dict(type="function", function=dict(
                name="task", description=schema["description"], parameters=schema["inputSchema"]))]
    if native and turn.get("outputs"):
        payload["tools"].append(dict(type="function", function=dict(
            name="read", description="Read a local workspace file by absolute path or relative to outputDirectory.",
            parameters=obj(path=string))))
    ready = {}
    if turn.get("preparation"):
        if role == "leader" and turn["stage"] == "ready":
            context = prepared_leader_context(root, turn["taskId"], turn["preparation"], turn.get("artifacts"), ready)
        elif role == "leader" and turn["stage"] == "review":
            common = runpy.run_path(str(root / "mcp/common/task_context.py"))
            child = turn["preparation"]["task"]
            review = common["prepare"]("task_submitted", dict(task_id=turn["taskId"],
                                       main_task_id=child["mainTaskId"], submission_id=child["submissionId"]),
                                       turn["preparation"])
            context = common["prepared_text"](review)
        elif role == "worker":
            context = prepared_worker_context(root, turn["taskId"], turn["preparation"])
        else:
            raise ValueError("Unexpected task receipt")
        if native and os.getenv("AT_EVAL_PREPARED_ORDER") == "context-first":
            # Reproduce hosts that inject the prepared record before the role skill.
            payload["messages"][0]["content"] = "\n".join((prompt, context, instructions))
        else:
            payload["messages"][0]["content"] += "\n" + context
    follow = os.getenv("AT_EVAL_FOLLOW_READS")
    if native and follow in {"1", "catalog", "workspace", "evidence"}:
        bridge = runpy.run_path(str(root / "mcp/common/task_context.py"))
        def model_get(args, read):
            result = bridge["model_get"](args, read)
            if ready and "reuse_ready_evidence" in bridge:
                return bridge["reuse_ready_evidence"](result, ready)
            return result
        if "model_json" in bridge and os.getenv("AT_EVAL_BACKEND") in {"dashscope", "codex"}:
            payload["task_json"] = bridge["model_json"]
        append_reads(payload["messages"], turn.get("reads") or [], model_get, turn, bridge.get("model_json"))
    start = time.monotonic()
    from task_model_backend import chat
    verified = bool(turn.get("batchViews"))
    budget = turn["remainingReads"] if verified else None
    if native and turn.get("snapshots"):
        cli["command"].__globals__["shutil"] = SimpleNamespace(which=lambda key: key)
        # Keep the status/catalog budget and allow one read per verified artifact.
        payload["read_budget"] = budget if verified else 2 + len(turn.get("artifacts") or {})
        payload["read_fixture"] = lambda call: local_read(call, turn, groups, cli["command"], model_get)
    result = chat(payload)
    # Keep single Worker status and workspace responses in the Go loop
    # so a subsequent file publication can still receive its real receipt.
    parallel = len(result["message"].get("tool_calls") or []) > 1
    if native and (turn.get("artifacts") or (verified and parallel)) and os.getenv("AT_EVAL_BACKEND") == "dashscope":
        cli["command"].__globals__["shutil"] = SimpleNamespace(which=lambda key: key)
        result = read_batch(payload, result,
                            lambda c: local_read(c, turn, groups, cli["command"], model_get), chat,
                            prepared=verified or bool(turn.get("children")), budget=budget)
    metrics = dict(input_tokens=result["prompt_eval_count"], output_tokens=result["eval_count"],
                   elapsed_ms=round(1000 * (time.monotonic() - start)))
    if "usage_events" in result:
        metrics["usage_events"] = result["usage_events"]
        metrics["item_types"] = result["item_types"]
    elif os.getenv("AT_EVAL_BACKEND") == "dashscope":
        metrics["request_usage"] = result.get("request_usage") or [request_usage(result)]
    if "native_errors" in result:
        metrics["native_errors"] = result["native_errors"]
    if "live_reads" in result:
        metrics["live_reads"] = result["live_reads"]
        metrics["read_rounds"] = result.get("read_rounds", len(result["live_reads"]))
    if "thread_fingerprint" in result:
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
            if name == "read" and turn.get("outputs"):
                if workspace_read(turn["outputs"], turn["taskId"], answer) is None:
                    raise ValueError("Invalid workspace read")
                metrics["read_args"] = dict(action=name, arguments=answer)
                print(json.dumps(dict(metrics, args=dict(action=name))))
                return
            if groups:
                if name not in groups["GROUPS"] or ("action" in answer and
                        answer["action"] not in groups["GROUPS"][name][0]):
                    raise ValueError("Unknown tool or action")
                answer = groups["canonical"](name, answer)
            elif name != "task":
                raise ValueError("Unknown tool")
            answer = task_defaults(answer)
            if answer.get("action") == "rework" and turn["stage"] in {"ready", "review"}:
                main = (turn.get("preparation") or {}).get("task", {})
                if turn["stage"] == "review":
                    main = turn["children"][main["mainTaskId"]]["get"]["task"]
                children = main.get("acceptedResults", [])
                if not any(c.get("id") == answer.get("taskId") and c.get("submissionId") == answer.get("submissionId")
                           and c.get("mainTaskId") == main["id"] for c in children):
                    raise ValueError("Rework does not identify an accepted submission")
            elif answer.get("taskId") != turn["taskId"]:
                raise ValueError("Missing or incorrect task ID")
            cli["command"].__globals__["shutil"] = SimpleNamespace(which=lambda key: key)
            if follow in {"catalog", "workspace", "evidence"} and answer.get("action") == "files_list":
                if answer.get("team", "alpha") != "alpha":
                    raise ValueError("Incorrect team")
                cli["command"](answer)
                metrics["read_args"] = answer
            elif answer.get("action") == "get" and follow in {"1", "catalog", "workspace", "evidence"}:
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
