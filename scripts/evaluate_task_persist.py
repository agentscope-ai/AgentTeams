"""Opt-in scheduled-check diagnostic. All receipts are synthetic. Never execute a generated tool call."""
import argparse
import json
from pathlib import Path
import runpy
import sys
from unittest.mock import Mock, patch

from evaluate_task_native import assess, contract, payload
from task_model_backend import chat


def checks(root, extended=False):
    lib = root / "shared/lib"
    with patch.object(sys, "path", [str(lib), *sys.path]):
        loop = runpy.run_path(str(lib / "task_persist.py"))["PersistLoop"]
        notification = runpy.run_path(str(lib / "task_coordination.py"))["notification"]
    bridge = runpy.run_path(str(root / "plugins/teamharness/mcp/common/task_context.py"))
    goal = "持续跟进各区季度盘点，核实每个区的差异，等需要我确认的地方都确认了再汇总。"
    names = ["华北", "华南", "东北", "西南", "华中", "西北", "华东"]
    own, room = "@lead:test", "!quarter:test"
    # Three sweeps give even a serial caller one first position per item.
    review_ticks = list(range(2, 11 if extended else 5))
    for status, ticks in [("in_progress", [0]), ("submitted", review_ticks)]:
        nodes = [dict(taskId=f"branch-{i}", title=name + "盘点", assignedTo=f"analyst-{i}",
                      status=status) for i, name in enumerate(names)]
        steps = [[n["taskId"], status, f"result-{i}" if status == "submitted" else ""]
                 for i, n in enumerate(nodes)]
        watch = dict(mode="follow_up", generation="watch-1", goal=goal)
        observer = Mock()
        for tick in range(max(ticks) + 1):
            with patch("time.time", return_value=tick * 600):
                loop(observer).inspect(dict(id="quarter", persist=watch, steps=steps, ready=False))
            report = observer.controller.call_args.args[1]
            watch.update(state=report["state"], details=report["details"], fingerprint=report["fingerprint"],
                         delivery=f"watch-1-{tick}", lastWake=f"1970-01-01T{tick // 6:02}:{tick % 6 * 10:02}:00Z")
            assert watch["details"]["sequence"] == tick
            if tick not in ticks:
                continue
            event = dict(id=f"{tick + 1:032x}", kind="task_persist", main_task_id="quarter",
                         delivery_id=watch["delivery"])
            meta = dict(teamharness_coordination=event, sender_id=own, agent_matrix_user_id=own, room_id=room)
            packet = dict(channel_meta=meta, session_id="session",
                          input=[dict(content=[dict(text="Persist check for main Task quarter.")])])
            receipts = {
                "coordination/events/" + event["id"]: dict(actor=own, recipient=own, protocol="task/v1",
                    room_id=room, status="completed", control=packet),
                "tasks/quarter/meta": dict(room_id=room, task_kind="main", status="in_progress", persist=watch),
            }
            wake = notification({"org.agentteams.coordination": packet}, room, own, own, fetch=receipts.__getitem__)
            task = dict(id="quarter", kind="main", title="季度盘点", status="in_progress", planId="regions",
                        team="alpha", roomId=room, nodes=nodes, persist=watch)
            prepared = bridge["prepare_event"](wake["meta"]["teamharness_coordination"], lambda _: {"task": task})
            yield status, tick, prepared["fact"], bridge["model_context"](prepared["context"]), wake["text"]


def trial(root, model, grouped, extended=False):
    assets = root / "plugins/teamharness"
    validate, system, fn = contract(assets)
    groups = runpy.run_path(str(assets / "mcp/common/task_groups.py")) if grouped else None
    for status, tick, fact, snapshot, request in checks(root, extended):
        body = payload(system + "\n" + fact, fn, snapshot, request, model, 42)
        if groups:
            body["tools"] = groups["functions"](runpy.run_path(str(assets / "mcp/common/task_cli.py")))
        reply = chat(body)
        message = reply["message"]
        results = []
        for call in message.get("tool_calls") or []:
            grade = assess({"tool_calls": [call]}, validate, "get", {}, groups=groups)
            args = grade["args"] if isinstance(grade.get("args"), dict) else {}
            results.append(dict(action=grade["action"], taskId=args.get("taskId"),
                                validRead=grade["valid"] and args.get("team", "alpha") == "alpha"))
        yield dict(status=status, sequence=tick, calls=results,
                   silent=not results and (message.get("content") or "").strip() == "NO_REPLY",
                   input=reply["prompt_eval_count"], output=reply["eval_count"],
                   thread=reply.get("thread_fingerprint"))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, required=True, help="Revision with shared/lib and plugins/teamharness")
    parser.add_argument("--model", required=True)
    parser.add_argument("--grouped", action="store_true")
    parser.add_argument("--extended", action="store_true", help="Exercise later checks with unchanged status")
    args = parser.parse_args()
    for row in trial(args.root.resolve(), args.model, args.grouped, args.extended):
        print(json.dumps(row), flush=True)
