package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestLocalModelTeam is opt-in. Each role has an isolated model conversation.
// Only this in-memory team's allowlisted operations can be dispatched.
func TestLocalModelTeam(t *testing.T) {
	if os.Getenv("AT_LOCAL_MODEL") == "" || os.Getenv("AT_MODEL_ASSETS") == "" {
		t.Skip("requires an explicit evaluation model and TeamHarness asset directory")
	}
	for _, tc := range []struct {
		name, request, first, second string
		chain, outage                bool
	}{
		{"parallel", "Morning sales were 12 and 7, afternoon sales were 21 and 4. I need the total for each shift.", "19", "25", false, false},
		{"dependency", "We sold 8 boxes on Monday and 5 on Tuesday. I need the total boxes first. Then use that figure to work out how many pieces we sold at two per box.", "13", "26", true, false},
		{"lookup", "The receipt says invoice=501 and batch=708. Pull out the invoice number and the batch number separately.", "501", "708", false, false},
		{"ordering", "For shops with prices 42, 17 and 30 I need the cheapest price. For the other group, with prices 75, 64 and 18, I need the highest.", "17", "75", false, false},
		{"outage", "Of 20 seats, 8 are taken. How many are free? Separately, how many people are on the waiting list if 9 signed up yesterday and 5 today?", "12", "14", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native := os.Getenv("AT_EVAL_FUNCTIONS") != ""
			start := time.Now()
			var inputs, outputs, calls, inferences int
			defer func() {
				t.Logf("TEAM case=%s success=%t input=%d output=%d calls=%d turns=%d elapsed_ms=%d", tc.name, !t.Failed(), inputs, outputs, calls, inferences, time.Since(start).Milliseconds())
			}()
			type decision struct {
				Action, Report, Summary, Overview string
				Nodes                             []taskPlanNode
				Artifacts, Files                  []string
			}
			turn := func(role, actor, stage, id, question string) decision {
				t.Helper()
				data, _ := json.Marshal(map[string]string{"role": role, "stage": stage, "taskId": id, "request": question})
				cmd := exec.CommandContext(t.Context(), "python3", "../../../scripts/task_model_turn.py")
				cmd.Stdin = strings.NewReader(string(data))
				raw, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("model %s: %v %s", actor, err, raw)
				}
				var reply struct {
					Args  decision
					Error string
					In    int `json:"input_tokens"`
					Out   int `json:"output_tokens"`
				}
				if err := json.Unmarshal(raw, &reply); err != nil {
					t.Fatal(err, string(raw))
				}
				inferences++
				inputs += reply.In
				outputs += reply.Out
				t.Logf("actor=%s stage=%s %s", actor, stage, raw)
				if reply.Error != "" {
					t.Fatal(reply.Error)
				}
				return reply.Args
			}
			h, store, leader, _ := taskPlanFixture(t)
			const root = "teams/alpha/shared/tasks/"
			read := func(id string) map[string]any {
				record, err := h.coordination.read(t.Context(), root+id+"/meta.json")
				if err != nil {
					t.Fatal(err)
				}
				return record
			}
			goal := tc.request + " Have worker-cr handle the first part and second-cr the second, one file each, just the number. Please send me both files with the two figures."
			roster := "Team: alpha. You are lead-cr. Available staff: worker-cr, second-cr. "
			main := read("main")
			main["spec"] = goal
			putTask(store, root+"main/meta.json", main)
			handoff := roster + "The team has just received this new request. No steps exist yet. Customer: " + goal
			if native || os.Getenv("AT_EVAL_SNAPSHOT") == "1" {
				record := read("main")
				snapshot, err := json.Marshal(map[string]any{
					"task_id": record["task_id"], "task_kind": record["task_kind"],
					"status": record["status"], "tasks": record["tasks"],
				})
				if err != nil {
					t.Fatal(err)
				}
				handoff += "\nCurrent record: " + string(snapshot)
			}
			planning := turn("leader", "lead-cr", "handoff", "main", handoff)
			if planning.Action != "plan" || len(planning.Nodes) != 2 || strings.TrimSpace(planning.Overview) == "" {
				t.Fatal("missing first plan")
			}
			a, b := planning.Nodes[0], planning.Nodes[1]
			deps := []string{}
			if tc.chain {
				deps = append(deps, a.ID)
			}
			if a.AssignedTo != "worker-cr" || b.AssignedTo != "second-cr" || len(a.DependsOn) != 0 || !reflect.DeepEqual(b.DependsOn, deps) {
				t.Fatal("wrong dependency or assignment")
			}
			fault := &taskCreateQueueFailure{Memory: store, fail: tc.outage}
			if tc.outage {
				h.coordination.deps.OSS = fault
			}
			calls++
			if w := callPlan(h, leader, taskPlanRequest{Nodes: planning.Nodes, Overview: planning.Overview}); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			if tc.outage {
				if read(taskPlanExecutionID("alpha", "main", a.ID))["status"] != "prepared" {
					t.Fatal("premature dispatch")
				}
				fault.fail = false
				h.recoverTaskNotifications(t.Context())
				h.recoverTaskNotifications(t.Context())
				entries, _, err := store.ListObjectsRecursive(t.Context(), coordinationPending, "", 100)
				if err != nil || len(entries) != 2 {
					t.Fatal("outage lost or duplicated assignments", err, len(entries))
				}
			}
			var accepted, receipts, artifactIDs []string
			for idx, node := range planning.Nodes {
				id := taskPlanExecutionID("alpha", "main", node.ID)
				child := read(id)
				if child["status"] != "assigned" {
					t.Fatal("execution not assigned", id)
				}
				question := fmt.Sprintf("You are %s. Your workspace for %s is ready. Assignment: %s Customer wants a file containing just the number.", node.AssignedTo, id, node.Spec) + " Original request: " + goal
				if tc.chain && idx == 1 {
					upstream, _, err := h.taskBeginInputs(httptest.NewRequest("GET", "/inputs", nil), root+id+"/meta.json", child, nil)
					if err != nil || len(upstream) != 1 || upstream[0].SubmissionID != receipts[0] || len(upstream[0].Files) != 1 {
						t.Fatal("lost accepted input", err)
					}
					question += " File from worker-cr: " + accepted[0]
				}
				var result decision
				receipt := runPlannedWorker(t, h, store, id, node.AssignedTo, true, func() string {
					result = turn("worker", node.AssignedTo, "produce", id, question)
					if result.Summary == "" {
						t.Fatal("empty file")
					}
					dir := t.TempDir()
					if err := os.WriteFile(dir+"/output.txt", []byte(result.Summary), 0600); err != nil {
						t.Fatal(err)
					}
					content, err := os.ReadFile(dir + "/output.txt")
					if err != nil {
						t.Fatal(err)
					}
					state := fmt.Sprintf("%s\nYour execution is in progress. Your output directory now contains output.txt with %q. No receipt yet.", question, string(content))
					next := turn("worker", node.AssignedTo, "assignment", id, state)
					if native && !reflect.DeepEqual(next.Files, []string{"output.txt"}) {
						t.Fatal("submission did not select the produced file")
					}
					if next.Action != "submit" {
						t.Fatal("missing submission")
					}
					calls++
					return string(content)
				})
				if receipt == "" || read(id)["status"] != "completed" {
					t.Fatal("missing accepted submission")
				}
				if native {
					for _, file := range publicTaskCandidate(read(id)).Artifacts {
						artifactIDs = append(artifactIDs, file.ArtifactID)
					}
				}
				accepted = append(accepted, result.Summary)
				receipts = append(receipts, receipt)
			}
			ready := coordinationMap(coordinationMap(read("main"), "task_notifications"), "ready")
			if ready["recipient"] != "lead-cr" {
				t.Fatal("missing Leader notification")
			}
			delivery := fmt.Sprintf("%sCustomer: %s\nBoth steps are done. Accepted files: worker-cr/output.txt contains %q, second-cr/output.txt contains %q. No delivery yet.", roster, goal, accepted[0], accepted[1])
			if native {
				if len(artifactIDs) != 2 {
					t.Fatal("missing artifacts")
				}
				delivery += fmt.Sprintf("\nMain task ID: main. Artifact IDs in file order: %s, %s.", artifactIDs[0], artifactIDs[1])
			}
			report := turn("leader", "lead-cr", "ready", "main", delivery)
			if accepted[0] != tc.first || accepted[1] != tc.second || report.Action != "complete" || !strings.Contains(report.Report, tc.first) || !strings.Contains(report.Report, tc.second) {
				t.Fatal("incorrect deliverable or final action")
			}
			calls++
			var w *httptest.ResponseRecorder
			if native {
				if len(report.Artifacts) != 2 {
					t.Fatal("incomplete artifact selection")
				}
				w = callTaskComplete(h, leader, report.Report, report.Artifacts...)
			} else {
				w = callTaskCompleteWithOutputs(t, h, leader, report.Report)
			}
			var final struct {
				Task         taskResource
				Notification taskNotificationStatus
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &final) != nil || final.Task.Status != "completed" || len(final.Task.Artifacts) != 2 || final.Notification.Recipient != "default" {
				t.Fatal("completion or artifact failure", w.Body.String())
			}
		})
	}
}
