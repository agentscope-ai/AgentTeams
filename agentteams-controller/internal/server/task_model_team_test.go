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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// TestLocalModelTeam is opt-in. Each role has an isolated model conversation.
// Only this in-memory team's allowlisted operations can be dispatched.
func TestLocalModelTeam(t *testing.T) {
	if os.Getenv("AT_LOCAL_MODEL") == "" || os.Getenv("AT_MODEL_ASSETS") == "" {
		t.Skip("requires an explicit evaluation model and TeamHarness asset directory")
	}
	type teamCase struct {
		name, request, first, second string
		chain, outage                bool
	}
	cases := []teamCase{
		{"parallel", "Morning sales were 12 and 7, afternoon sales were 21 and 4. I need the total for each shift.", "19", "25", false, false},
		{"dependency", "We sold 8 boxes on Monday and 5 on Tuesday. I need the total boxes first. Then use that figure to work out how many pieces we sold at two per box.", "13", "26", true, false},
		{"lookup", "The receipt says invoice=501 and batch=708. Pull out the invoice number and the batch number separately.", "501", "708", false, false},
		{"ordering", "For shops with prices 42, 17 and 30 I need the cheapest price. For the other group, with prices 75, 64 and 18, I need the highest.", "17", "75", false, false},
		{"outage", "Of 20 seats, 8 are taken. How many are free? Separately, how many people are on the waiting list if 9 signed up yesterday and 5 today?", "12", "14", false, true},
	}
	textOutputs := os.Getenv("AT_EVAL_TEXT_OUTPUTS") == "1"
	if textOutputs {
		cases = []teamCase{
			{"copy", "From this dispatch note extract the carrier and destination city separately. The carrier is Meridia and the destination is Kyoto.", "Meridia", "Kyoto", false, false},
			{"normalize", "I have two product tags, Voyage and ALPINE. Convert the first one to uppercase and the second one to lowercase.", "VOYAGE", "alpine", false, false},
			{"sequence", "The short name is Grove. I need its lowercase form first. Use that result and add the suffix -east for a regional label.", "grove", "grove-east", true, false},
		}
	}
	for _, tc := range cases {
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
				TaskID, SubmissionID, Spec, Note                             string
				Action, Report, Summary, Overview, Filename, Status, Handoff string
				Nodes                                                        []taskPlanNode
				Artifacts, Files                                             []string
				Source, Name, Kind, Team                                     string
			}
			h, store, leader := nativeOperationFixture(t)
			mode := os.Getenv("AT_EVAL_FOLLOW_READS")
			evidence := mode == "evidence"
			workspaceReads := mode == "workspace" || evidence
			catalogReads := mode == "catalog" || workspaceReads
			follow := mode == "1" || catalogReads
			if follow && !native {
				t.Fatal("read follow-ups require native function calls")
			}
			preparedTeam := os.Getenv("AT_EVAL_PUBLIC_CONTEXT") == "prepared"
			nativeReceipts := os.Getenv("AT_EVAL_PUBLIC_CONTEXT") == "native" || preparedTeam
			if workspaceReads && !nativeReceipts {
				t.Fatal("workspace reads require native preparation")
			}
			if nativeReceipts && !native {
				t.Fatal("native preparation requires native functions")
			}
			shared := t.TempDir()
			preparations := map[string]json.RawMessage{}
			localFiles := map[string]map[string]string{}
			verified := map[string]json.RawMessage{}
			inputViews := map[string]map[string]json.RawMessage{}
			turn := func(role, actor, stage, id, question string) decision {
				t.Helper()
				snapshot := func(id string, catalog bool) json.RawMessage {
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
					available = map[string]json.RawMessage{"get": snapshot(id, false)}
					if catalogReads {
						available["files_list"] = snapshot(id, true)
					}
				}
				var artifacts map[string]json.RawMessage
				var children map[string]map[string]json.RawMessage
				if preparedTeam && (stage == "ready" || stage == "review") {
					// Supply the same accepted evidence that the native Leader
					// prepares. Do not insert file contents from the answer key.
					preparations[id] = snapshot(id, false)
					if evidence {
						var receipt struct{ Task taskResource }
						main := preparations[id]
						if stage == "review" {
							main = snapshot("main", false)
						}
						if err := json.Unmarshal(main, &receipt); err != nil {
							t.Fatal(err)
						}
						available = map[string]json.RawMessage{"get": preparations[id], "files_list": snapshot(id, true)}
						children = map[string]map[string]json.RawMessage{}
						if stage == "review" {
							children["main"] = map[string]json.RawMessage{"get": main, "files_list": snapshot("main", true)}
						}
						for _, child := range receipt.Task.AcceptedResults {
							children[child.ID] = map[string]json.RawMessage{"get": snapshot(child.ID, false), "files_list": snapshot(child.ID, true)}
						}
					}
				}
				if stage == "assignment" {
					artifacts = inputViews[id]
				}
				if evidence && (stage == "ready" || stage == "review") {
					artifacts = verified
				}
				// The same verified replies must be available to a parallel
				// read batch as to a sequence of single calls.
				var batchViews map[string]json.RawMessage
				if preparedTeam && evidence && stage != "produce" {
					batchViews = available
					if batchViews == nil {
						batchViews = map[string]json.RawMessage{"get": snapshot(id, false), "files_list": snapshot(id, true)}
					}
				}
				var feedback []map[string]any
				readBudget := 2
				if batchViews != nil {
					readBudget = 6
				}
				var readCount int
				published := false
				for {
					data, err := json.Marshal(map[string]any{
						"artifacts": artifacts, "outputs": localFiles[id], "preparation": preparations[id],
						"snapshots": available, "batchViews": batchViews, "remainingReads": readBudget - readCount, "children": children, "reads": feedback,
						"role": role, "stage": stage, "taskId": id, "request": question,
					})
					if err != nil {
						t.Fatal(err)
					}
					cmd := exec.CommandContext(t.Context(), "python3", "../../../scripts/task_model_turn.py")
					cmd.Env = append(os.Environ(), "TEAMHARNESS_SHARED_DIR="+shared)
					cmd.Stdin = strings.NewReader(string(data))
					raw, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("model %s: %v %s", actor, err, raw)
					}
					var reply struct {
						Args         decision
						ReadRounds   int               `json:"read_rounds"`
						LiveReads    []json.RawMessage `json:"live_reads"`
						NativeErrors []json.RawMessage `json:"native_errors"`
						ToolCalls    []json.RawMessage `json:"tool_calls"`
						ReadArgs     json.RawMessage   `json:"read_args"`
						Error        string
						In           int `json:"input_tokens"`
						Out          int `json:"output_tokens"`
					}
					if err := json.Unmarshal(raw, &reply); err != nil {
						t.Fatal(err, string(raw))
					}
					inferences += 1 + reply.ReadRounds
					calls += len(reply.LiveReads) + len(reply.NativeErrors)
					inputs += reply.In
					outputs += reply.Out
					t.Logf("actor=%s stage=%s %s", actor, stage, raw)
					if reply.Error != "" {
						t.Fatal(reply.Error)
					}
					// Feed back only a real rejected native operation with no effect.
					// Never repair a plan or supply the expected node layout.
					if os.Getenv("AT_EVAL_NATIVE_FEEDBACK") == "1" && stage == "handoff" && reply.Args.Action == "plan" && native {
						var request struct{ Args map[string]any }
						if json.Unmarshal(raw, &request) != nil || len(reply.ToolCalls) != 1 {
							t.Fatal("malformed native plan")
						}
						w, result := callNativeOperation(h, leader, map[string]any{"mode": "begin", "arguments": request.Args})
						if w.Code >= 400 && result["effect"] == "none" && len(feedback) < readBudget {
							t.Logf("NATIVE_FEEDBACK status=%d error=%v", w.Code, result["error"])
							feedback = append(feedback, map[string]any{"call": reply.ToolCalls[0], "args": request.Args, "response": result})
							calls++
							continue
						}
						if result["mode"] != "execute" {
							t.Fatal("plan not admitted", result)
						}
					}
					catalog := catalogReads && reply.Args.Action == "files_list"
					local := workspaceReads && stage == "assignment" && reply.Args.Action == "read"
					// A live batch has already consumed the follow-up. Do not replay
					// a later decision without that batch in its conversation.
					if available != nil || len(reply.LiveReads) > 0 || !follow {
						return reply.Args
					}
					// A Worker may publish a file before submitting. Only use the
					// in-memory fixture and the output already read from its workspace.
					if preparedTeam && evidence && role == "worker" && stage == "assignment" && reply.Args.Action == "files_put" {
						if published || len(reply.ToolCalls) != 1 {
							t.Fatal("unexpected additional publication")
						}
						a := reply.Args
						response := modelPublish(t, h, actor, id, localFiles[id], a.Team, a.Source, a.Name, a.Kind)
						// Subsequent reads can verify the published version as the
						// Worker, before it is referenced in any submission.
						var file taskFileResource
						if err := json.Unmarshal(response, &file); err != nil {
							t.Fatal(err)
						}
						if artifacts == nil {
							artifacts = map[string]json.RawMessage{}
						}
						caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: actor, Team: "alpha"}
						artifacts[file.ArtifactID] = modelArtifact(t, h, caller, id, file, localFiles[id][a.Source])
						batchViews["files_list"] = snapshot(id, true)
						batchViews["get"] = snapshot(id, false)
						feedback = append(feedback, map[string]any{"call": reply.ToolCalls[0], "args": map[string]string{"action": a.Action}, "response": response})
						published = true
						calls++
						continue
					}
					if reply.Args.Action != "get" && !catalog && !local {
						return reply.Args
					}
					// Limit only this experiment's inference spend. Never redirect the model
					// to a particular write or substitute the expected answer.
					if readCount >= readBudget {
						t.Fatal("read follow-up budget exhausted")
					}
					if len(reply.ToolCalls) != 1 || len(reply.ReadArgs) == 0 {
						t.Fatal("missing native read")
					}
					calls++
					entry := map[string]any{"call": reply.ToolCalls[0], "args": reply.ReadArgs}
					if !local {
						entry["response"] = snapshot(id, catalog)
					}
					readCount++
					feedback = append(feedback, entry)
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
			outputType := "number"
			if textOutputs {
				outputType = "text"
				goal = tc.request + " Have worker-cr handle the first part and second-cr the second, one file each, just the text, with the requested capitalization. Please send me both files with the two results."
			}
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
			if planning.Action != "plan" || len(planning.Nodes) != 2 {
				t.Fatal("expected a plan with two Worker assignments", planning.Action, len(planning.Nodes))
			}
			// A plan can list independent nodes in either order. Send the
			// original graph to the Controller and inspect results by assignee.
			a, b := planning.Nodes[0], planning.Nodes[1]
			// Resolve aliases on inspection copies only. The original plan
			// goes through Controller validation, including optional overview.
			for _, n := range []*taskPlanNode{&a, &b} {
				worker, err := h.coordination.worker(t.Context(), n.AssignedTo)
				if err != nil {
					t.Fatal("unknown execution assignee", n.AssignedTo)
				}
				n.AssignedTo = worker.Name
			}
			if a.AssignedTo == "second-cr" {
				a, b = b, a
			}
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
			// Inject a discrepancy only in the test store, after the first
			// submission decision. Neither role receives an evaluator hint.
			corrupt := os.Getenv("AT_EVAL_CORRUPT_OUTPUT")
			if corrupt != "" && (!preparedTeam || !evidence || (corrupt != "first" && corrupt != "second")) {
				t.Fatal("select first or second with prepared evidence")
			}
			var accepted, receipts, artifactIDs, names, ids [2]string
			var pendingReview string
			nodes := [2]taskPlanNode{a, b}
			runStep := func(idx int, id string) {
				t.Helper()
				node := nodes[idx]
				child := read(id)
				replacement := ids[idx] != ""
				if replacement {
					old := publicTaskCandidate(read(ids[idx]))
					delete(verified, old.ReportFile.ArtifactID)
					delete(verified, artifactIDs[idx])
					node.Spec = coordinationString(child, "spec")
				}
				ids[idx] = id
				if child["status"] != "assigned" {
					t.Fatal("execution not assigned", id)
				}
				question := fmt.Sprintf("You are %s. Your workspace for %s is ready. Assignment: %s Customer wants a file containing just the %s.", node.AssignedTo, id, node.Spec, outputType) + " Original request: " + goal
				if tc.chain && idx == 1 {
					upstream, _, err := h.taskBeginInputs(httptest.NewRequest("GET", "/inputs", nil), root+id+"/meta.json", child, nil)
					if err != nil || len(upstream) != 1 || upstream[0].SubmissionID != receipts[0] || len(upstream[0].Files) != 1 {
						t.Fatal("lost accepted input", err)
					}
					question += " File from worker-cr: " + accepted[0]
					if preparedTeam && evidence {
						// Resolve the exact dependency as the assignee. Never
						// reuse a Leader read for a Worker.
						caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: node.AssignedTo, Team: "alpha"}
						file := upstream[0].Files[0]
						view := modelArtifact(t, h, caller, upstream[0].TaskID, file, accepted[0])
						inputViews[id] = map[string]json.RawMessage{file.ArtifactID: view}
					}
				}
				var result decision
				var submittedReport string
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
					names[idx] = name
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
					noOutput := next.Status == "REVISION_NEEDED" && len(next.Files) == 0 && preparedTeam && evidence && named
					if native && !noOutput && !reflect.DeepEqual(next.Files, []string{name}) {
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
					submittedReport = submission.Report
					if submittedReport == "" {
						submittedReport = submission.Summary
					}
					if noOutput {
						return "", "", submission
					}
					if !replacement && corrupt == [2]string{"first", "second"}[idx] {
						before := strings.TrimSpace(content)
						if textOutputs {
							result.Summary = before + "-draft"
						} else {
							value, err := strconv.Atoi(before)
							if err != nil {
								t.Fatal("expected numeric fixture", err)
							}
							result.Summary = strconv.Itoa(value + 1)
						}
						content = materializeModelOutput(t, name, result.Summary)
						t.Logf("FAULT execution=%s before=%s after=%s", id, before, content)
					}
					return name, content, submission
				})
				submitted := read(id)
				if submitted["status"] == "submitted" && submitted["result_status"] == "REVISION_NEEDED" {
					if receipt == "" {
						t.Fatal("missing revision submission")
					}
					candidate := publicTaskCandidate(submitted)
					file := candidate.ReportFile
					verified[file.ArtifactID] = modelArtifact(t, h, leader, id, file, submittedReport)
					for _, file := range candidate.Artifacts {
						verified[file.ArtifactID] = modelArtifact(t, h, leader, id, file, result.Summary)
					}
					pendingReview = id
					receipts[idx] = receipt
					return
				}
				if receipt == "" || submitted["status"] != "completed" {
					t.Fatal("missing accepted submission")
				}
				if native {
					candidate := publicTaskCandidate(read(id))
					if evidence {
						// Reports are readable evidence, never extra deliverables.
						// Compare against the submitted text, not the clipped model preview.
						file := candidate.ReportFile
						verified[file.ArtifactID] = modelArtifact(t, h, leader, id, file, submittedReport)
					}
					if len(candidate.Artifacts) != 1 {
						t.Fatal("expected one published output")
					}
					for _, file := range candidate.Artifacts {
						artifactIDs[idx] = file.ArtifactID
						if evidence {
							verified[file.ArtifactID] = modelArtifact(t, h, leader, id, file, result.Summary)
						}
					}
				}
				accepted[idx] = result.Summary
				receipts[idx] = receipt
			}
			for idx, node := range nodes {
				runStep(idx, taskPlanExecutionID("alpha", "main", node.ID))
			}
			var report decision
			for round := 0; ; round++ {
				if pendingReview != "" {
					report = turn("leader", "lead-cr", "review", pendingReview, roster+"A team member submitted a result for review.")
					pendingReview = ""
					if report.Action != "rework" {
						t.Fatal("upstream issue unresolved", report.Action)
					}
				} else {
					ready := coordinationMap(coordinationMap(read("main"), "task_notifications"), "ready")
					if ready["recipient"] != "lead-cr" {
						t.Fatal("missing Leader notification")
					}
					delivery := fmt.Sprintf("%sCustomer: %s\nBoth steps are done. Accepted files: worker-cr/%s contains %q, second-cr/%s contains %q. No delivery yet.", roster, goal, names[0], accepted[0], names[1], accepted[1])
					if native {
						if artifactIDs[0] == "" || artifactIDs[1] == "" {
							t.Fatal("missing artifacts")
						}
						delivery += fmt.Sprintf("\nMain task ID: main. Artifact IDs in file order: %s, %s.", artifactIDs[0], artifactIDs[1])
					}
					if preparedTeam {
						// The request is already in the main Task spec. Repeating it as
						// a new Customer turn would ask the Leader to restart the work.
						delivery = roster + "The team has finished its assignments for this request."
					}
					report = turn("leader", "lead-cr", "ready", "main", delivery)
				}
				if report.Action != "rework" {
					if round == 0 && corrupt != "" {
						t.Fatal("no rework after injected fault", report.Action)
					}
					break
				}
				if round >= 3 {
					t.Fatal("experiment rework budget exhausted")
				}
				body, err := json.Marshal(taskReworkRequest{SubmissionID: report.SubmissionID, Spec: report.Spec, Note: report.Note})
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest("POST", "/api/v1/tasks/"+report.TaskID+"/rework", strings.NewReader(string(body)))
				req.SetPathValue("id", report.TaskID)
				w := httptest.NewRecorder()
				h.ReworkTask(w, withCaller(req, leader))
				calls++
				var response struct {
					Task                     taskResource
					ReworkID, ReworkedTaskID string
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.ReworkedTaskID != report.TaskID || response.ReworkID == "" || len(response.Task.Nodes) != 2 {
					t.Fatal("rework failed", w.Body.String())
				}
				target := slices.Index(ids[:], report.TaskID)
				if target < 0 || receipts[target] != report.SubmissionID || (round == 0 && corrupt != "" && corrupt != [2]string{"first", "second"}[target]) {
					t.Fatal("wrong rework target")
				}
				for idx, node := range nodes {
					pos := slices.IndexFunc(response.Task.Nodes, func(n taskPlanNodeResource) bool { return n.ID == node.ID })
					if pos < 0 {
						t.Fatal("lost logical step")
					}
					next := response.Task.Nodes[pos]
					if idx != target && !(tc.chain && target == 0) {
						if next.TaskID != ids[idx] {
							t.Fatal("unrelated execution changed")
						}
						continue
					}
					if next.TaskID == ids[idx] || next.ReworkOf != ids[idx] {
						t.Fatal("missing replacement link")
					}
					t.Logf("REWORK previous=%s next=%s", ids[idx], next.TaskID)
					runStep(idx, next.TaskID)
				}
			}
			if strings.TrimSpace(accepted[0]) != tc.first || strings.TrimSpace(accepted[1]) != tc.second {
				t.Fatal("incorrect file contents")
			}
			if report.Action != "complete" {
				t.Fatal("no final delivery", report.Action)
			}
			if textOutputs {
				if !strings.Contains(report.Report, tc.first) || !strings.Contains(report.Report, tc.second) {
					t.Fatal("missing values in final report")
				}
			} else if !modelReportContains(report.Report, tc.first, tc.second) {
				t.Fatal("missing figures in final report")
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
			if native {
				for _, id := range artifactIDs {
					if !slices.ContainsFunc(final.Task.Artifacts, func(file taskFinalArtifact) bool { return file.ArtifactID == id }) {
						t.Fatal("final receipt missing accepted file")
					}
				}
				t.Logf("DELIVERY status=%s recipient=%s artifacts=%d", final.Task.Status, final.Notification.Recipient, len(final.Task.Artifacts))
			}
		})
	}
}

func modelReportContains(report string, figures ...string) bool {
	numbers := strings.FieldsFunc(report, func(r rune) bool { return !unicode.IsDigit(r) })
	for _, figure := range figures {
		if !slices.Contains(numbers, figure) {
			return false
		}
	}
	return true
}

func TestModelReportContains(t *testing.T) {
	if modelReportContains("120 and 125", "12", "25") || !modelReportContains("上午 12，下午 **25**。", "12", "25") {
		t.Fatal("figures must be separate numbers")
	}
}

func modelPublish(t *testing.T, h *TaskHandler, actor, id string, outputs map[string]string, team, source, name, kind string) json.RawMessage {
	t.Helper()
	if kind == "" {
		kind = "intermediate"
	}
	content, ok := outputs[source]
	if !ok || !localModelFilename(name) || (team != "" && team != "alpha") || (kind != "output" && kind != "intermediate") {
		t.Fatal("unsupported fixture publication")
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: actor, Team: "alpha"}
	query := url.Values{"name": {name}, "kind": {kind}}
	r := httptest.NewRequest("POST", "/api/v1/tasks/"+id+"/files?"+query.Encode(), strings.NewReader(content))
	r.SetPathValue("id", id)
	r.Header.Set("X-AgentTeams-Process-ID", "process-1")
	w := httptest.NewRecorder()
	h.PublishTaskFile(w, withCaller(r, caller))
	var file publishedTaskFile
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &file) != nil || file.Name != name || file.ArtifactID == "" {
		t.Fatal("unexpected file publication receipt", w.Code)
	}
	return json.RawMessage(w.Body.Bytes())
}

func modelArtifact(t *testing.T, h *TaskHandler, caller *authpkg.CallerIdentity, id string, file taskFileResource, content string) json.RawMessage {
	t.Helper()
	query := url.Values{"view": {"text"}, "artifactId": {file.ArtifactID}, "version": {file.Version}}
	r := httptest.NewRequest("GET", "/api/v1/tasks/"+id+"/files?"+query.Encode(), nil)
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h.GetTaskFiles(w, withCaller(r, caller))
	var view struct {
		TaskID, Name, Version, Text string
		Truncated                   bool
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || view.TaskID != id || view.Name != file.Name || view.Version != file.Version || view.Truncated || view.Text != content {
		t.Fatal("accepted artifact verification failed", caller.Username, w.Code)
	}
	return json.RawMessage(w.Body.Bytes())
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

func TestLocalModelReadAcceptedDependency(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	a, b, c := taskPlanExecutionID("alpha", "main", "A"), taskPlanExecutionID("alpha", "main", "B"), taskPlanExecutionID("alpha", "main", "C")
	submitPlannedCandidate(t, h, store, a, "worker-cr", "19")
	submitPlannedCandidate(t, h, store, b, "second-cr", "25")
	key := "teams/alpha/shared/tasks/" + c + "/meta.json"
	child, err := h.coordination.read(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	inputs, _, err := h.taskBeginInputs(httptest.NewRequest("GET", "/inputs", nil), key, child, nil)
	if err != nil || len(inputs) != 2 {
		t.Fatal("missing dependencies", err)
	}
	worker := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"}
	for _, input := range inputs {
		if len(input.Files) != 1 || !input.ReadOnly {
			t.Fatal("missing read-only input")
		}
		expected := map[string]string{a: "19", b: "25"}[input.TaskID]
		modelArtifact(t, h, worker, input.TaskID, input.Files[0], expected)
		modelArtifact(t, h, leader, input.TaskID, input.Files[0], expected)
	}
}

func TestModelPublicationDoesNotReplaceSubmission(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	result := runWorkerSubmission(t, h, store, id, "worker-cr", true, func(_ json.RawMessage) (string, string, taskSubmitRequest) {
		receipt := modelPublish(t, h, "worker-cr", id, map[string]string{"stock.txt": "23"}, "alpha", "stock.txt", "stock.txt", "output")
		var file publishedTaskFile
		if err := json.Unmarshal(receipt, &file); err != nil || file.Name != "stock.txt" || file.ArtifactID == "" {
			t.Fatal("missing publication", err)
		}
		data, err := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/"+id+"/meta.json")
		if err != nil || data["status"] != "in_progress" {
			t.Fatal("publication changed execution state", err, data["status"])
		}
		return "stock.txt", "23", taskSubmitRequest{Summary: "Stock count", Status: "SUCCESS"}
	})
	if result == "" {
		t.Fatal("missing submission receipt")
	}
}
