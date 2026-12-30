"""Run one isolated Ollama turn for TestLocalModelTeam. No shell or network tools."""
import json
import os
from pathlib import Path
import runpy
import sys
import time
from urllib.request import Request, urlopen


def obj(**fields):
    return {"type": "object", "properties": fields, "required": list(fields), "additionalProperties": False}


def main():
    turn = json.load(sys.stdin)
    root = Path(os.environ["AT_MODEL_ASSETS"])
    cli = runpy.run_path(str(root / "mcp/common/task_cli.py"))
    role = turn["role"]
    schema = cli["schema"](role)
    skill = (root / "skills/team/task-management/SKILL.md").read_text()
    prompt = (root / f"prompts/agent/{role}.md").read_text()
    system = "\n".join([prompt, cli["role_instructions"](skill, role), json.dumps(schema, sort_keys=True)])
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
        system += "\nYour response is saved as output.txt. Return its exact content in the output field."
        wire = obj(output=string)
    else:
        system += "\nRespond in JSON with one action and its relevant fields. The host binds task IDs and file references. Use wait for no action."
    message = turn["request"]
    payload = dict(model=os.environ["AT_LOCAL_MODEL"], stream=False, think=False,
                   messages=[dict(role="system", content=system), dict(role="user", content=message)],
                   format=wire, options=dict(num_ctx=20480, num_predict=512, temperature=0, seed=42))
    start = time.monotonic()
    req = Request("http://127.0.0.1:11434/api/chat", json.dumps(payload).encode(),
                  {"Content-Type": "application/json"})
    with urlopen(req, timeout=180) as response:
        result = json.load(response)
    metrics = dict(input_tokens=result["prompt_eval_count"], output_tokens=result["eval_count"],
                   elapsed_ms=round(1000 * (time.monotonic() - start)))
    try:
        answer = json.loads(result["message"]["content"])
        output = answer.pop("output", None)
        if output is not None:
            answer.update(summary=output)
        answer["taskId"] = turn["taskId"]
        if output is None and answer["action"] != "wait":
            if answer["action"] not in cli["role_actions"](role):
                raise ValueError("unauthorized action")
        print(json.dumps(dict(metrics, args=answer)))
    except (ValueError, KeyError, TypeError) as exc:
        print(json.dumps(dict(metrics, error=str(exc))))


if __name__ == "__main__":
    main()
