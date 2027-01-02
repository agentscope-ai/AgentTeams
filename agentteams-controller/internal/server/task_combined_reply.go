package server

import (
	"context"
	"encoding/json"
	"html"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// The Worker has finished preparing its verified summary. Transfer publication
// to the existing outbox in the same conditional write as the checkpoint.
// Legacy, oversized and already-bound device replies keep their original sender.
func (h *TaskHandler) combineReview(ctx context.Context, task map[string]json.RawMessage, cp *taskCheckpoint, summary string) {
	pub := pendingPublication(task)
	if pub.notices == nil || h.coordination == nil || h.recovery == nil {
		return
	}
	n := pub.notices["submitted"]
	if n.Event.DeliveryID != "" || n.Event.Kind != "task_submitted" || summary == "" {
		return
	}
	e, err := h.coordination.resolve(ctx, n.Event, &authpkg.CallerIdentity{Role: n.ActorRole, Username: n.ActorName, Team: n.Team})
	if err != nil || e.ID == "" || e.Protocol != "task/v1" || e.Actor == e.Recipient || coordinationTransport(e.Kind, e.RecipientRuntime) != "matrix" {
		return
	}
	var submitted taskSubmission
	if json.Unmarshal(task["task_submission"], &submitted) != nil || submitted.ID != e.SubmissionID || submitted.Request.Summary != summary {
		return
	}
	if matrixContentBytes(reviewMessage(e, summary, submitted.Request.Handoff)) > matrixNotificationBudgetBytes {
		return
	}
	n.Combined = true
	n.AwaitingReply = false
	pub.notices["submitted"] = n
	task["task_notifications"], _ = json.Marshal(pub.notices)
	cp.ReplyTxn = e.ID
	cp.ReplyAttempt = nil
}

// Only the registered reviewer's Matrix ID can become an active mention.
// Keep a mention the author already wrote, including before CJK punctuation.
func reviewMessage(e coordinationEvent, summary, handoff string) map[string]any {
	c := coordinationMatrixNotification(e, nil)
	label, _, _ := strings.Cut(e.Recipient, ":")
	link := `<a href="https://matrix.to/#/` + url.PathEscape(e.Recipient) + `">` + html.EscapeString(label) + `</a>`
	body := summary
	if handoff != "" && !strings.Contains(summary, handoff) {
		body += "\n" + handoff
	}
	idx, size := -1, 0
	for offset := 0; offset < len(body) && label != ""; {
		i := strings.Index(body[offset:], label)
		if i < 0 {
			break
		}
		i += offset
		offset = i + len(label)
		if strings.HasPrefix(body[i:], e.Recipient) {
			offset = i + len(e.Recipient)
		}
		before, _ := utf8.DecodeLastRuneInString(body[:i])
		after, _ := utf8.DecodeRuneInString(body[offset:])
		if (i == 0 || unicode.IsSpace(before) || unicode.IsPunct(before)) &&
			(offset == len(body) || unicode.IsSpace(after) || unicode.IsPunct(after) && !strings.ContainsRune(":.@_-/", after)) {
			idx, size = i, offset-i
			break
		}
	}
	if idx < 0 {
		request := handoff
		if request == "" {
			request = "请复核。"
		}
		if strings.Contains(summary, request) {
			request = ""
		}
		idx, size = len(summary)+1, len(e.Recipient)
		body = strings.TrimSpace(summary + "\n" + e.Recipient + " " + request)
	}
	c["body"] = body
	formatted := html.EscapeString(body[:idx]) + link + html.EscapeString(body[idx+size:])
	c["formatted_body"] = strings.ReplaceAll(formatted, "\n", "<br>")
	return c
}

func combinedIntent(task map[string]json.RawMessage, cp *taskCheckpoint) bool {
	if cp == nil || cp.Delivery != "pending" || cp.ReplyTxn == "" {
		return false
	}
	var ns map[string]taskNotificationIntent
	var id string
	if json.Unmarshal(task["task_notifications"], &ns) != nil || json.Unmarshal(task["submission_id"], &id) != nil {
		return false
	}
	n := ns["submitted"]
	return n.Combined && id != "" && n.Event.SubmissionID == id && (n.EventID == "" || n.EventID == cp.ReplyTxn)
}

// A lost Matrix acknowledgement is retried by the same outbox transaction.
// Never expose the pending result to a second sender, even after a restart.
func (h *TaskHandler) finishReviewReply(ctx context.Context, d *coordinationDelivery) {
	e := d.Event
	if e.Kind != "task_submitted" || d.Replays != 0 || !strings.HasPrefix(d.MatrixEventID, "$") || e.DeliveryID != "" {
		return
	}
	key := path.Join("teams", e.StorageTeam, "shared/tasks", e.TaskID, "meta.json")
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		return
	}
	for range 3 {
		data, err := h.oss.GetObject(ctx, key)
		var task map[string]json.RawMessage
		var run taskExecution
		if err != nil || json.Unmarshal(data, &task) != nil || json.Unmarshal(task["execution"], &run) != nil || !combinedIntent(task, run.Checkpoint) || run.Checkpoint.ReplyTxn != e.ID {
			return
		}
		cp := *run.Checkpoint
		cp.Version++
		cp.Delivery, cp.ReplyEvent = "delivered", d.MatrixEventID
		if h.recovery == nil || h.recovery.validateCheckpoint(ctx, key, run.Checkpoint, &cp) != nil {
			return
		}
		run.observeCheckpoint(&cp)
		run.Checkpoint = &cp
		task["execution"], _ = json.Marshal(run)
		next, _ := json.Marshal(task)
		if strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(data)) == nil {
			return
		}
	}
}

// The background runner can win the delivery lease immediately after enqueue.
// In that case observe its receipt instead of starting another Matrix send.
// A committed receipt can also repair a crash before the checkpoint write.
func (h *TaskHandler) publishCombinedReview(ctx context.Context, key string, owner taskExecution) ([]byte, map[string]json.RawMessage, taskExecution, bool) {
	id := owner.Checkpoint.ReplyTxn
	n := h.flushTaskNotification(ctx, key, "submitted")
	if n.EventID != id || h.coordination == nil {
		return nil, nil, owner, false
	}
	k := coordinationPending + id + ".json"
	h.coordination.step(ctx, k)
	repaired := false
	for backoff := 25 * time.Millisecond; ; backoff = min(2*backoff, time.Second) {
		data, err := h.oss.GetObject(ctx, key)
		var task map[string]json.RawMessage
		var run taskExecution
		if err != nil || json.Unmarshal(data, &task) != nil || json.Unmarshal(task["execution"], &run) != nil {
			break
		}
		if run.Generation != owner.Generation || run.ProcessID != owner.ProcessID || run.InstanceID != owner.InstanceID || run.Checkpoint == nil || run.Checkpoint.ReplyTxn != id {
			break
		}
		if run.Checkpoint.Delivery == "delivered" {
			return data, task, run, true
		}
		if repaired {
			break
		}
		raw, err := h.oss.GetObject(ctx, k)
		if err != nil {
			raw, err = h.oss.GetObject(ctx, coordinationDone+id+".json")
		}
		var d coordinationDelivery
		if err != nil || json.Unmarshal(raw, &d) != nil || d.Event.ID != id {
			break
		}
		if d.MatrixEventID != "" && d.Replays == 0 {
			h.finishReviewReply(ctx, &d)
			repaired = true
			continue
		}
		if !d.LeaseUntil.After(time.Now()) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, nil, owner, false
		case <-time.After(backoff):
		}
	}
	return nil, nil, owner, false
}
