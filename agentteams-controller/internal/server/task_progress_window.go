package server

import (
	"encoding/json"
	"time"
)

// A progress window is scoped to its owning delivery or execution. Keep the
// first observation of unchanged evidence across scans and process restarts.
type progressWindow struct {
	Evidence string `json:"evidence"`
	Since    string `json:"since"`
}

func (w *progressWindow) observe(evidence, stamp string) *progressWindow {
	if w != nil && w.Evidence == evidence {
		return w
	}
	return &progressWindow{Evidence: evidence, Since: stamp}
}
func progressDue(stamp string, now time.Time, grace time.Duration) bool {
	at, err := time.Parse(time.RFC3339Nano, stamp)
	return err == nil && !at.IsZero() && !now.Before(at.Add(grace))
}

func (run taskExecution) progressAt() string {
	if run.Progress != nil {
		return run.Progress.Since
	}
	if run.Checkpoint != nil {
		return run.Checkpoint.SavedAt
	}
	return run.ClaimedAt
}

// Use verified result content, excluding the per-invocation correlation ID.
// Never persist raw tool output in the progress record.
func toolOutcome(op *taskOperation, data []byte) string {
	sig := toolSignature(op)
	var batch struct {
		Results []map[string]json.RawMessage `json:"results"`
	}
	if sig == "" || json.Unmarshal(data, &batch) != nil || len(batch.Results) == 0 {
		return ""
	}
	for _, result := range batch.Results {
		delete(result, "id")
		delete(result, "call_id")
		delete(result, "tool_call_id")
	}
	return canonicalNativeHash([]any{sig, batch.Results})
}

func (run *taskExecution) observeCheckpoint(cp *taskCheckpoint) {
	old := run.Checkpoint
	if cp.outcome != "" && old != nil && len(cp.Artifacts) <= len(old.Artifacts)+1 && len(cp.CompletedSteps) <= len(old.CompletedSteps)+1 {
		run.Progress = run.Progress.observe(cp.outcome, cp.SavedAt)
		return
	}
	if old == nil || cp.Result != nil || len(cp.Artifacts) != len(old.Artifacts) || len(cp.CompletedSteps) != len(old.CompletedSteps) || (cp.Operation != nil && cp.Operation.State == "verified" && unresolvedOperation(old)) {
		run.Progress = &progressWindow{Since: cp.SavedAt}
	} else if run.Progress == nil && old.SavedAt != "" {
		run.Progress = &progressWindow{Since: old.SavedAt}
	}
}
