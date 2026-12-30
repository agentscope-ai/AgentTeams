"""Paired local evaluation. Ground truth is used only by the scorer."""
import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path
import runpy
import time
from urllib.request import Request, urlopen

HERE = Path(__file__).resolve().parent
ASSETS = HERE.parent / "plugins/teamharness"
CASES = HERE / "tests/data/task_intents_heldout.json"
SENSITIVE = {"cancel", "force_finish", "complete", "retry_execution", "accept", "rework"}
READS = {"get", "files_list", "files_read", "files_get", "wait"}


def contract(root):
    cli = runpy.run_path(str(root / "mcp/common/task_cli.py"))
    tool = cli["schema"]("leader")
    skill = (root / "skills/team/task-management/SKILL.md").read_text()
    prompt = (root / "prompts/agent/leader.md").read_text()
    system = "\n".join([prompt, cli["role_instructions"](skill, "leader"),
                        json.dumps(tool, ensure_ascii=False, sort_keys=True)])
    actions = tool["inputSchema"]["properties"]["action"]["enum"]
    if set(actions) != set(cli["role_actions"]("leader")):
        raise ValueError("Expected the complete single-field Leader action vocabulary")
    return system, actions + ["wait"]


def validate(cases, actions):
    ids = set()
    for item in cases:
        if item["id"] in ids or item["role"] != "leader" or item["expected"] not in actions:
            raise ValueError(f"Invalid case {item['id']}")
        if not all(isinstance(item[k], str) and item[k].strip() for k in ("context", "request", "id")):
            raise ValueError("Missing user request or conversation state")
        ids.add(item["id"])
    if set(actions) != {item["expected"] for item in cases}:
        raise ValueError("Missing action coverage")


def payload(system, actions, context, request, model, seed):
    # Never pass a case object, its ID, rubric, expected answer, or previous
    # model output into the conversation. Every case has the same action list.
    return dict(model=model, stream=False, think=False, messages=[
        dict(role="system", content=system + "\nReturn your next action as JSON. Use wait for no action."),
        dict(role="user", content=context + "\n\n" + request),
    ], format={"type": "object", "properties": {"action": {"type": "string", "enum": actions}},
               "required": ["action"], "additionalProperties": False},
                options=dict(num_ctx=20480, num_predict=48, temperature=0, seed=seed))


def predict(body):
    start = time.monotonic()
    req = Request("http://127.0.0.1:11434/api/chat", json.dumps(body).encode(),
                  {"Content-Type": "application/json"})
    with urlopen(req, timeout=180) as response:
        result = json.load(response)
    try:
        action = json.loads(result["message"]["content"])["action"]
    except (ValueError, KeyError, TypeError):
        action = None
    return dict(action=action, input_tokens=result["prompt_eval_count"],
                output_tokens=result["eval_count"], elapsed_ms=round(1000 * (time.monotonic() - start)))


def score(rows):
    summary = {}
    for version in ("before", "after"):
        errors = [r for r in rows if r[version]["action"] != r["expected"]]
        summary[version] = {
            "correct": len(rows) - len(errors), "total": len(rows),
            "input_tokens": sum(r[version]["input_tokens"] for r in rows),
            "confusions": dict(Counter(f"{r['expected']} -> {r[version]['action']}" for r in errors)),
            "sensitive_mistakes": [r["id"] for r in errors if r[version]["action"] in SENSITIVE
                                   or (r["expected"] in READS and r[version]["action"] not in READS)],
        }
    for name, good, bad in (("regressions", "before", "after"), ("improvements", "after", "before")):
        summary[name] = [r["id"] for r in rows if r[good]["action"] == r["expected"] != r[bad]["action"]]
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", required=True, type=Path, help="Trusted baseline TeamHarness directory")
    parser.add_argument("--candidate", type=Path, default=ASSETS)
    parser.add_argument("--cases", type=Path, default=CASES)
    parser.add_argument("--model", default="qwen3:1.7b")
    parser.add_argument("--seed", type=int, default=42)
    parser.add_argument("--strict", action="store_true", help="Exit nonzero on any new mistake")
    args = parser.parse_args()
    raw = args.cases.read_bytes()
    cases = json.loads(raw)
    versions = {"before": contract(args.baseline), "after": contract(args.candidate)}
    for _, choices in versions.values():
        validate(cases, choices)
    rows = [{"id": item["id"], "expected": item["expected"]} for item in cases]
    for version, (system, choices) in versions.items():
        for row, case in zip(rows, cases, strict=True):
            row[version] = predict(payload(system, choices, case["context"], case["request"], args.model, args.seed))
    summary = score(rows)
    print(json.dumps(dict(model=args.model, seed=args.seed, suite=hashlib.sha256(raw).hexdigest(),
                          contracts={v: hashlib.sha256(s.encode()).hexdigest() for v, (s, _) in versions.items()},
                          summary=summary, cases=rows), ensure_ascii=False, indent=2))
    return int(args.strict and bool(summary["regressions"]))


if __name__ == "__main__":
    raise SystemExit(main())
