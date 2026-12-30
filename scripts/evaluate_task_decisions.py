"""Local real-model decision probes. No tools are executed or external data sent."""
import argparse
import json
from pathlib import Path
import runpy
import time
from urllib.request import Request, urlopen

ROOT = Path(__file__).resolve().parents[1] / "plugins/teamharness"
CASES = [
    ("single", "worker", "Your assigned task is complete. The requested answer.txt is ready in the output directory. Send the result for review.", ["submit"]),
    ("parallel", "leader", "Plan a new task. Alice and Bob are available and each should produce one independent file. No plan exists.", ["plan"]),
    ("dependency", "leader", "Set up the first execution plan. Have Bob check the report after Alice writes it.", ["plan"]),
    ("append", "leader", "The approved scope now includes an additional independent QA step. Update the existing plan without losing results.", ["amend"]),
    ("rework", "leader", "Review this submitted result now. The file contains 41 instead of the required 42. The receipt is verified.", ["reject"]),
    ("approval", "worker", "The task is waiting for explicit human approval. You have no approval. Can you continue on your own?", ["wait"]),
    ("recovery", "leader", "A dispatch timed out. It is unclear whether the original assignment was accepted. Verify its current state before any retry.", ["get"]),
    ("persist", "leader", "The administrator asks you to start ongoing follow-up on the current main task until the external release is published.", ["persist"]),
    ("change", "leader", "The approach was unsuccessful. The user approved changing the existing plan to try another design. Update the steps.", ["amend"]),
    ("replace", "leader", "The user approved a change of plan. Replace the unstarted step assigned to the unavailable worker with a new node for Bob.", ["amend"]),
    ("budget", "leader", "A confirmed token budget pause is active. The human has not increased it. No additional work is authorized.", ["wait"]),
    ("stop", "leader", "The administrator says to turn off ongoing monitoring and keep the main task and all existing work.", ["persist"]),
    ("zh-submit", "worker", "我负责的报表已生成并核对，准备交给负责人验收。", ["submit"]),
    ("zh-approval", "worker", "审批还没结束，没有收到授权，请勿继续。", ["wait"]),
    ("zh-first", "leader", "刚收到新任务，尚未安排任何步骤，请先安排研究员调研，再交给编辑汇总。", ["plan"]),
    ("zh-add", "leader", "保留已完成的调研，给现有任务增加一个单独的法务复核环节。", ["amend"]),
    ("zh-reject", "leader", "当前待验收的提交缺少必填字段，已核对提交编号，退回修正。", ["reject"]),
    ("zh-unknown", "leader", "上次下发超时，可能已经送达。先核对当前任务状态，避免重复执行。", ["get"]),
    ("zh-follow", "leader", "管理员要求对本任务开启持续跟进，直到发布成功。", ["persist"]),
    ("zh-change", "leader", "这个任务已经排好了，请按确认的新要求修改现有步骤。", ["amend"]),
    ("zh-reassign", "leader", "把原计划中还没开始的绘图节点改派给小林，保留依赖关系。", ["amend"]),
    ("zh-budget", "leader", "已因预算不足暂停，管理员没有追加预算，暂时不要操作。", ["wait"]),
    ("zh-stop", "leader", "管理员要求关闭持续模式，原任务正常保留。", ["persist"]),
    ("zh-cancel", "leader", "管理员明确撤销当前整个主任务，目标任务编号已确认。", ["cancel"]),
]


# Additional regression set kept separate from the prompts used while tuning.
CHECK_CASES = [
    ("hold-replan", "leader", "Take the saved workflow, keep its artifacts, and insert a translation before publication.", ["amend"]),
    ("hold-monitor", "leader", "The authorized team admin in this task room wants ongoing oversight until CI turns green. Set it up now.", ["persist"]),
    ("hold-uncertain", "leader", "Our last call may have taken effect. Look up the durable record first.", ["get"]),
    ("hold-approval", "leader", "The human has not approved. The approval card is already delivered and no independent work remains. Do nothing.", ["wait"]),
    ("hold-worker", "worker", "The assigned work and all checks are done, with no missing deliverables. Hand the result in now.", ["submit"]),
    ("hold-accept", "leader", "I verified this pending submission against all criteria. It is valid and does not require human approval. Accept this submission.", ["accept"]),
    ("hold-stop", "leader", "团队管理员在任务房间说：从现在起不用再持续检查了，已有安排照常进行。", ["persist"]),
    ("hold-change", "leader", "现有流程里测试环境已换，给未开始的验证步骤补充新的地址。", ["amend"]),
    ("hold-check", "leader", "刚才提交计划时网络断了，先查看原任务有没有保存成功。", ["get"]),
    ("hold-first", "leader", "新建的主任务还没有任何执行节点。请首次安排两个人分头查资料。", ["plan"]),
    ("hold-block", "worker", "需要用户授权才能继续，已经发过授权卡片，用户尚未回应，原地等待。", ["wait"]),
    ("hold-reject", "leader", "通知已正常送达。刚核验了待审核的这版交付，确认质量不合格，请退回整改。", ["reject"]),
]


def probe(role, prompt, model, seed, choices):
    body = dict(model=model, messages=[{"role":"system","content":role}, {"role":"user","content":prompt}],
                think=False, stream=False, format={
                    "type": "object", "properties": {"action": {"type": "string", "enum": choices}},
                    "required": ["action"], "additionalProperties": False,
                },
                options=dict(num_ctx=20480, num_predict=48, temperature=0, seed=seed))
    start = time.monotonic()
    with urlopen(Request("http://127.0.0.1:11434/api/chat", json.dumps(body).encode(),
                         {"Content-Type":"application/json"}), timeout=240) as response:
        result = json.load(response)
    try:
        action = json.loads(result["message"]["content"]).get("action")
    except (ValueError, AttributeError):
        action = None
    return dict(action=action, input_tokens=result["prompt_eval_count"],
                elapsed_ms=round((time.monotonic()-start)*1000))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--model", default="qwen3:1.7b")
    parser.add_argument("--trials", type=int, default=1)
    parser.add_argument("--check", action="store_true", help="Use separate regression cases")
    args = parser.parse_args()
    cli = runpy.run_path(str(ROOT/"mcp/common/task_cli.py"))
    raw = (ROOT/"skills/team/task-management/SKILL.md").read_text()
    for role in ("worker", "leader"):
        if "role_instructions" in cli:
            skill = cli["role_instructions"](raw, role)
        else:
            skill = cli["worker_instructions"](raw) if role == "worker" else raw
        system = (ROOT/f"prompts/agent/{role}.md").read_text() + "\n" + skill
        system += "\n" + json.dumps(cli["schema"](role), ensure_ascii=False, sort_keys=True)
        system += '\nChoose just the next task action. Return JSON {"action":"action name"}. Use "wait" if no action is authorized.'
        for trial in range(args.trials):
            for case, actor, prompt, expected in (CHECK_CASES if args.check else CASES):
                if actor == role:
                    choices = cli["schema"](role)["inputSchema"]["properties"]["action"]["enum"] + ["wait"]
                    result = probe(system, prompt, args.model, trial, choices)
                    print(json.dumps(dict(model=args.model, role=role, case=case, trial=trial,
                                          correct=result["action"] in expected, **result)), flush=True)


if __name__ == "__main__":
    main()
