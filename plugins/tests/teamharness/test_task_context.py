import copy
import importlib.util
from pathlib import Path
import pytest

ROOT = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("task_context", ROOT / "plugins/teamharness/mcp/common/task_context.py")
context = importlib.util.module_from_spec(spec)
spec.loader.exec_module(context)


def assignment():
    event = {"task_id": "t1", "main_task_id": "main", "delivery_id": "d1"}
    result = {"task": {"id": "t1", "mainTaskId": "main", "status": "in_progress", "assignmentId": "d1", "assignedTo": "canonical-worker-cr"},
              "taskDirectory": "/shared/tasks/t1", "outputDirectory": "/shared/tasks/t1/workspace", "scratchDirectory": "/shared/tasks/t1/workspace/scratch"}
    return event, result


def test_assistant_is_a_verified_control_turn_without_business_task_operations():
    def no_task(_arguments):
        raise AssertionError("assistant reminder must not prepare a business Task")
    assert context.prepare_event({"kind": "assistant_digest"}, no_task) == {}
    with pytest.raises(ValueError):
        context.prepare_event({"kind": "assistant_digest", "task_id": "foreign"}, no_task)


def test_prepared_assignment_uses_backend_canonical_identity():
    event, result = assignment()
    prepared = context.prepare("task_assigned", event, result)
    assert prepared["execution"] == "t1"
    assert prepared["ack"][2:] == ("canonical-worker-cr", "d1")
    assert "exact absolute outputDirectory" in prepared["fact"]
    assert "submit before ending your turn" in prepared["fact"]
    assert "Group independent reads" in prepared["fact"]
    assert "independent review" in prepared["fact"]
    assert "text-only" in prepared["fact"]
    assert "taskId=t1" in prepared["fact"]
    assert "summary" in prepared["fact"] and "files=[]" in prepared["fact"]
    assert "native Task tool" in prepared["fact"]
    assert "JSON array" in prepared["fact"]
    assert "only the deliverables assigned to your node" in prepared["fact"]
    assert "Prefer native file tools for simple reads and writes" in prepared["fact"]


def test_worker_reminder_keeps_exception_paths_and_exact_evidence():
    event, receipt = assignment()
    receipt["task"]["spec"] = "Check report v2 against v1. Keep both."
    receipt["inputs"] = [{"taskId": "source", "files": [
        {"version": version, "name": "report", "artifactId": version}
        for version in ("v1", "v2")]}]
    original = copy.deepcopy(receipt)
    prepared = context.prepare("task_assigned", event, receipt)
    for cue in ("REVISION_NEEDED", "BLOCKED", "handoff", "nextTaskTitles",
                "action=get", "Verify the receipt", "scratchDirectory"):
        assert cue in prepared["fact"]
    assert context.prepared_text(prepared).endswith(context.model_json(original))
    assert receipt == original


def test_task_without_project_accepts_nullable_storage_metadata():
    event, result = assignment()
    event["project_id"] = None  # Persisted planned-node metadata; no Project was selected.
    assert context.prepare("task_assigned", event, result)["execution"] == "t1"
    result["task"]["projectId"] = None
    event.pop("project_id")
    assert context.prepare("task_assigned", event, result)["execution"] == "t1"
    result["task"]["projectId"] = "foreign-project"
    with pytest.raises(ValueError, match="scope changed"):
        context.prepare("task_assigned", event, result)


@pytest.mark.parametrize("field,value", [("id", "other"), ("assignmentId", "stale"), ("status", "submitted"), ("mainTaskId", "other")])
def test_wrong_assignment_fails_closed(field, value):
    event, result = assignment()
    result["task"][field] = value
    with pytest.raises(ValueError):
        context.prepare("task_assigned", event, result)


@pytest.mark.parametrize("field,value", [("outputDirectory", "/other"), ("scratchDirectory", "relative"), ("taskDirectory", "/shared/tasks/other")])
def test_invalid_prepared_directory_fails_closed(field, value):
    event, result = assignment()
    result[field] = value
    with pytest.raises(ValueError):
        context.prepare("task_assigned", event, result)


def test_managed_file_writes_use_prepared_directories(tmp_path):
    output = tmp_path / "tasks" / "t1" / "workspace"
    scratch = tmp_path / "tasks" / "t1" / "scratch"
    output.mkdir(parents=True)
    neighbor = tmp_path / "tasks" / "t11"
    (output / "outside").symlink_to(neighbor)

    for path in ("report.json", str(output / "nested" / "report.json"), str(scratch / "test.log")):
        assert context.task_write_path_allowed(path, output, scratch)
    for path in ("", "../inputs/orders.json", str(neighbor / "report.json"), "outside/report.json"):
        assert not context.task_write_path_allowed(path, output, scratch)


def test_scheduled_check_uses_full_progress_without_masking_blockers():
    event = {"main_task_id": "main", "delivery_id": "d1"}
    task = {"id": "main", "kind": "main", "status": "in_progress",
            "persist": {"delivery": "d1", "generation": "g1", "goal": "Check progress"},
            "nodes": [{"taskId": str(i), "status": "completed"} for i in range(context.NODE_PAGE_SIZE)]}
    task["nodes"].append({"taskId": "last", "status": "in_progress"})
    prepared = context.prepare("task_persist", event, {"task": task})
    assert "1 running step" in prepared["fact"] and "NO_REPLY" in prepared["fact"]
    assert "external check" in prepared["fact"] and "explicit authority" in prepared["fact"]
    task["nodes"][-1]["status"] = "completed"
    fact = context.prepare("task_persist", event, {"task": task})["fact"]
    assert "NO_REPLY" in fact and "resend files" in fact and "new gap" in fact
    task["nodes"][0]["status"] = "blocked"
    assert "NO_REPLY" not in context.prepare("task_persist", event, {"task": task})["fact"]
    task["persist"]["details"] = {"stalled": True}
    fact = context.prepare("task_persist", event, {"task": task})["fact"]
    assert "stalled" in fact and "replacementNodes" in fact
    for state in ("expired", "budget_reached", "usage_unavailable"):
        task["persist"]["state"] = state
        with pytest.raises(ValueError):
            context.prepare("task_persist", event, {"task": task})


def scheduled_check(nodes, **changes):
    task = {"id": "main", "kind": "main", "status": "in_progress", "nodes": nodes,
            "persist": {"delivery": "d1", "generation": "g1", "goal": "Review", **changes}}
    return context.prepare("task_persist", {"main_task_id": "main", "delivery_id": "d1"}, {"task": task})


def test_scheduled_recovery_targets_review_beyond_first_page_before_execution_retry():
    nodes = [{"taskId": str(i), "status": "in_progress"} for i in range(context.NODE_PAGE_SIZE)]
    nodes.append({"taskId": "review-last", "status": "submitted"})
    prepared = scheduled_check(nodes, details={"stalled": True})
    assert prepared["persistTurn"] == {"taskId": "main", "generation": "g1"}
    fact = prepared["fact"]
    assert "review-last" in fact and "recover_review" in fact and "eventId" in fact
    assert "humanApproval" in fact and "retry_execution" not in fact
    assert prepared["context"]["nodes"] == nodes


def test_stalled_execution_requires_receipts_and_does_not_imply_replay():
    nodes = [{"taskId": "step", "status": "in_progress"}]
    live = scheduled_check(nodes)["fact"]
    assert "retry_execution" not in live and "NO_REPLY" in live
    stalled = scheduled_check(nodes, details={"stalled": True})["fact"]
    assert "step" in stalled and "reviewToken" in stalled and "retry_execution" in stalled
    assert "NO_REPLY now" not in stalled and "prior effects" in stalled
    assert "executionGeneration" in stalled and "replay is safe" in stalled


def test_completed_steps_still_require_goal_evidence():
    fact = scheduled_check([{"taskId": "done", "status": "completed"}])["fact"]
    assert "external evidence" in fact and "persist mode off" in fact and "replacementNodes" in fact
    assert "retry_execution" not in fact
    assert context.persist_guidance({"nodes": []}) == ""


def test_stalled_schedule_separates_dependencies_and_never_dispatches():
    nodes = [
        {"taskId": "source", "status": "completed"},
        {"taskId": "busy", "status": "in_progress"},
        {"taskId": "independent", "status": "planned", "dependsOn": ["source"]},
        {"taskId": "waiting", "status": "planned", "dependsOn": ["busy"]},
        {"taskId": "missing", "status": "planned", "acceptedInputIds": ["unknown"]},
    ]
    original = copy.deepcopy(nodes)
    prepared = scheduled_check(nodes, details={"stalled": True, "sequence": 3})
    check = context.model_context(prepared["context"])["persistCheck"]
    assert check["inspectDispatch"] == ["independent"]
    assert check["inspectExecution"] == ["busy"]
    assert check["inspectDependencies"] == ["missing"]
    assert "waiting" not in str(check) and "unknown" not in str(check)
    assert "change strategy" in prepared["fact"] and "dispatch" in prepared["fact"]
    assert "retry_execution" not in prepared["fact"]
    assert nodes == original


def test_stale_stall_hint_cannot_recommend_replay_after_progress():
    import hashlib
    import json

    digest = hashlib.sha256(json.dumps([["t", "assigned"]]).encode()).hexdigest()
    details = {"stalled": True, "sequence": 2, "statusDigest": digest}
    same = scheduled_check([{"taskId": "t", "status": "assigned"}], details=details)
    assert same["context"]["persistCheck"]["inspectExecution"] == ["t"]
    fresh = scheduled_check([{"taskId": "t", "status": "in_progress"}], details=details)
    assert "inspectExecution" not in fresh["context"]["persistCheck"]
    assert fresh["context"]["persist"]["details"] == {"sequence": 2}
    assert details["stalled"] is True and details["statusDigest"] == digest
    assert "stalled" not in fresh["fact"] and "retry_execution" not in fresh["fact"]


def test_persist_summary_bounds_ids_and_keeps_parallel_recovery_visible():
    nodes = [{"taskId": str(i), "status": "submitted"} for i in range(100)]
    nodes += [{"taskId": "active", "status": "assigned"}, {"taskId": "../other", "status": "submitted"}]
    prepared = scheduled_check(nodes, details={"stalled": True, "sequence": 2})
    check = context.model_context(prepared["context"])["persistCheck"]
    assert check["inspectReview"] == ["0", "1", "2"] and check["more"] is True
    assert check["inspectExecution"] == ["active"]
    assert "retry_execution" not in prepared["fact"] and "humanApproval" in prepared["fact"]
    assert "other" not in str(check)


def test_failed_ready_notice_points_to_delivery_and_never_restarts_execution():
    event, result = closure()
    task = result["task"]
    event["delivery_id"] = "delivery"
    task.update(persist={"generation": "gen", "delivery": "delivery"},
                notifications={"ready": {"status": "failed"}})
    prepared = context.prepare("task_persist", event, result)
    assert prepared["context"]["persistCheck"] == {"verifyGoal": True, "readyFailed": True}
    assert "failed" in prepared["fact"] and "retry_execution" not in prepared["fact"]
    assert "persistCheck" not in task and "persistCheck" not in context.model_context(task)


def test_scheduled_decision_only_reads_the_current_main_once():
    calls = []
    task = {"kind": "main", "id": "main", "status": "assigned",
            "nodes": [{"taskId": "old", "status": "in_progress"}],
            "persist": {"generation": "g", "delivery": "d", "details": {"stalled": True}}}
    original = copy.deepcopy(task)

    def call(args):
        calls.append(args)
        return {"task": task}

    prepared = context.prepare_event({"kind": "task_persist", "main_task_id": "main",
                                      "delivery_id": "d", "task_id": "untrusted"}, call)
    assert calls == [{"action": "get", "taskId": "main"}] and task == original
    assert prepared["context"]["persistCheck"]["inspectExecution"] == ["old"]
    assert "action=retry_execution" in prepared["fact"]
    assert "action=amend" in prepared["fact"]


@pytest.mark.parametrize("changes", [{"mode": "off"}, {"generation": None}, {"generation": ""}, {"delivery": "old"}])
def test_inactive_or_unbound_scheduled_turn_fails_closed(changes):
    with pytest.raises(ValueError, match="superseded"):
        scheduled_check([], **changes)


def test_cancellation_takes_precedence_over_queued_persist_delivery():
    task = {"id": "main", "kind": "main", "status": "in_progress", "cancellation": {},
            "persist": {"generation": "g", "delivery": "d"}}
    with pytest.raises(ValueError, match="superseded"):
        context.prepare("task_persist", {"main_task_id": "main", "delivery_id": "d"}, {"task": task})


def test_recovery_review_does_not_treat_missing_artifacts_as_failed_work():
    event = {"task_id": "t1", "main_task_id": "main", "submission_id": "s1"}
    task = {"id": "t1", "mainTaskId": "main", "status": "submitted", "submissionId": "s1",
            "resultStatus": "BLOCKED",
            "candidate": {"id": "s1", "artifacts": [], "reportFile": {"artifactId": "report-s1"}}}
    prepared = context.prepare("task_submitted", event, {"task": task})
    assert prepared["review"] == ("t1", "s1")
    assert "prior receipt" in prepared["fact"]
    assert "assigns nobody" in prepared["fact"]
    assert "replacementSpec and replacementNodes in this same reject" in prepared["fact"]
    assert "dependsOn=[]" in prepared["fact"]
    assert "include replacementSpec now" in prepared["fact"]
    assert "omit replacementSpec" in prepared["fact"]
    task["humanApproval"] = "rejected"
    assert "Human declined" in context.prepare("task_submitted", event, {"task": task})["fact"]


def test_review_binds_exact_public_candidate_and_does_not_claim_business_validation():
    event = {"task_id": "t1", "main_task_id": "main", "submission_id": "s1"}
    result = {"task": {"id": "t1", "mainTaskId": "main", "status": "submitted", "submissionId": "s1",
                       "candidate": {"id": "s1", "artifacts": [], "reportFile": {"artifactId": "report-s1"}}}}
    prepared = context.prepare("task_submitted", event, result)
    assert prepared["review"] == ("t1", "s1")
    assert "not a completed business review" in prepared["fact"]
    for change in ("submission", "candidate", "missing"):
        bad = copy.deepcopy(result)
        if change == "submission": bad["task"]["submissionId"] = "other"
        elif change == "candidate": bad["task"]["candidate"]["id"] = "other"
        else: del bad["task"]["candidate"]
        with pytest.raises(ValueError): context.prepare("task_submitted", event, bad)


def closure():
    event = {"main_task_id": "main"}
    accepted = {"id": "t1", "kind": "execution", "mainTaskId": "main", "status": "completed", "submissionId": "s1",
                "candidate": {"id": "s1", "summary": "Verified result", "artifacts": [], "reportFile": {"artifactId": "report-s1"}},
                "review": {"id": "r1", "submissionId": "s1", "accepted": True, "status": "completed"}}
    result = {"task": {"id": "main", "kind": "main", "status": "in_progress", "nodes": [{"taskId": "t1", "status": "completed"}], "acceptedResults": [accepted]}}
    return event, result


def test_persist_guides_the_leader_without_removing_completion():
    event, result = closure()
    result["task"]["persist"] = {"mode": "follow_up", "goal": "Wait for external confirmation"}
    prepared = context.prepare("main_task_ready", event, result)
    assert prepared["completion"] == "main"
    assert "explicit authority" in prepared["fact"]


def test_closure_requires_all_public_nodes_accepted():
    event, result = closure()
    prepared = context.prepare("main_task_ready", event, result)
    assert prepared["completion"] == "main"
    assert prepared["context"]["acceptedResults"][0]["review"]["id"] == "r1"
    assert "actual deliverables at their current versions" in prepared["fact"]
    assert "use rework" in prepared["fact"]
    assert "independent status and file reads" in prepared["fact"]
    assert "dependent reads" in prepared["fact"]
    assert "freshness or missing facts" in prepared["fact"]
    assert "final deliverable set" in prepared["fact"]
    assert "nodes[].artifacts[].artifactId" in prepared["fact"]
    assert "explicitly pass artifacts: [] for report-only delivery" in prepared["fact"]
    assert "superseded intermediate" in prepared["fact"]
    result["task"]["nodes"][0]["status"] = "submitted"
    with pytest.raises(ValueError): context.prepare("main_task_ready", event, result)


def test_final_acceptance_consumes_exact_handoff_without_inventing_leader_review():
    event, result = closure()
    child = result['task']['acceptedResults'][0]
    del child['review']
    child.update(resultStatus='SUCCESS', handoff={'submissionId': 's1', 'actorName': 'dev', 'actorRole': 'worker'})
    prepared = context.prepare('main_task_ready', event, result)
    assert prepared['completion'] == 'main'
    assert 'review' not in prepared['context']['acceptedResults'][0]
    child['handoff']['submissionId'] = 'other'
    with pytest.raises(ValueError): context.prepare('main_task_ready', event, result)


@pytest.mark.parametrize("change", ["missing", "wrong-task", "wrong-main", "unreviewed", "wrong-candidate", "wrong-review", "duplicate"])
def test_closure_rejects_missing_or_mismatched_accepted_evidence(change):
    event, result = closure()
    task = result["task"]; accepted = task["acceptedResults"][0]
    if change == "missing": del task["acceptedResults"]
    elif change == "wrong-task": accepted["id"] = "other"
    elif change == "wrong-main": accepted["mainTaskId"] = "other"
    elif change == "unreviewed": accepted["review"]["accepted"] = False
    elif change == "wrong-candidate": accepted["candidate"]["id"] = "other"
    elif change == "wrong-review": accepted["review"]["submissionId"] = "other"
    else: task["acceptedResults"].append(copy.deepcopy(accepted))
    with pytest.raises(ValueError): context.prepare("main_task_ready", event, result)


def test_index_preserves_original_and_leaves_full_requirements_on_execution():
    event, result = closure()
    task = result["task"]
    task["spec"] = "Keep all original requirements, including keyboard access."
    task["nodes"][0]["revisionOf"] = "old-id"
    before = copy.deepcopy(task)
    index = context.model_context(context.prepare("main_task_ready", event, result)["context"])
    assert index["spec"] == task["spec"] and "acceptedResults" not in index
    node = index["nodes"][0]
    assert node["delivery"] == "reviewed" and node["revisionOf"] == "old-id"
    assert node["summary"] == "Verified result" and node["reportFile"]["artifactId"] == "report-s1"
    assert task == before
    execution = {"kind": "execution", "id": "t1", "spec": "Unique correction requirements"}
    assert context.model_get({"taskId": node["taskId"]}, lambda args: {"task": execution})["task"] == execution


def test_prepared_inputs_carry_manifest_not_whole_file_previews():
    value = {"task": {"id":"t1","spec":"Your task requirements"}, "inputs":[{"taskId":"upstream","summary":"PASS, head abc", "files":[
        {"name":"page.html","localPath":"/inputs/page.html","sha256":"sha","version":"sha","preview":{"text":"large source"}},
        {"name":"test.md","localPath":"/inputs/test.md","artifactId":"report","preview":{"text":"large report"}}]}]}
    result=context.model_context(value)
    assert result['task']==value['task']
    assert result['inputs'][0]['summary']=='PASS, head abc'
    assert result['inputs'][0]['files'][0]=={'name':'page.html','localPath':'/inputs/page.html','sha256':'sha','version':'sha'}
    assert 'preview' in value['inputs'][0]['files'][0]


def test_assignment_guides_a_single_natural_handoff_without_sending_an_extra_message():
    event, result = assignment()
    result["nextTaskTitles"] = ["反方结辩"]
    prepared = context.prepare("task_assigned", event, result)
    assert context.model_context(prepared["context"])["nextTaskTitles"] == ["反方结辩"]
    assert "handoff" in prepared["fact"] and "nextTaskTitles" in prepared["fact"]
    assert "one natural sentence" in prepared["fact"]


def test_review_waits_for_approval_without_changing_candidate_identity():
    event = {"task_id": "step", "main_task_id": "main", "submission_id": "candidate"}
    task = {"id": "step", "mainTaskId": "main", "status": "submitted", "submissionId": "candidate",
            "humanApproval": "pending",
            "candidate": {"id": "candidate", "artifacts": [], "reportFile": {"artifactId": "report"}}}
    prepared = context.prepare("task_submitted", event, {"task": task})
    assert prepared["review"] == ("step", "candidate")
    assert "ask the Human to approve this candidate once" in prepared["fact"]
    assert "one short yes/no question" in prepared["fact"]
    task["humanApproval"] = "approved"
    assert "Review this exact candidate" in context.prepare("task_submitted", event, {"task": task})["fact"]


def test_input_index_rechecks_only_current_preparation(tmp_path):
    root = tmp_path / 'tasks' / 't1'
    output = root / 'workspace'
    output.mkdir(parents=True)
    source = root / 'inputs/prepare-3/up/file.md'
    source.parent.mkdir(parents=True)
    source.write_text("abc")
    alias = source.parent.parent / "input-1-1"
    alias.hardlink_to(source)
    item = dict(name="file.md", size=3, localPath=str(source), shortPath="../inputs/prepare-3/input-1-1")
    data = dict(taskDirectory=str(root), outputDirectory=str(output), task={"id":"t1"},
                inputs=[dict(readOnly=True, files=[item], taskId="up")])
    assert context.model_context(data)["inputIndex"][0]["path"] == item["shortPath"]
    alias.unlink()
    assert context.input_index(data)[0]["path"] == str(source)
    source.unlink()
    assert not context.input_index(data)[0]["available"]


def test_continuation_reuses_identical_execution_text_only_in_model_view():
    _, receipt = assignment()
    task = receipt["task"]
    task.update(kind="execution", team="alpha", roomId="!work:test",
                title="Approved task", spec="Human scope " * 256, summary="progress")
    receipt["currentExecution"] = dict(task, status="assigned", executionGeneration="2",
                                       recovery={"reviewToken": "current"})
    original = copy.deepcopy(receipt)
    view = context.model_context(receipt)
    prior = view["currentExecution"]
    assert "spec" not in prior and "summary" not in prior and "title" not in prior
    assert prior["status"] == "assigned" and prior["id"] == task["id"]
    assert prior["recovery"] == {"reviewToken": "current"}
    assert prior["executionGeneration"] == "2"
    assert view["task"] == task and original == receipt
    assert context.model_context(view) == view
    receipt["currentExecution"] = task
    assert context.model_context(receipt)["task"] == task


@pytest.mark.parametrize("key", ["id", "assignmentId", "assignedTo", "mainTaskId", "kind", "roomId", "team"])
def test_continuation_keeps_text_when_identity_differs_or_is_incomplete(key):
    _, receipt = assignment()
    task = receipt["task"]
    task.update(kind="execution", team="alpha", roomId="!work:test", spec="Keep this")
    for prior in (dict(task, **{key: "other"}), {k: v for k, v in task.items() if k != key}):
        receipt["currentExecution"] = prior
        assert context.model_context(receipt)["currentExecution"] == prior


def test_continuation_keeps_supplements_and_similar_text():
    _, receipt = assignment()
    task = receipt["task"]
    task.update(kind="execution", team="alpha", roomId="!work:test", spec="v1\nv2", title="A", summary="done")
    receipt["currentExecution"] = dict(task, spec="v1", title="a", summary="done ")
    assert context.model_context(receipt) == receipt


def test_stalled_checks_cover_each_category_beyond_the_first_page():
    nodes = [
        dict(taskId=f"{prefix}-{i}", status=status)
        for prefix, status, size in [("review", "submitted", 8), ("busy", "in_progress", 5),
                                    ("queued", "planned", 4)] for i in range(size)
    ]
    original = copy.deepcopy(nodes)
    for tick in range(3):
        details = {"stalled": True, "sequence": tick + 2}
        turn = scheduled_check(nodes, details=details)
        view = context.model_context(turn["context"])
        check = view["persistCheck"]
        assert check["more"] and len(view["nodes"]) == context.NODE_PAGE_SIZE
        assert check["inspectReview"] == [f"review-{i}" for i in range(8)][tick * 3:tick * 3 + 3]
        for category, prefix, size in [("inspectExecution", "busy", 5), ("inspectDispatch", "queued", 4)]:
            start = (tick % 2) * 3
            assert set(check[category]) == {f"{prefix}-{i}" for i in range(start, min(size, start + 3))}
        assert all(identity in turn["fact"] for identity in check["inspectReview"])
        assert "humanApproval" in turn["fact"] and "retry_execution" not in turn["fact"]
        assert scheduled_check(nodes, details=details) == turn
    assert nodes == original


def test_stall_rotation_resets_on_progress_and_ignores_untrusted_counters():
    nodes = [dict(taskId=f"s{i}", status="submitted") for i in range(7)]
    for details in ({"stalled": True, "sequence": n} for n in (None, "3", [], -10, 2.5)):
        check = scheduled_check(nodes, details=details)["context"]["persistCheck"]
        assert check["inspectReview"] == ["s0", "s1", "s2"]
    stale = {"sequence": 3, "stalled": True, "statusDigest": "changed"}
    nodes[0]["status"] = "completed"
    check = scheduled_check(nodes, details=stale)["context"]["persistCheck"]
    assert "stalled" not in check and check["inspectReview"] == ["s1", "s2", "s3"]


def test_scheduled_projection_keeps_goal_recovery_and_limits_without_observer_hashes():
    details = {"digest": "d" * 64, "done": 3, "total": 4, "sequence": 7, "stalled": True}
    prepared = scheduled_check([dict(taskId="exec", status="assigned")],
                               fingerprint="f" * 64, details=details, tokensUsed=1234,
                               maxTokens=5678, deadline="2030-01-01T00:00:00Z")
    snapshot = prepared["context"]
    original = copy.deepcopy(snapshot)
    view = context.model_context(snapshot)
    assert view["persistCheck"]["inspectExecution"] == ["exec"]
    assert view["persist"] == dict(delivery="d1", generation="g1", goal="Review", tokensUsed=1234,
                                   maxTokens=5678, deadline="2030-01-01T00:00:00Z",
                                   details=dict(done=3, total=4, sequence=7, stalled=True))
    assert snapshot == original
    public = dict(original)
    public.pop("persistCheck")
    assert context.model_context({"task": public})["task"]["persist"] == original["persist"]


@pytest.mark.parametrize("size", [1, 2, 3, 4, 6, 7, 10, 32])
def test_first_read_alone_eventually_visits_every_stalled_target(size):
    nodes = [dict(taskId=f"s{i}", status="assigned") for i in range(size)]
    first = set()
    for i in range(3 * ((size + 2) // 3)):
        check = scheduled_check(nodes, details={"stalled": True, "sequence": 2 + i})["context"]["persistCheck"]
        targets = check["inspectExecution"]
        assert 1 <= len(targets) <= 3 and len(targets) == len(set(targets))
        first.add(targets[0])
    assert first == {node["taskId"] for node in nodes}


def test_compact_preparation_preserves_unicode_whitespace_and_identity():
    import json

    event, result = assignment()
    result['task']['spec'] = '核对  表格，保留 "原文"\n下一行'
    baseline = copy.deepcopy(result)
    first = context.prepared_text(context.prepare("task_assigned", event, result))
    fact, raw = first.split('\n', 1)
    assert json.loads(raw) == context.model_context(result)
    assert '核对  表格' in raw and len(raw) < len(json.dumps(result, ensure_ascii=False))
    assert result == baseline
    event['task_id'] = result['task']['id'] = "second"
    for key in ('taskDirectory', 'outputDirectory', 'scratchDirectory'):
        result[key] = result[key].replace('/t1', '/second')
    second = context.prepared_text(context.prepare("task_assigned", event, result))
    assert second.startswith(fact.replace('taskId=t1', 'taskId=second'))
    assert 'taskId=t1' not in second


def test_compact_get_fetches_every_time_and_preserves_changed_evidence():
    import json

    views = iter([{"version": version, "task": {"id": "t1", "status": state}}
                  for version, state in (("v1", "submitted"), ("v2", "completed"))])
    results = [json.loads(context.model_json(context.model_get({"taskId": "t1"}, lambda _: next(views))))
               for _ in range(2)]
    assert [(v["version"], v["task"]["status"]) for v in results] == [("v1", "submitted"), ("v2", "completed")]


def ready_output(text="Résumé\n"):
    import hashlib

    event, result = closure()
    task = result["task"]
    task["team"] = "sample"
    digest = hashlib.sha256(text.encode()).hexdigest()
    artifact = dict(name="release.txt", artifactId="final", kind="output",
                    version=digest, sha256=digest, size=len(text.encode()))
    task["acceptedResults"][0]["candidate"]["artifacts"].append(artifact)
    return context.prepare("main_task_ready", event, result), dict(
        taskId="t1", name=artifact["name"], version=digest, text=text, truncated=False)


def test_ready_pairs_author_claim_and_exact_file_without_changing_receipt():
    prepared, view = ready_output()
    before = copy.deepcopy(prepared)
    calls = []
    enriched = context.with_ready_evidence(prepared, lambda args: calls.append(args) or view)
    assert calls == [dict(action="files_read", team="sample", taskId="t1", artifactId="final",
                          name="release.txt", version=view["version"], limit=len(view["text"].encode()))]
    node = context.model_context(enriched["context"])["nodes"][0]
    assert node["submissionState"] == "accepted" and node["submissionId"] == "s1"
    assert context.model_context(enriched["context"])["deliveryReview"] == [
        dict(taskId="t1", submissionClaim="Verified result", actualFileContents={"release.txt": view["text"]})]
    assert node["artifacts"][0]["artifactId"] == "final"
    assert prepared == before
    assert "verifiedFileContents" not in context.model_context(enriched["context"])
    assert context.prepared_text(enriched).count("Verified result") == 1


@pytest.mark.parametrize("update", [
    dict(ok=False), dict(sensitive=True), dict(truncated=True), dict(text=""),
    dict(taskId="other"), dict(name="draft.txt"), dict(version="old"), dict(text="123456789"),
])
def test_ready_omits_unverified_text_but_keeps_explicit_reads_available(update):
    prepared, view = ready_output()
    assert context.with_ready_evidence(prepared, lambda _: {**view, **update}) is prepared
    assert context.model_context(prepared["context"])["nodes"][0]["artifacts"][0]["version"] == view["version"]


def test_ready_skips_large_sensitive_and_non_output_references_and_falls_back_on_failure():
    prepared, view = ready_output()
    artifacts = prepared["context"]["acceptedResults"][0]["candidate"]["artifacts"]
    artifacts.extend([{**artifacts[0], **change} for change in (
        dict(sensitive=True), dict(size=4097), dict(kind="intermediate"), dict(sha256="changed"))])
    calls = []

    def unavailable(args):
        calls.append(args)
        raise TimeoutError()

    assert context.with_ready_evidence(prepared, unavailable) is prepared
    assert len(calls) == 1
    assert context.with_ready_evidence({}, unavailable) == {}
    assert len(calls) == 1


def test_refresh_reuses_verified_text_only_on_identical_task_submission_and_file_version():
    prepared, view = ready_output()
    ready = context.with_ready_evidence(prepared, lambda _: view)["context"]
    status = context.model_context(dict(task=prepared["context"]))
    refreshed = context.reuse_ready_evidence(status, ready)
    assert refreshed["task"]["deliveryReview"][0]["actualFileContents"] == {view["name"]: view["text"]}
    assert "deliveryReview" not in status["task"]
    for field in ("id", "team", "roomId", "projectId", "status", "taskId", "submissionId",
                  "artifactId", "name", "version"):
        changed = copy.deepcopy(status)
        task = changed["task"]
        node = task["nodes"][0]
        target = (node["artifacts"][0] if field in {"artifactId", "name", "version"} else
                  node if field in {"taskId", "submissionId"} else task)
        target[field] = "changed"
        assert context.reuse_ready_evidence(changed, ready) == changed


def test_pr_focus_only_on_current_complete_observation():
    nodes = [{"taskId": "done", "status": "completed"}]
    observation = {"complete": True, "delivery": "d1", "unchanged": True}
    def fact():
        return scheduled_check(nodes, pullRequests=observation)["fact"]
    assert "PR 状态无更新" in fact() and "action=rework" in fact()
    observation["complete"] = False
    assert "incomplete" in fact() and "PR 状态无更新" not in fact()
    observation["delivery"] = "old"
    assert "incomplete" not in fact()


def test_complete_pr_probe_indexes_all_targets_without_replaying_reports():
    task = {"kind": "main", "persistCheck": {}, "persist": {
        "delivery": "d", "pullRequests": {"delivery": "d", "complete": True}},
        "nodes": [{"id": str(i), "taskId": str(i), "status": "completed"} for i in range(22)],
        "acceptedResults": [{"id": str(i), "submissionId": f"s{i}", "candidate": {
            "summary": "long report" * 500}} for i in range(22)]}
    projected = context.model_context(task)
    assert projected["nodes"][-1]["submissionId"] == "s21"
    assert "long report" not in context.model_json(projected)
    assert len(task["acceptedResults"]) == 22
    task["persist"]["pullRequests"]["complete"] = False
    assert "long report" in context.model_json(context.model_context(task))


def test_dispatch_probe_never_delegates_external_inspection():
    prepared = scheduled_check([dict(taskId="qa", status="assigned")])
    assert "NO_REPLY" in prepared["fact"] and "Do not delegate polling" in prepared["fact"]
    stalled = scheduled_check([dict(taskId="qa", status="assigned")], details={"stalled": True})
    assert stalled["context"]["persistCheck"]["inspectExecution"] == ["qa"]


def test_ordinary_followup_has_no_persist_turn():
    event = {"main_task_id": "main", "delivery_id": "followup-r", "blocked_step": "leaf"}
    task = {"id": "main", "kind": "main", "status": "in_progress", "nodes": [{"taskId": "leaf", "status": "blocked"}]}
    result = context.prepare("task_persist", event, {"task": task})
    assert "persistTurn" not in result and "replacementNodes" in result["fact"]
    task["nodes"][0]["status"] = "completed"
    with pytest.raises(ValueError):
        context.prepare("task_persist", event, {"task": task})


def test_new_evidence_leaves_decision_to_leader():
    event = dict(main_task_id="main", delivery_id="followup-evidence-test", evidence_step="proposal", evidence_submission="v2")
    task = dict(id="main", kind="main", status="in_progress")
    result = context.prepare("task_persist", event, {"task": task})
    assert "replacementSpec" in result["fact"] and "rework" in result["fact"] and "persistTurn" not in result
    task["status"] = "completed"
    with pytest.raises(ValueError):
        context.prepare("task_persist", event, {"task": task})


def test_review_followup_rechecks_step_without_approving():
    event = dict(main_task_id="main", delivery_id="followup-review-test", review_step="old", review_submission="s1")
    task = dict(id="main", kind="main", status="in_progress", nodes=[dict(taskId="old", status="in_progress")])
    result = context.prepare("task_persist", event, {"task": task})
    assert "Never accept a rejected" in result["fact"] and "persistTurn" not in result
    task["nodes"][0]["status"] = "completed"
    with pytest.raises(ValueError):
        context.prepare("task_persist", event, {"task": task})
