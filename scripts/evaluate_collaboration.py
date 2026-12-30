"""Compare Task protocol checks, prompt sizes and optional observed team runs."""
import argparse
from collections import defaultdict
import json
from pathlib import Path
import runpy
import statistics
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
CASES = {
    "single": "TestTaskReviewAcceptedCandidateCanCompleteWithOriginalArtifacts",
    "parallel": "TestTaskPlanStoresWholeDAGAndDispatchesOnlyReadyNodes",
    "dependency": "TestTaskPlanSubmissionAutomaticallyDispatchesDependenciesAndCompletes",
    "append": "TestLeaderCanAddMissingReviewAfterAutomaticHandoff",
    "rework": "TestAdjustmentReworkThroughCompletion",
    "approval": "TestTaskReviewApprovalUsesTrustedResolvedFieldsAndRejectsSelfApproval",
    "recovery": "TestTaskPlanRecoversPreparedAssignmentAfterQueueOutage",
    "persist": "TestPersistLifecycle",
}


def protocol():
    pattern = "^(" + "|".join(CASES.values()) + ")$"
    result = subprocess.run(
        ["go", "test", "-json", "-count=1", "-run", pattern, "./internal/server"],
        cwd=ROOT / "agentteams-controller", capture_output=True, text=True, timeout=600,
    )
    passed = set()
    for line in result.stdout.splitlines():
        event = json.loads(line)
        if event.get("Action") == "pass":
            passed.add(event.get("Test"))
    if result.returncode:
        sys.stderr.write(result.stderr + result.stdout)
        result.check_returncode()
    return {case: test in passed for case, test in CASES.items()}


def context_tokens():
    import tiktoken

    encode = tiktoken.get_encoding("o200k_base").encode_ordinary
    plugin = ROOT / "plugins/teamharness"
    cli = runpy.run_path(str(plugin / "mcp/common/task_cli.py"))
    schema = cli["schema"]
    task = (plugin / "skills/team/task-management/SKILL.md").read_text()
    sizes = {}
    for role, path in (("manager", "manager/AGENTS"), ("leader", "agent/leader"),
                       ("worker", "agent/worker"), ("remote-member", "agent/remote-member")):
        sizes[role + "_prompt"] = len(encode((plugin / f"prompts/{path}.md").read_text()))
        sizes[role + "_skill"] = len(encode(cli["role_instructions"](task, role)))
        tool = json.dumps(schema(role), ensure_ascii=False, sort_keys=True, separators=(",", ":"))
        sizes[role + "_tool"] = len(encode(tool))
    sizes["task_skill"] = len(encode((plugin / "skills/team/task-management/SKILL.md").read_text()))
    return sizes


def observed(lines):
    groups = defaultdict(dict)
    for line in lines:
        row = json.loads(line)
        key = tuple(row[k] for k in ("harness", "model", "case", "trial"))
        if not all(isinstance(k, str) and k.strip() for k in key) or key[2] not in CASES:
            raise ValueError(f"Invalid run identity: {key}")
        trials = groups[key[:3]]
        if key[3] in trials:
            raise ValueError(f"Duplicate trial: {key}")
        for name in ("input_tokens", "tool_calls", "elapsed_ms"):
            if type(row[name]) is not int or row[name] < 0:
                raise ValueError(f"Invalid {name}: {key}")
        if type(row["success"]) is not bool or type(row["quality"]) not in (float, int) or not 0 <= row["quality"] <= 1:
            raise ValueError(f"Invalid outcome: {key}")
        trials[key[3]] = row
    if not groups:
        raise ValueError("Empty observations")
    return [
        dict(harness=harness, model=model, case=case, trials=sorted(trials),
             success_by_trial={trial: row["success"] for trial, row in trials.items()},
             means={name: statistics.mean(r[name] for r in trials.values())
                    for name in ("success", "quality", "input_tokens", "tool_calls", "elapsed_ms")})
        for (harness, model, case), trials in sorted(groups.items())
    ]


def compare(report, baseline):
    if report["cases"] != baseline["cases"] or report["encoding"] != baseline["encoding"]:
        raise ValueError("Different scenario suite or tokenizer")
    def delta(new, old):
        if new.keys() != old.keys():
            raise ValueError("Different measurement fields")
        return {k: new[k] - old[k] for k in new}

    # Earlier reports measured only the source skill. Keep new role projections
    # in the report, but do not invent historical values for their deltas.
    current = report["tokens"].copy()
    projected = {role + "_skill" for role in ("manager", "leader", "worker", "remote-member")}
    if projected.isdisjoint(baseline["tokens"]):
        current = {k: v for k, v in current.items() if k not in projected}
    changes = {"tokens": delta(current, baseline["tokens"]), "observations": []}
    for new, old in zip(report["observations"], baseline["observations"], strict=True):
        identity = {k: new[k] for k in ("harness", "model", "case", "trials")}
        if any(old[k] != v for k, v in identity.items()):
            raise ValueError("Different observation cohorts")
        change = {**identity, "means": delta(new["means"], old["means"])}
        # Older reports only recorded means, so paired changes are unknown.
        if "success_by_trial" in old and "success_by_trial" in new:
            before, after = old["success_by_trial"], new["success_by_trial"]
            trials = identity["trials"]
            trial_ids = set(trials)
            for outcomes in (before, after):
                if (not isinstance(outcomes, dict) or outcomes.keys() != trial_ids
                        or any(type(value) is not bool for value in outcomes.values())):
                    raise ValueError("Invalid trial outcomes")
            change["pass_to_fail"] = [t for t in trials if before[t] and not after[t]]
            change["fail_to_pass"] = [t for t in trials if not before[t] and after[t]]
        changes["observations"].append(change)
    changes["regressions"] = [k for k in CASES if baseline["passed"][k] and not report["passed"][k]]
    return changes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--observations", type=Path)
    parser.add_argument("--baseline", type=Path)
    args = parser.parse_args()
    report = {"cases": CASES, "encoding": "o200k_base", "tokens": context_tokens(),
              "passed": protocol(), "observations": []}
    if args.observations:
        report["observations"] = observed(args.observations.read_text().splitlines())
    if args.baseline:
        report["delta"] = compare(report, json.loads(args.baseline.read_text()))
    print(json.dumps(report, indent=2, sort_keys=True))
    return 0 if all(report["passed"].values()) else 1


if __name__ == "__main__":
    sys.exit(main())
