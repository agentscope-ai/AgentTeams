package server

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUnknownCorrectionAcceptsReplacementWithoutLateDispatch(t *testing.T) {
	for _, action := range []string{"amend", "rework"} {
		t.Run(action, func(t *testing.T) {
			h, store, leader := nativeOperationFixture(t)
			plan := planRequest()
			plan.Nodes = plan.Nodes[:1]
			if w := callPlan(h, leader, plan); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			id := taskPlanExecutionID("alpha", "main", "A")
			submission := submitPlannedCandidate(t, h, store, id, "worker-cr", "Approved output")
			old := taskAmendRequest{Spec: "Old request", Note: "Add review", ReplacementNodes: []taskPlanNode{{ID: "review", AssignedTo: "second-cr", Spec: "Review", DependsOn: []string{}}}}
			original := map[string]any{"action": "amend", "taskId": "main", "spec": old.Spec, "note": old.Note, "replacementNodes": old.ReplacementNodes}
			late := func() *httptest.ResponseRecorder { return callMainAmend(h, leader, old) }
			if action == "rework" {
				original = map[string]any{"action": "rework", "taskId": id, "submissionId": submission, "note": "QA found an upstream defect", "spec": "Keep the interface and correct rounding"}
				late = func() *httptest.ResponseRecorder { return callTaskRework(h, leader, id, submission) }
			}
			begin := func(args map[string]any) map[string]any {
				w, result := callNativeOperation(h, leader, map[string]any{"mode": "begin", "arguments": args})
				if w.Code != 200 {
					t.Fatal(w.Body.String())
				}
				return result
			}
			first := begin(original)
			replacement := map[string]any{}
			for k, v := range original {
				replacement[k] = v
			}
			replacement["spec"] = "Corrected instructions"
			if first["mode"] != "execute" || begin(replacement)["mode"] != "verify" {
				t.Fatal("in-flight operation was displaced")
			}
			if w, _ := callNativeOperation(h, leader, map[string]any{"mode": "unknown", "arguments": original, "operationId": first["operationId"]}); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			if action == "amend" {
				bad := map[string]any{"action": "amend", "taskId": "main", "spec": "bad input", "note": "bad", "replacementNodes": []taskPlanNode{{ID: "review", AssignedTo: "second-cr", Spec: "Review", DependsOn: []string{}, AcceptedInputIDs: []string{"old-execution"}}}}
				if w, result := callNativeOperation(h, leader, map[string]any{"mode": "begin", "arguments": bad}); w.Code != 409 || result["effect"] != "none" {
					t.Fatal("invalid correction admitted")
				}
				if begin(original)["operationId"] != first["operationId"] {
					t.Fatal("invalid correction displaced the original")
				}
			}
			next := begin(replacement)
			if next["mode"] != "execute" || next["operationId"] == first["operationId"] {
				t.Fatalf("replacement denied: %v", next["mode"])
			}
			if w := late(); w.Code != 409 {
				t.Fatalf("late mutation: %d", w.Code)
			}
			if w, _ := callNativeOperation(h, leader, map[string]any{"mode": "begin", "arguments": original}); w.Code != 409 {
				t.Fatal("retired request reentered")
			}
			if action == "amend" {
				corrected := old
				corrected.Spec = "Corrected instructions"
				if w := callMainAmend(h, leader, corrected); w.Code != 200 {
					t.Fatal(w.Body.String())
				}
			} else {
				req := httptest.NewRequest("POST", "/rework", strings.NewReader(fmt.Sprintf(`{"submissionId":%q,"note":"QA found an upstream defect","spec":"Corrected instructions"}`, submission)))
				req.SetPathValue("id", id)
				w := httptest.NewRecorder()
				h.ReworkTask(w, withCaller(req, leader))
				if w.Code != 200 {
					t.Fatal(w.Body.String())
				}
			}
			if begin(replacement)["mode"] != "recovered" {
				t.Fatal("lost replacement receipt")
			}
		})
	}
}
