package notify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// SignalEventInput is the fixed ten-field identity from
// contracts/signal-mapping.json id_rule (v1.2), plus the SIG-MISMATCH
// rejection discriminator.
type SignalEventInput struct {
	TeamID        string
	ProjectID     string
	TaskID        string
	LoopID        string
	EventType     string
	SourceEvent   string
	Iteration     string
	Fingerprint   string
	Attempt       string
	AuditSeq      string
	Discriminator string // action|from|to for SIG-MISMATCH rejections only
}

// SignalEventID computes event_id = 'ev_' + sha256(fixed fields)[:16] hex.
// The field order is fixed by the cross-language contract; empty fields are
// the empty string. Retries of the same committed operation re-derive the
// same id so consumers dedupe on the operation identity.
func SignalEventID(in SignalEventInput) string {
	parts := []string{
		in.TeamID, in.ProjectID, in.TaskID, in.LoopID, in.EventType,
		in.SourceEvent, in.Iteration, in.Fingerprint, in.Attempt, in.AuditSeq,
	}
	if in.Discriminator != "" {
		parts = append(parts, in.Discriminator)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return "ev_" + hex.EncodeToString(sum[:])[:16]
}

// outboxEventID derives the deterministic signal id for one task_outbox row.
func outboxEventID(sig Signal, teamID, projectID, taskID string, payload []byte) string {
	fields := map[string]string{}
	var raw map[string]any
	if len(payload) > 0 && json.Unmarshal(payload, &raw) == nil {
		for _, k := range []string{"loop_id", "iteration", "iteration_index", "fingerprint", "attempt", "audit_seq", "action", "from", "to"} {
			if v, ok := raw[k]; ok {
				fields[k] = plainString(v)
			}
		}
	}
	if fields["iteration"] == "" {
		fields["iteration"] = fields["iteration_index"]
	}
	fingerprint := fields["fingerprint"]
	if fingerprint == "" {
		sum := sha256.Sum256(payload)
		fingerprint = hex.EncodeToString(sum[:])
	}
	auditSeq := fields["audit_seq"]
	if auditSeq == "" {
		auditSeq = "0"
	}
	disc := ""
	if sig.Type == "SIG-MISMATCH" {
		disc = strings.Join([]string{fields["action"], fields["from"], fields["to"]}, "|")
	}
	return SignalEventID(SignalEventInput{
		TeamID: teamID, ProjectID: projectID, TaskID: taskID, LoopID: fields["loop_id"],
		EventType: sig.Type, SourceEvent: sig.SourceEvent, Iteration: fields["iteration"],
		Fingerprint: fingerprint, Attempt: fields["attempt"], AuditSeq: auditSeq,
		Discriminator: disc,
	})
}

func plainString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(v)
	}
}
