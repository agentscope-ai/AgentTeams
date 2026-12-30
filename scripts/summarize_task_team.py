"""Compare the verbose logs from two opt-in TestLocalModelTeam runs."""
import argparse
import json
from pathlib import Path
import re

CASES = {"parallel", "dependency", "lookup", "ordering", "outage"}


def parse(lines):
    cases = {}
    turns = []
    status = None
    for line in lines:
        entry = re.search(r"actor=(\S+) stage=(\S+) (\{.*\})$", line)
        if entry:
            actor, stage, raw = entry.groups()
            decision = json.loads(raw)
            turns.append({"actor": actor, "stage": stage,
                          "input": decision["input_tokens"], "output": decision["output_tokens"],
                          "action": decision.get("args", {}).get("action"),
                          "live_reads": decision.get("live_reads", []),
                          "read_rounds": decision.get("read_rounds", len(decision.get("live_reads", []))),
                          "error": decision.get("error")})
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
            cases[name].update(success=fields["success"] == "true", turns=turns)
            turns = []
        if re.match(r"^--- (PASS|FAIL): TestLocalModelTeam ", line):
            status = line.split()[1]
    if set(cases) != CASES or turns or status is None:
        raise ValueError("Expected all five team cases and a final test status")
    return cases


def compare(before, after):
    complete = [name for name in before if before[name]["success"] and after[name]["success"]]
    result = {"both_passed": complete,
              "regressions": [k for k in before if before[k]["success"] and not after[k]["success"]],
              "improvements": [k for k in before if not before[k]["success"] and after[k]["success"]]}
    for version, cases in (("before", before), ("after", after)):
        result[version] = {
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
        if complete:
            totals = result[version]["comparable_totals"]
            totals["total_tokens"] = totals["input"] + totals["output"]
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
    args = parser.parse_args()
    print(json.dumps(compare(parse(args.before.read_text().splitlines()),
                             parse(args.after.read_text().splitlines())), indent=2))
