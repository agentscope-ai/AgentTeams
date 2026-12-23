"""Read-only checks for Manager. Do not print prompts, log bodies or trace payloads."""
import argparse
import ast
import json
from pathlib import Path
import re
import subprocess


def agt(*args):
    try:
        proc = subprocess.run(["agt", *args, "-o", "json"], capture_output=True, timeout=30)
        if proc.returncode:
            code = re.search(rb"HTTP (\d{3})", proc.stderr)
            raise ValueError("HTTP " + code[1].decode() if code else "query failed")
        return json.loads(proc.stdout)
    except (OSError, subprocess.TimeoutExpired, json.JSONDecodeError, UnicodeError) as exc:
        raise ValueError("query unavailable") from exc


def package(directory):
    """Inspect text only. Do not import package code or run its install steps."""
    def read(path):
        if path.is_symlink() or not path.is_file() or path.stat().st_size > 512_000:
            raise ValueError("missing, linked or oversized file")
        return path.read_text(encoding="utf-8")

    root = Path(directory)
    if root.is_symlink():
        raise ValueError("linked directory")
    skill = read(root / "SKILL.md")
    soul = read(root / "SOUL.md") if (root / "SOUL.md").exists() else ""
    lines = [line.strip() for line in soul.splitlines() if len(line.strip()) >= 32]
    repeated = sum(len(line) for line in lines if line in skill)
    scripts = root / "scripts"
    if scripts.is_symlink():
        raise ValueError("linked scripts directory")
    names = set(re.findall(r'\bscripts/([\w.-]+\.(?:py|sh|js|mjs))\b', skill + "\n" + soul))
    missing, unreadable, imports, commands = [], [], set(), set()
    for name in sorted(names):
        path = scripts / name
        if not path.is_file() or path.is_symlink():
            missing.append(name)
        elif name.endswith(".py"):
            try:
                tree = ast.parse(read(path))
            except (ValueError, SyntaxError, RecursionError):
                unreadable.append(name)
                continue
            for node in ast.walk(tree):
                if isinstance(node, ast.Import):
                    imports.update(a.name.split(".")[0] for a in node.names)
                if isinstance(node, ast.ImportFrom) and node.module:
                    imports.add(node.module.split(".")[0])
                if not isinstance(node, ast.Call) or not node.args:
                    continue
                func = node.func
                if (isinstance(func, (ast.Name, ast.Attribute)) and
                        (func.id if isinstance(func, ast.Name) else func.attr) in
                        {"run", "check_call", "check_output", "Popen"}):
                    arg = node.args[0]
                    if isinstance(arg, (ast.Tuple, ast.List)) and arg.elts:
                        arg = arg.elts[0]
                    if isinstance(arg, ast.Constant) and isinstance(arg.value, str):
                        if re.fullmatch(r"[\w./-]+", arg.value):
                            commands.add(arg.value)
                if isinstance(node.func, ast.Attribute):
                    arg = node.args[0]
                    if node.func.attr == "which" and isinstance(arg, ast.Constant):
                        if isinstance(arg.value, str) and re.fullmatch(r"[\w.-]+", arg.value):
                            commands.add(arg.value)
    return dict(skill_chars=len(skill), soul_chars=len(soul), repeated_chars=repeated,
                referenced_scripts=sorted(names), missing_scripts=missing,
                unparsed_scripts=unreadable, python_imports=sorted(imports)[:60],
                command_hints=sorted(commands), runtime_verified=False)


def readiness(team):
    info = agt("get", "teams", team)
    roster = info["workerMembers"]
    workers = {w["name"]: w for w in agt("get", "workers")["workers"]}
    issues, members = [], []
    if not (info.get("admin") or {}).get("name"):
        issues.append("missing admin")
    if not info.get("teamRoomID") or not info.get("leaderDMRoomID"):
        issues.append("room binding incomplete")
    if [m["name"] for m in roster if m["role"] == "team_leader"] != [info.get("leaderName")]:
        issues.append("check leader assignment")
    for member in roster:
        name = member["name"]
        worker = workers.get(name)
        if not worker:
            issues.append(name + " not visible")
            continue
        for key, expected in (("team", team), ("role", member["role"]), ("phase", "Running")):
            if worker.get(key) != expected:
                issues.append(name + " check " + key)
        members.append(dict(name=name, runtime=worker.get("runtime"), model=worker.get("model"),
                            image=worker.get("image") or "default", phase=worker.get("phase"),
                            role=member["role"], assigned=worker.get("skills") or [],
                            soul_chars=len(worker.get("soul") or ""), active_tasks=worker.get("runningTaskCount")))
    return dict(team=team, admin=(info.get("admin") or {}).get("name"), phase=info.get("phase"),
                leader_ready=info.get("leaderReady"),
                ready=info.get("readyWorkers"), expected=info.get("totalWorkers"),
                issues=issues, members=members, skill_loading_verified=False)


# Never return log lines, command arguments, model content or provider error text.
PATTERNS = {
    "dependency": r"modulenotfounderror|cannot find module|command not found|no module named",
    "timeout": r"timed? out|timeout(?:error)?\b",
    "rate_limit": r"too many requests|\b429\b",
    "permission": r"permission denied|forbidden|\b403\b",
    "retry": r"\bretrying\b|\bretry attempt\b",
    "skill_load": r"skill.{0,60}(?:load failed|sync failed|not found)",
}


def metrics(trace):
    rows = trace["observations"]
    models = [o for o in rows if o.get("type") == "GENERATION"]
    tools = [o for o in rows if o.get("type") == "TOOL"]
    # Absence of TOOL spans can also mean missing instrumentation.
    count = (trace.get("metadata") or {}).get("agentteams.tool_calls")
    if type(count) is not int or count < 0:
        count = len(tools) if tools else None
    tokens = []
    for model in models:
        usage = model.get("usage") or model.get("usageDetails") or {}
        total = usage.get("total")
        if type(total) is int and total > 0 and usage.get("unit", "TOKENS") == "TOKENS":
            tokens.append(total)
    return dict(generations=len(models) or None, tools=count, tool_spans=len(tools),
                error_spans=sum(o.get("level") == "ERROR" for o in rows),
                known_tokens=sum(tokens) if tokens else None, with_usage=len(tokens))


def diagnose(team, since, limit, agent=None, main_task=None):
    members = {m["name"] for m in agt("get", "teams", team)["workerMembers"]}
    if agent and agent not in members:
        raise ValueError("agent outside team")
    args = ["tracing", "--team", team, "--since", since, "--limit", str(limit)]
    if agent:
        args.extend(["--agent", agent])
    result = dict(team=team, since=since, turns=[], gaps=[], recent_worker_logs={})
    try:
        page = agt(*args)
        result["available"] = page["meta"]["totalItems"]
        if result["available"] > len(page["data"]):
            result["gaps"].append("latest page only")
        for row in page["data"]:
            worker = row["userId"]
            if worker not in members or (agent and worker != agent):
                result["gaps"].append("unmatched member")
                continue
            if main_task and "main_task:" + main_task not in (row.get("tags") or []) and (
                row.get("metadata") or {}).get("agentteams.main_task.id") != main_task:
                continue
            try:
                detail = agt("tracing", "show", row["id"])
                if detail["id"] != row["id"] or detail["userId"] != worker:
                    raise ValueError("trace identity changed")
                result["turns"].append(dict(agent=worker, at=row["timestamp"], id=row["id"],
                                            **metrics(detail)))
            except ValueError as exc:
                result["gaps"].append("trace detail: " + str(exc))
                break
        if not result["turns"]:
            result["gaps"].append("no matching turns in sample")
    except ValueError as exc:
        result["gaps"].append("tracing: " + str(exc))
    targets = [agent] if agent else sorted(members)
    if len(targets) > 8:
        result["gaps"].append("select an agent for logs beyond the first 8 workers")
    for worker in targets[:8]:
        try:
            logs = agt("logs", "worker", worker, "--since", since, "--tail", "200")
            lines = logs["text"].splitlines()
            hits = {key: sum(bool(re.search(pattern, line, re.I)) for line in lines)
                    for key, pattern in PATTERNS.items()}
            result["recent_worker_logs"][worker] = dict(
                lines=len(lines), truncated=logs.get("truncated"),
                matching_lines={k: v for k, v in hits.items() if v})
        except ValueError as exc:
            result["gaps"].append(worker + " logs: " + str(exc))
    return result


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    modes = cli.add_subparsers(dest="mode", required=True)
    modes.add_parser("package").add_argument("directory")
    modes.add_parser("ready").add_argument("team")
    diagnosis = modes.add_parser("diagnose")
    diagnosis.add_argument("team")
    diagnosis.add_argument("--since", default="1h")
    diagnosis.add_argument("--limit", type=int, choices=range(1, 21), default=8)
    diagnosis.add_argument("--agent")
    diagnosis.add_argument("--main-task")
    args = cli.parse_args()
    try:
        if args.mode != "package" and args.team.startswith("-"):
            cli.error("invalid team")
        if args.mode == "package":
            result = package(args.directory)
        elif args.mode == "ready":
            result = readiness(args.team)
        else:
            result = diagnose(args.team, args.since, args.limit, args.agent, args.main_task)
    except (KeyError, ValueError, TypeError, OSError, AttributeError) as exc:
        cli.exit(1, "Check failed: " + (str(exc) if type(exc) is ValueError else "unavailable or unexpected data") + "\n")
    print(json.dumps(result, ensure_ascii=False))


if __name__ == "__main__":
    main()
