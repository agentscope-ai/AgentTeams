package server

import (
	"encoding/json"
	"testing"
	"time"
)

func TestNewEvidenceReopensLeaderDecision(t *testing.T) {
	h, store, leader, _ := taskPlanFixtureWithStatus(t, true)
	ctx := t.Context()
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	const root = "teams/alpha/shared/tasks/"
	const key = root + "main/meta.json"
	main, _ := h.coordination.read(ctx, key)
	nodes := main["tasks"].([]any)
	a, b := nodes[0].(map[string]any), nodes[1].(map[string]any)
	ak, bk := root+a["task_id"].(string)+"/meta.json", root+b["task_id"].(string)+"/meta.json"
	proposal, _ := h.coordination.read(ctx, ak)
	proof, _ := h.coordination.read(ctx, bk)
	now := time.Now().UTC()
	a["status"], a["decision_class"] = "in_progress", "r1"
	b["status"], b["submission_id"] = "completed", "proof"
	approval := map[string]any{"kind": "approval", "submissionId": "candidate", "resolved": false}
	proposal["status"], proposal["decision_class"], proposal["submission_id"], proposal["result_status"] = "submitted", "r1", "candidate", "SUCCESS_WITH_NOTES"
	proposal["submitted_at"], proposal["attention"] = now.Format(time.RFC3339Nano), []any{approval}
	proof["status"], proof["submission_id"], proof["result_status"] = "completed", "proof", "SUCCESS_WITH_NOTES"
	proof["task_handoff"] = map[string]any{"submissionId": "proof", "actorName": "second-cr", "actorRole": "worker"}
	save := func(k string, o any) []byte {
		data, _ := json.Marshal(o)
		if err := store.PutObject(ctx, k, data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	save(ak, proposal)
	proof["submitted_at"] = now.Add(-time.Minute).Format(time.RFC3339Nano)
	save(bk, proof)
	if len(h.newerEvidence(ctx, key, main, proposal)) != 0 {
		t.Fatal("prior results must not wake Leader")
	}
	proof["submitted_at"] = now.Add(time.Minute).Format(time.RFC3339Nano)
	save(bk, proof)
	body := save(key, main)
	h.recoverLeaderFollowup(ctx, key, body, now.Add(2*time.Minute))
	got, _ := h.coordination.read(ctx, key)
	delivery := evidenceID(main, a["task_id"].(string), "candidate")
	notice := coordinationMap(coordinationMap(got, "task_notifications"), delivery)
	if len(notice["evidence_results"].([]any)) != 1 || !currentInspection(got, delivery) || notice["status"] != "queued" {
		t.Fatalf("no evidence inspection: %v", notice)
	}
	before, _ := store.GetObject(ctx, key)
	h.recoverLeaderFollowup(ctx, key, before, now.Add(time.Hour))
	after, _ := store.GetObject(ctx, key)
	if string(before) != string(after) {
		t.Fatal("duplicate wake")
	}
	got["tasks"].([]any)[1].(map[string]any)["submission_id"] = "newer"
	if currentInspection(got, delivery) {
		t.Fatal("stale inspection")
	}
	proposal["reviewed_at"] = now.Format(time.RFC3339Nano)
	supersedeApproval(proposal)
	if approval["resolved"] != true || humanReviewState(proposal) == "approved" {
		t.Fatal("obsolete approval was not retired safely")
	}
}

func TestRejectSupersedesOnlyCurrentPendingApproval(t *testing.T) {
	h, store, leader, submission := taskReviewFixture(t)
	const key = "teams/alpha/shared/tasks/t1/meta.json"
	child, _ := h.coordination.read(t.Context(), key)
	child["decision_class"] = "r1"
	child["attention"] = []any{
		map[string]any{"kind": "approval", "submissionId": submission, "resolved": false},
		map[string]any{"kind": "approval", "submissionId": "other", "resolved": false},
	}
	putTask(store, key, child)
	if w := callTaskReview(h, leader, submission, "Revise proposal against the new evidence", false); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	child, _ = h.coordination.read(t.Context(), key)
	rows := child["attention"].([]any)
	current := rows[0].(map[string]any)
	if current["resolved"] != true || current["resolvedVia"] != "superseded" || current["decision"] != nil || rows[1].(map[string]any)["resolved"] != false {
		t.Fatal(rows)
	}
}

func TestApprovalInboxTracksExactProposal(t *testing.T) {
	card := map[string]any{"room_id": "room", "event_id": "$approval", "submission_id": "v1"}
	task := map[string]any{"room_id": "room", "submission_id": "v1", "title": "Design", "status": "submitted",
		"attention":          []any{map[string]any{"kind": "approval", "question": reviewApprovalQuestion, "submissionId": "v1", "resolved": false}},
		"task_notifications": map[string]any{"submitted": map[string]any{"review_card": card}}}
	row := func() teamAttentionRow { return taskAttentionRows(task, "team", "id", time.Now())[0] }
	if r := row(); r.EventID == nil || *r.EventID != "$approval" || r.Resolved || r.Question == reviewApprovalQuestion {
		t.Fatal(r)
	}
	card["submission_id"] = "v2"
	if row().EventID != nil {
		t.Fatal("linked another proposal")
	}
	task["status"] = "revision"
	task["task_review"] = map[string]any{"submissionId": "v1", "accepted": false}
	if r := row(); !r.Resolved || r.ResolvedVia == nil || *r.ResolvedVia != "superseded" {
		t.Fatal(r)
	}
}
