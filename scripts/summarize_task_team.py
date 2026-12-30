"""Compare the verbose logs from two opt-in TestLocalModelTeam runs."""
from collections import Counter
import argparse
import json
from pathlib import Path
import re

CASES = {"parallel", "dependency", "lookup", "ordering", "outage"}
TEXT_CASES = {"copy", "normalize", "sequence"}


def read_counts(turns):
    """Count observed requests, not internal controller prefetches or model inferences."""
    counts = Counter()
    seen = set()
    repeated = 0
    for turn in turns:
        for call in turn["requested_calls"]:
            if not isinstance(call, dict) or not isinstance(call.get("function"), dict):
                continue
            fn = call["function"]
            args = fn.get("arguments") or {}
            if isinstance(args, str):
                try:
                    args = json.loads(args)
                except ValueError:
                    continue
            if not isinstance(args, dict):
                continue
            name = fn.get("name")
            if not isinstance(name, str):
                continue
            action = {"task_status": "get", "read": "read"}.get(name, args.get("action"))
            if not isinstance(action, str):
                continue
            if name not in {"task", "task_files", "task_status", "read"} or action not in {
                "get", "read", "files_list", "files_read", "files_get"
            }:
                continue
            counts[action] += 1
            key = (turn["actor"], turn["stage"], turn.get("round", 0), name, json.dumps(args, sort_keys=True))
            repeated += key in seen
            seen.add(key)
    return dict(counts=counts, exact_repeats=repeated)


def input_breakdown(decision, resumed):
    """Keep unmeasured usage unknown. A read count is not an inference count."""
    total = decision["input_tokens"]
    first = cached = None
    if steps := decision.get("request_usage"):
        if any(sum(s[k] for s in steps) != decision[k + "_tokens"] for k in ("input", "output")):
            raise ValueError("Inconsistent request usage")
        first = steps[0]["input"]
        if all(s.get("cached") is not None for s in steps):
            cached = sum(s["cached"] for s in steps)
    elif events := decision.get("usage_events"):
        if any(events[-1][k] != decision[k + "_tokens"] for k in ("input", "output")):
            raise ValueError("Inconsistent thread usage")
        cached = events[-1].get("cached")
        previous = 0
        for event in events:
            if event.get("last_input") is None or event["input"] - previous != event["last_input"]:
                break
            previous = event["input"]
        else:
            first = events[0]["input"]
    if resumed:
        first = 0
    return dict(initial=first, additional=total - first if first is not None else None,
                cached=cached, uncached=total - cached if cached is not None else None)


def parse(lines, *, require_delivery=False):
    deliveries = 0
    rework_round = 0
    cases = {}
    turns = []
    status = None
    for line in lines:
        entry = re.search(r"actor=(\S+) stage=(\S+) (\{.*\})$", line)
        if entry:
            actor, stage, raw = entry.groups()
            decision = json.loads(raw)
            resumed = any(t["actor"] == actor and t["stage"] == stage and t.get("round", 0) == rework_round
                          for t in turns)
            turns.append({"actor": actor, "stage": stage,
                          "input_breakdown": input_breakdown(decision, resumed),
                          "input": decision["input_tokens"], "output": decision["output_tokens"],
                          "action": decision.get("args", {}).get("action"),
                          "live_reads": decision.get("live_reads", []),
                          "requested_calls": [*decision.get("live_reads", []), *decision.get("tool_calls", [])],
                          "read_rounds": decision.get("read_rounds", len(decision.get("live_reads", []))),
                          "error": decision.get("error")})
            if rework_round:
                turns[-1]["round"] = rework_round
            if decision.get("native_errors"):
                turns[-1]["native_error_count"] = len(decision["native_errors"])
            if turns[-1]["action"] == "rework":
                rework_round += 1
        if re.search(r" DELIVERY status=completed recipient=default artifacts=2$", line):
            deliveries += 1
        if "TEAM case=" in line:
            fields = dict(field.split("=", 1) for field in line.split("TEAM ", 1)[1].split())
            name = fields["case"]
            # Codex replies to requested reads within a single thread. The
            # token counts already cover the thread, including all reads.
            count = sum(1 + t["read_rounds"] for t in turns)
            if name in cases or count != int(fields["turns"]):
                raise ValueError("Duplicate or incomplete trial: " + name)
            cases[name] = {key: int(fields[key]) for key in ("input", "output", "calls", "elapsed_ms")}
            if any(sum(turn[k] for turn in turns) != cases[name][k] for k in ("input", "output")):
                raise ValueError("Inconsistent token accounting: " + name)
            if require_delivery and deliveries != int(fields["success"] == "true"):
                raise ValueError("Inconsistent delivery receipt: " + name)
            deliveries = 0
            rework_round = 0
            reads = read_counts(turns)
            for turn in turns:
                turn.pop("requested_calls")
            cases[name].update(success=fields["success"] == "true", turns=turns, reads=reads)
            turns = []
        if re.match(r"^--- (PASS|FAIL): TestLocalModelTeam ", line):
            status = line.split()[1]
    if set(cases) not in (CASES, TEXT_CASES) or turns or status is None or (require_delivery and deliveries):
        raise ValueError("Expected all five team cases or all three text cases and a final test status")
    return cases


def aggregate_inputs(trials):
    """Weight hits by input tokens. Missing provider counts stay unknown."""
    turns = [t for trial in trials for t in trial["turns"]]
    total = sum(t["input"] for t in turns)
    result = {}
    for key in ("initial", "additional", "cached", "uncached"):
        values = [t["input_breakdown"][key] for t in turns]
        result[key] = sum(values) if values and None not in values else None
    cached = result["cached"]
    result["cache_hit_ratio"] = cached / total if total and cached is not None else None
    return result


def compare(before, after):
    if before.keys() != after.keys():
        raise ValueError("Different team case sets")
    complete = [name for name in before if before[name]["success"] and after[name]["success"]]
    result = {"both_passed": complete,
              "regressions": [k for k in before if before[k]["success"] and not after[k]["success"]],
              "improvements": [k for k in before if not before[k]["success"] and after[k]["success"]]}
    for version, cases in (("before", before), ("after", after)):
        # A status query is neither a failed task nor proof of delivery.
        # Keep final acceptance independent from the number of reads.
        queried = [k for k, c in cases.items() if c["reads"]["counts"].get("get")]
        result[version] = {
            "status_paths": {
                "delivered_after_lookup": [k for k in queried if cases[k]["success"]],
                "unverified_after_lookup": [k for k in queried if not cases[k]["success"]],
                "delivered_without_lookup": [k for k, c in cases.items() if c["success"] and k not in queried],
            },
            "passed": sum(c["success"] for c in cases.values()),
            "comparable_totals": {field: sum(cases[k][field] for k in complete)
                                  for field in ("input", "output", "calls", "elapsed_ms")} if complete else None,
            "cases": cases,
        }
        # A failed early turn is cheap but delivers nothing. Include failed
        # attempts in the cost of achieving a verified delivery on this suite.
        passed = result[version]["passed"]
        reported = sum(c["input"] + c["output"] for c in cases.values())
        failed = sum(c["input"] + c["output"] for c in cases.values() if not c["success"])
        result[version]["reported_usage"] = {
            "total_tokens": reported,
            "failed_case_tokens": failed,
            "tokens_per_delivery": reported / passed if passed else None,
        }
        result[version]["all_input_breakdown"] = aggregate_inputs(cases.values())
        if complete:
            totals = result[version]["comparable_totals"]
            totals["total_tokens"] = totals["input"] + totals["output"]
            totals["input_breakdown"] = aggregate_inputs(cases[k] for k in complete)
            totals["by_actor"] = {}
            totals["by_stage"] = {}
            for name in complete:
                for turn in cases[name]["turns"]:
                    for field in ("actor", "stage"):
                        usage = totals["by_" + field].setdefault(turn[field], {"input": 0, "output": 0})
                        for key in usage:
                            usage[key] += turn[key]
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("before", type=Path)
    parser.add_argument("after", type=Path)
    parser.add_argument("--require-delivery", action="store_true",
                        help="Require exactly one verified final receipt for every reported success")
    args = parser.parse_args()
    print(json.dumps(compare(parse(args.before.read_text().splitlines(), require_delivery=args.require_delivery),
                             parse(args.after.read_text().splitlines(), require_delivery=args.require_delivery)), indent=2))
