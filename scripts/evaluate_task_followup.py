"""Measure a second decision after a status lookup without rewriting first-choice scores."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
from pathlib import Path

from evaluate_task_intents import contract, payload, predict


def followup(system, actions, context, request, model, seed):
    body = payload(system, actions, context, request, model, seed)
    # Replay only the facts already available, unchanged. No success signal,
    # target action, invented identifiers, authority or extra state.
    body["messages"].extend([
        dict(role="assistant", content=json.dumps({"action": "get"})),
        dict(role="user", content="当前记录：" + context),
    ])
    return body


def replay(data, raw, root, version, jobs):
    system, actions = contract(root)
    if hashlib.sha256(raw).hexdigest() != data["suite"] or (
            hashlib.sha256(system.encode()).hexdigest() != data["contracts"][version]):
        raise ValueError("Suite or role instructions changed since the first decision")
    cases = {c["id"]: c for c in json.loads(raw)}
    rows = [r for r in data["cases"] if r[version]["action"] == "get"]
    bodies = [followup(system, actions, cases[r["id"]]["context"], cases[r["id"]]["request"],
                       data["model"], data["seed"]) for r in rows]
    with ThreadPoolExecutor(max_workers=jobs) as pool:
        answers = list(pool.map(predict, bodies))
    return [dict(id=r["id"], expected=r["expected"], first="get", second=a)
            for r, a in zip(rows, answers, strict=True)]


def main():
    import os
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("trial", type=Path)
    parser.add_argument("suite", type=Path)
    parser.add_argument("assets", type=Path)
    parser.add_argument("--version", choices=["before", "after"], required=True)
    parser.add_argument("--jobs", type=int, default=1)
    args = parser.parse_args()
    trial = json.loads(args.trial.read_text())
    if trial.get("backend", "ollama") != os.getenv("AT_EVAL_BACKEND", "ollama"):
        parser.error("Use the same backend as the original trial")
    rows = replay(trial, args.suite.read_bytes(), args.assets, args.version, args.jobs)
    print(json.dumps(dict(model=trial["model"], version=args.version, suite=trial["suite"],
                          contract=trial["contracts"][args.version], cases=rows), indent=2))


if __name__ == "__main__":
    main()
