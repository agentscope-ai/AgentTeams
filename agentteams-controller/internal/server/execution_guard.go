package server

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/metrics"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

const (
	preparationFailed       = "PREPARATION_FAILED"
	executionInterrupted    = "EXECUTION_INTERRUPTED"
	verificationRequired    = "VERIFICATION_REQUIRED"
	retryExhausted          = "RETRY_EXHAUSTED"
	noProgress              = "NO_PROGRESS"
	failureLimit            = 3
	consecutiveFailureLimit = 3 * failureLimit
	toolWarning             = "Repeated tool failure. Change inputs or use another approach. Repeating the same call will stop this turn."
)

// Persist the budget with its work, across claims and process changes.
// Fingerprints never include native call IDs, raw arguments or output.
type executionGuard struct {
	Signature      string `json:"signature,omitempty"`
	Failures       int    `json:"failures,omitempty"`
	Consecutive    int    `json:"consecutive,omitempty"`
	Warned         bool   `json:"warned,omitempty"`
	Preparation    int    `json:"preparation,omitempty"`
	PendingDenials int    `json:"pending_denials,omitempty"`
	EmptyTurns     int    `json:"empty_turns,omitempty"`
}

// Record only after a successful conditional commit. Never label by task,
// room, member, tool name, or an adapter-provided error message.
func (run taskExecution) recordRecovery(action, cause string) {
	runtime := service.WorkerHarnessRuntime(run.Runtime)
	if runtime == "" || !backend.ValidProcessRuntime(runtime) {
		runtime = "unknown"
	}
	metrics.ExecutionRecoveryEvents.WithLabelValues(runtime, action, cause).Inc()
}

type executionIssue struct {
	Kind     string `json:"kind"`
	Attempts int    `json:"attempts,omitempty"`
}

func executionProblem(run taskExecution) *executionIssue {
	switch {
	case run.Interrupted != nil:
		return &executionIssue{Kind: executionInterrupted}
	case run.Verification != nil && unresolvedOperation(run.Checkpoint):
		return &executionIssue{Kind: verificationRequired, Attempts: run.Verification.Attempts}
	case run.Guard != nil && run.Guard.EmptyTurns >= failureLimit:
		return &executionIssue{Kind: retryExhausted, Attempts: run.Guard.EmptyTurns}
	case run.Guard != nil && run.Guard.Preparation > 0:
		return &executionIssue{Kind: preparationFailed, Attempts: run.Guard.Preparation}
	case run.Guard != nil && run.Guard.Warned:
		return &executionIssue{Kind: retryExhausted, Attempts: run.Guard.Consecutive}
	}
	return nil
}

type guardedCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args string `json:"arguments_sha256"`
}

func toolSignature(op *taskOperation) string {
	if op == nil || !strings.HasPrefix(op.ID, "tools:") {
		return ""
	}
	var calls []guardedCall
	if json.Unmarshal([]byte(op.Evidence), &calls) != nil || len(calls) == 0 {
		return ""
	}
	for i := range calls {
		if calls[i].Name == "" || calls[i].Args == "" {
			return ""
		}
		calls[i].ID = ""
	}
	return canonicalNativeHash(calls)
}

// Only count confirmed failures. A successful poll or a partially successful
// batch is progress. Missing receipts still follow operation verification.
func failedBatch(op *taskOperation, data []byte) bool {
	var calls []guardedCall
	var receipt struct {
		Results []struct {
			ID, Status, Effect string
			IsError            bool `json:"isError"`
		} `json:"results"`
	}
	if json.Unmarshal([]byte(op.Evidence), &calls) != nil || len(calls) == 0 ||
		json.Unmarshal(data, &receipt) != nil || len(receipt.Results) != len(calls) {
		return false
	}
	ids := make(map[string]bool)
	for _, call := range calls {
		ids[call.ID] = true
	}
	for _, result := range receipt.Results {
		if result.ID == "" || !ids[result.ID] || (result.Status != "error" && !result.IsError) || result.Effect == "unknown" {
			return false
		}
		delete(ids, result.ID)
	}
	return true
}

// A release after failed inference advances timestamps and versions even
// when no work was completed. Keep that budget across reclaims.
func (run *taskExecution) observeTurn(next *taskCheckpoint, release bool) bool {
	old := run.Checkpoint
	if old == nil {
		old = &taskCheckpoint{}
	}
	if next.Result != nil || len(next.CompletedSteps) > len(old.CompletedSteps) || len(next.Artifacts) > len(old.Artifacts) {
		if run.Guard != nil {
			run.Guard.EmptyTurns = 0
		}
		return false
	}
	if !release || unresolvedOperation(next) || run.Interrupted != nil {
		return false
	}
	if run.Guard == nil {
		run.Guard = &executionGuard{}
	}
	run.Guard.EmptyTurns++
	return run.Guard.EmptyTurns >= failureLimit
}

// Check before admission. A denied proposal does not become a started tool.
func (run *taskExecution) guardTool(next *taskCheckpoint) (warn, stop bool) {
	g := run.Guard
	// Alternating tools or varying a timestamp cannot keep a turn alive
	// indefinitely. Still allow a final answer without another tool.
	if g != nil && g.Consecutive >= consecutiveFailureLimit && next.Operation != nil &&
		next.Operation.State == "started" && toolSignature(next.Operation) != "" {
		return false, true
	}
	if next.Operation != nil && next.Operation.State == "started" && g != nil &&
		g.Failures >= failureLimit && g.Signature != "" && toolSignature(next.Operation) == g.Signature {
		if g.Warned {
			return false, true
		}
		g.Warned = true
		return true, false
	}
	if unresolvedOperation(run.Checkpoint) && next.Operation != nil && next.Operation.State == "verified" {
		signature := toolSignature(run.Checkpoint.Operation)
		if signature == "" || !next.failedBatch {
			run.Guard = nil
		} else {
			if g == nil {
				g = &executionGuard{}
				run.Guard = g
			}
			if g.Signature != signature {
				g.Signature, g.Failures, g.Warned = signature, 0, false
			}
			g.Failures++
			g.Consecutive++
			g.Warned = g.Warned || g.Consecutive >= consecutiveFailureLimit
		}
	}
	return false, false
}

func stalledIssue(record map[string]any, run taskExecution) *executionIssue {
	if issue := executionProblem(run); issue != nil {
		return issue
	}
	var notice taskNotificationIntent
	raw, _ := json.Marshal(coordinationMap(record, "task_notifications")[stallCheckKind])
	if json.Unmarshal(raw, &notice) == nil && notice.Status == "queued" && notice.CheckedGeneration == run.Generation {
		if run.Generation == 0 {
			var assigned taskNotificationIntent
			data, _ := json.Marshal(coordinationMap(record, "task_notifications")["assigned"])
			if record["status"] != "assigned" || notice.Event.DeliveryID == "" || json.Unmarshal(data, &assigned) != nil || assigned.Event.DeliveryID != notice.Event.DeliveryID {
				return nil
			}
		}
		if run.Checkpoint != nil {
			saved, err := time.Parse(time.RFC3339Nano, run.Checkpoint.SavedAt)
			checked, _ := time.Parse(time.RFC3339Nano, notice.UpdatedAt)
			if err == nil && saved.After(checked) {
				return nil
			}
		}
		return &executionIssue{Kind: noProgress}
	}
	return nil
}
