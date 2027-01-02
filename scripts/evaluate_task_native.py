"""Measure first decisions only. Never dispatch a generated command or infer delivery."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
from types import SimpleNamespace

from task_model_backend import chat

ROOT = Path(__file__).resolve().parent
SUITE = ROOT / "tests/data/task_native_requests.json"


def contract(root):
    cli = runpy.run_path(str(root / "mcp/common/task_cli.py"))
    # Resolve only the executable name for argv construction, never execute it.
    cli["command"].__globals__["shutil"] = SimpleNamespace(which=lambda name: name)
    model_get = runpy.run_path(str(root / "mcp/common/task_context.py")).get("model_get")

    def dry_run(arguments):
        if arguments.get("action") == "get" and model_get:
            # The bridge pages a model view of a full snapshot. The CLI never
            # receives page arguments. Check both layers without issuing I/O.
            def snapshot(args):
                cli["command"](args)
                return {}
            result = model_get(arguments, snapshot)
            if result.get("ok") is False:
                raise ValueError(result["error"])
            return
        cli["command"](arguments)

    schema = cli["schema"]("leader")
    function = dict(name="task", description=schema["description"], parameters=schema["inputSchema"])
    text = (root / "skills/team/task-management/SKILL.md").read_text()
    system = (root / "prompts/agent/leader.md").read_text() + "\n" + (cli["role_instructions"](text, "leader") if "role_instructions" in cli else text)
    return dry_run, system, function


def mcp_tools(root, fn):
    """Discover the Leader surface from this revision's stdio server in isolation."""
    request = json.dumps(dict(jsonrpc="2.0", id=1, method="tools/list")) + "\n"
    raw = subprocess.check_output([sys.executable, "-B", str(root / "mcp/server.py")],
                                  input=request, text=True, timeout=20,
                                  env={"AGENTTEAMS_AGENT_ROLE": "leader", "PATH": os.environ["PATH"]})
    tools = json.loads(raw)["result"]["tools"]
    functions = [dict(name="teamharness__" + t["name"], description=t["description"],
                      parameters=t["inputSchema"]) for t in tools]
    if dict(fn, name="teamharness__task") not in functions:
        raise ValueError("MCP and Leader schema differ")
    return [dict(type="function", function=f) for f in functions]


def sources(receipts, record):
    return receipts["creation_sources"](dict(event_id=record.get("eventId"), room_id=record.get("roomId"),
                                              sender_id=record.get("sender")))


def public_record(receipts, record):
    view = dict(record)
    if frames := sources(receipts, record):
        view.pop("eventId")
        view["inputId"] = frames[0]["inputId"]
    return view


def payload(system, function, record, request, model, seed, history=()):
    return dict(model=model, stream=False, think=False,
                messages=[dict(role="system", content=system + "\n" + json.dumps(record, ensure_ascii=False)),
                          *history, dict(role="user", content=request)],
                tools=[dict(type="function", function=function)],
                options=dict(num_ctx=20480, num_predict=1024, temperature=0, seed=seed))


def assess(message, command, expected, match, record=None, receipts=None, name="task", groups=None):
    calls = message.get("tool_calls") or []
    if not calls:
        return dict(action="wait", valid=expected == "wait", no_call=True)
    if len(calls) != 1:
        return dict(action="multiple", valid=False, count=len(calls), calls=calls)
    fn = calls[0].get("function", {})
    args = fn.get("arguments")
    try:
        if isinstance(args, str):
            args = json.loads(args)
        if groups:
            prefix = name[:-4]
            key = fn.get("name", "").removeprefix(prefix)
            if fn.get("name") != prefix + key or key not in groups["GROUPS"] or not isinstance(args, dict):
                return dict(action=None, valid=False, tool=fn.get("name"), args=args)
            if args.get("action", groups["GROUPS"][key][0][0]) not in groups["GROUPS"][key][0]:
                return dict(action=None, valid=False, tool=fn.get("name"), args=args)
            args = groups["canonical"](key, args)
        elif fn.get("name") != name:
            return dict(action=None, valid=False, tool=fn.get("name"), args=args)
        if not isinstance(args, dict):
            raise ValueError("unexpected tool or arguments")
        bound = args.copy()
        if "_nativeSource" in args:
            raise ValueError("Model supplied a private source")
        if args.get("action") == "create" and record:
            bound["_nativeSource"] = receipts["select_creation_source"](
                sources(receipts, record), args.get("inputId"), args.get("relatedInputIds"))
        command(bound)
    except (ValueError, TypeError, AttributeError, KeyError) as error:
        return dict(action=args.get("action") if isinstance(args, dict) else None,
                    valid=False, error=str(error), args=args)
    missing = [k for k, v in match.items() if k not in args or args[k] != v]
    return dict(action=args["action"], valid=not missing and args["action"] == expected,
                mismatch=missing, args=args)


def first_decision(row):
    """Classify strict grades without treating a read as successful delivery."""
    if row["valid"]:
        return "passed"
    if row.get("no_call"):
        return "no_call"
    if row["action"] == "multiple":
        return "multiple_calls"
    if row["action"] == row["expected"]:
        return "arguments"
    if row["action"] == "get" and not row.get("error"):
        return "status_first"
    return "other"


def decision_changes(before, after):
    """Retain paired changes even when aggregate scores happen to tie."""
    changes = {}
    for left, right in zip(before, after, strict=True):
        if (left["id"], left["expected"]) != (right["id"], right["expected"]):
            raise ValueError("Different cases in paired trial")
        if left["valid"] == right["valid"]:
            continue
        direction = "lost" if left["valid"] else "gained"
        outcome = first_decision(right if left["valid"] else left)
        changes.setdefault(direction, {}).setdefault(outcome, []).append(left["id"])
    return changes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--main", type=Path, help="Also evaluate a separate mainline reference with its original tools")
    parser.add_argument("--baseline", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, default=ROOT.parent / "plugins/teamharness")
    parser.add_argument("--model", required=True)
    parser.add_argument("--jobs", type=int, default=1)
    parser.add_argument("--seed", type=int, default=42)
    parser.add_argument("--cases", type=Path, default=SUITE)
    parser.add_argument("--strict", action="store_true", help="Flag every lost first decision, including status lookups. Does not grade delivery.")
    parser.add_argument("--grouped", action="store_true", help="Evaluate grouped candidate functions before deployment")
    parser.add_argument("--baseline-grouped", action="store_true", help="Use grouped functions for the baseline too")
    parser.add_argument("--mcp", action="store_true", help="Use the namespaced Leader MCP catalog and team prompt")
    args = parser.parse_args()
    raw = args.cases.read_bytes()
    cases = json.loads(raw)
    report = dict(scope="first_decision_only", model=args.model, backend=os.getenv("AT_EVAL_BACKEND", "ollama"),
                  seed=args.seed, mcp=args.mcp, grouped=args.grouped, baseline_grouped=args.baseline_grouped,
                  suite=hashlib.sha256(raw).hexdigest())
    prepared = {}
    revisions = [("before", args.baseline, args.baseline_grouped), ("after", args.candidate, args.grouped)]
    if args.main:
        revisions.append(("main", args.main, False))
    for side, root, grouped in revisions:
        command, system, fn = contract(root)
        actions = fn["parameters"]["properties"]["action"]["enum"]
        if sorted(actions + ["wait"]) != sorted(c["expected"] for c in cases):
            raise ValueError("Need exactly one sample per action")
        receipts = runpy.run_path(str(root / "mcp/common/task_receipt.py"))
        if args.mcp:
            system = (root / "prompts/team/TEAMS.md").read_text().strip() + "\n\n" + system
        tools = mcp_tools(root, fn) if args.mcp else [dict(type="function", function=fn)]
        name = "teamharness__task" if args.mcp else "task"
        groups = None
        if grouped:
            groups = runpy.run_path(str(root / "mcp/common/task_groups.py"))
            cli = runpy.run_path(str(root / "mcp/common/task_cli.py"))
            tools = [t for t in tools if t["function"]["name"] != name]
            tools.extend(groups["functions"](cli, name[:-4]))
        bodies = [dict(payload(system, fn, public_record(receipts, c["record"]), c["request"],
                               args.model, args.seed, c.get("history", [])), tools=tools) for c in cases]
        prepared[side] = command, receipts, name, bodies, system, tools, groups
    # Capture all revisions and requests before making the first network call.
    for side, (command, receipts, name, bodies, system, tools, groups) in prepared.items():
        rows = []
        with ThreadPoolExecutor(max_workers=args.jobs) as pool:
            for c, response in zip(cases, pool.map(chat, bodies), strict=True):
                grade = assess(response["message"], command, c["expected"], c["match"], c["record"], receipts, name, groups)
                rows.append(dict(id=c["id"], expected=c["expected"], **grade,
                                 input_tokens=response["prompt_eval_count"], output_tokens=response["eval_count"]))
        report[side] = dict(rows=rows, contract=hashlib.sha256(json.dumps([system, tools]).encode()).hexdigest(),
                            correct=sum(r["action"] == r["expected"] for r in rows),
                            valid=sum(r["valid"] for r in rows),
                            total_tokens=sum(r["input_tokens"] + r["output_tokens"] for r in rows))
    report["first_decision_changes"] = decision_changes(report["before"]["rows"], report["after"]["rows"])
    # Preserve the legacy strict series for comparison. Annotate all
    # status-first rows, including those already present in both versions.
    for side, _, _ in revisions:
        report[side]["status_first_pending_followup"] = [
            r["id"] for r in report[side]["rows"] if first_decision(r) == "status_first"
        ]
    report["regressions"] = [a["id"] for a, b in zip(report["before"]["rows"], report["after"]["rows"], strict=True)
                             if a["valid"] and not b["valid"]]
    print(json.dumps(report, indent=2, ensure_ascii=False))
    return int(args.strict and bool(report["regressions"]))


if __name__ == "__main__":
    raise SystemExit(main())
