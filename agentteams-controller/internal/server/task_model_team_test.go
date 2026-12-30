package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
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
			named := os.Getenv("AT_EVAL_NAMED_FILES") == "1"
			if named && !native {
				t.Fatal("named files require native function calls")
			}
			start := time.Now()
			var inputs, outputs, calls, inferences int
			defer func() {
				t.Logf("TEAM case=%s success=%t input=%d output=%d calls=%d turns=%d elapsed_ms=%d", tc.name, !t.Failed(), inputs, outputs, calls, inferences, time.Since(start).Milliseconds())
			}()
			type decision struct {
				Action, Report, Summary, Overview, Filename, Status, Handoff string
				Nodes                                                        []taskPlanNode
				Artifacts, Files                                             []string
			}
			h, store, leader, _ := taskPlanFixture(t)
			mode := os.Getenv("AT_EVAL_FOLLOW_READS")
			evidence := mode == "evidence"
			workspaceReads := mode == "workspace" || evidence
			catalogReads := mode == "catalog" || workspaceReads
			follow := mode == "1" || catalogReads
			if follow && !native {
				t.Fatal("read follow-ups require native function calls")
			}
			nativeReceipts := os.Getenv("AT_EVAL_PUBLIC_CONTEXT") == "native"
			if workspaceReads && !nativeReceipts {
				t.Fatal("workspace reads require native preparation")
			}
			if nativeReceipts && !native {
				t.Fatal("native preparation requires native functions")
			}
			preparations := map[string]json.RawMessage{}
			localFiles := map[string]map[string]string{}
			verified := map[string]json.RawMessage{}
			turn := func(role, actor, stage, id, question string) decision {
				t.Helper()
				snapshot := func(catalog bool) json.RawMessage {
					caller := leader
					if role == "worker" {
						caller = &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: actor, Team: "alpha"}
					}
					r := httptest.NewRequest("GET", "/api/v1/tasks/"+id, nil)
					r.SetPathValue("id", id)
					w := httptest.NewRecorder()
					if catalog {
						h.GetTaskFiles(w, withCaller(r, caller))
					} else {
						h.GetTaskResource(w, withCaller(r, caller))
					}

					if w.Code != 200 {
						t.Fatalf("task read %d: %s", w.Code, w.Body.String())
					}
					return json.RawMessage(w.Body.Bytes())
				}
				// The Codex transport keeps a dynamic tool call open. Prepare read-only
				// replies for this fixed actor and ID, unseen until explicitly requested.
				var available map[string]json.RawMessage
				if follow && os.Getenv("AT_EVAL_BACKEND") == "codex" && stage != "produce" {
					available = map[string]json.RawMessage{"get": snapshot(false)}
					if catalogReads {
						available["files_list"] = snapshot(true)
					}
				}
				var artifacts map[string]json.RawMessage
				if evidence && stage == "ready" {
					artifacts = verified
				}
				var reads []map[string]any
				for {
					data, err := json.Marshal(map[string]any{"artifacts": artifacts, "outputs": localFiles[id], "preparation": preparations[id], "snapshots": available, "reads": reads, "role": role, "stage": stage, "taskId": id, "request": question})
					if err != nil {
						t.Fatal(err)
					}
					cmd := exec.CommandContext(t.Context(), "python3", "../../../scripts/task_model_turn.py")
					cmd.Stdin = strings.NewReader(string(data))
					raw, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("model %s: %v %s", actor, err, raw)
					}
					var reply struct {
						Args       decision
						ReadRounds int               `json:"read_rounds"`
						LiveReads  []json.RawMessage `json:"live_reads"`
						ToolCalls  []json.RawMessage `json:"tool_calls"`
						ReadArgs   json.RawMessage   `json:"read_args"`
						Error      string
						In         int `json:"input_tokens"`
						Out        int `json:"output_tokens"`
					}
					if err := json.Unmarshal(raw, &reply); err != nil {
						t.Fatal(err, string(raw))
					}
					inferences += 1 + reply.ReadRounds
					calls += len(reply.LiveReads)
					inputs += reply.In
					outputs += reply.Out
					t.Logf("actor=%s stage=%s %s", actor, stage, raw)
					if reply.Error != "" {
						t.Fatal(reply.Error)
					}
					catalog := catalogReads && reply.Args.Action == "files_list"
					local := workspaceReads && stage == "assignment" && reply.Args.Action == "read"
					// A live batch has already consumed the follow-up. Do not replay
					// a later decision without that batch in its conversation.
					if available != nil || len(reply.LiveReads) > 0 || !follow || (reply.Args.Action != "get" && !catalog && !local) {
						return reply.Args
					}
					// Limit only this experiment's inference spend. Never redirect the model
					// to a particular write or substitute the expected answer.
					if len(reads) >= 2 {
						t.Fatal("read follow-up budget exhausted")
					}
					if len(reply.ToolCalls) != 1 || len(reply.ReadArgs) == 0 {
						t.Fatal("missing native read")
					}
					calls++
					entry := map[string]any{"call": reply.ToolCalls[0], "args": reply.ReadArgs}
					if !local {
						entry["response"] = snapshot(catalog)
					}
					reads = append(reads, entry)
				}
			}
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
			receiptContext := os.Getenv("AT_EVAL_PUBLIC_CONTEXT") == "receipt"
			publicContext := nativeReceipts || receiptContext || os.Getenv("AT_EVAL_PUBLIC_CONTEXT") == "1"
			if publicContext || os.Getenv("AT_EVAL_PUBLIC_HANDOFF") == "1" {
				snapshot, err := json.Marshal(publicTaskResource("main", "alpha", read("main")))
				if err != nil {
					t.Fatal(err)
				}
				handoff = roster + "\nCurrent record: " + string(snapshot)
			} else if native || os.Getenv("AT_EVAL_SNAPSHOT") == "1" {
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
			var accepted, receipts, artifactIDs, names []string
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
				receipt := runWorkerSubmission(t, h, store, id, node.AssignedTo, true, func(prepared json.RawMessage) (string, string, taskSubmitRequest) {
					if nativeReceipts {
						preparations[id] = prepared
					}
					result = turn("worker", node.AssignedTo, "produce", id, question)
					if result.Summary == "" {
						t.Fatal("empty file")
					}
					name := "output.txt"
					if named {
						name = result.Filename
					}
					names = append(names, name)
					content := materializeModelOutput(t, name, result.Summary)
					if workspaceReads {
						// The only readable data is the file read back from this
						// execution's temporary directory. Never open model paths.
						localFiles[id] = map[string]string{name: content}
					}
					state := fmt.Sprintf("%s\nYour execution is in progress. Your output directory now contains %s with %q. No receipt yet.", question, name, content)
					if publicContext {
						// Give an isolated Worker its actual post-begin state. Local
						// output has no entry in the published artifact catalog yet.
						workspace := map[string]any{"localOutputs": []map[string]string{{"name": name, "content": content}}}
						if receiptContext {
							// The Worker already acquired its workspace. Keep the
							// controller's real receipt separate from local outputs.
							workspace["preparationReceipt"] = prepared
						} else if !nativeReceipts {
							workspace["task"] = publicTaskResource(id, "alpha", read(id))
						}
						snapshot, err := json.Marshal(workspace)
						if err != nil {
							t.Fatal(err)
						}
						state = question + "\nCurrent record and local workspace: " + string(snapshot)
					}
					next := turn("worker", node.AssignedTo, "assignment", id, state)
					if native && !reflect.DeepEqual(next.Files, []string{name}) {
						t.Fatal("submission did not select the produced file")
					}
					if next.Action != "submit" {
						t.Fatal("missing submission")
					}
					calls++
					submission := taskSubmitRequest{Summary: "Candidate " + id, Status: "SUCCESS"}
					if named {
						submission = taskSubmitRequest{Summary: next.Summary, Report: next.Report, Status: next.Status, Handoff: next.Handoff}
					}
					return name, content, submission
				})
				if receipt == "" || read(id)["status"] != "completed" {
					t.Fatal("missing accepted submission")
				}
				if native {
					for _, file := range publicTaskCandidate(read(id)).Artifacts {
						artifactIDs = append(artifactIDs, file.ArtifactID)
						if evidence {
							query := url.Values{"view": {"text"}, "artifactId": {file.ArtifactID}, "version": {file.Version}}
							r := httptest.NewRequest("GET", "/api/v1/tasks/"+id+"/files?"+query.Encode(), nil)
							r.SetPathValue("id", id)
							w := httptest.NewRecorder()
							h.GetTaskFiles(w, withCaller(r, leader))
							var view struct {
								TaskID, Version, Text string
								Truncated             bool
							}
							if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || view.TaskID != id || view.Version != file.Version || view.Truncated || view.Text != result.Summary {
								t.Fatal("accepted artifact verification failed", w.Code)
							}
							verified[file.ArtifactID] = json.RawMessage(w.Body.Bytes())
						}
					}
				}
				accepted = append(accepted, result.Summary)
				receipts = append(receipts, receipt)
			}
			ready := coordinationMap(coordinationMap(read("main"), "task_notifications"), "ready")
			if ready["recipient"] != "lead-cr" {
				t.Fatal("missing Leader notification")
			}
			delivery := fmt.Sprintf("%sCustomer: %s\nBoth steps are done. Accepted files: worker-cr/%s contains %q, second-cr/%s contains %q. No delivery yet.", roster, goal, names[0], accepted[0], names[1], accepted[1])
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

func materializeModelOutput(t *testing.T, name, content string) string {
	t.Helper()
	if !localModelFilename(name) {
		t.Fatalf("invalid workspace filename %q", name)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func localModelFilename(name string) bool {
	return filepath.IsLocal(name) && name != "." && filepath.Base(name) == name && !strings.ContainsAny(name, "\\\r\n\x00")
}

func TestLocalModelFilename(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../bad", "/tmp/file", "nested/file", "nested\\file", "bad\nname"} {
		if localModelFilename(name) {
			t.Errorf("unexpected filename %q", name)
		}
	}
	if materializeModelOutput(t, "第一班 & 第二班.txt", "hello") != "hello" {
		t.Fatal("valid filename rejected")
	}
}
