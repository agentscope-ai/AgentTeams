package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// A directed amendment can finish as a room turn without replacing the
// original execution checkpoint. Project its evidence for review only.
type roomTurnEvent struct {
	ID      string `json:"event_id"`
	Sender  string `json:"sender"`
	Type    string `json:"type"`
	TS      int64  `json:"origin_server_ts"`
	Content struct {
		RunProgress *taskRunProgress `json:"org.agentteams.run"`
		Progress    bool             `json:"org.agentteams.progress_only"`
		ReplyTxn    string           `json:"org.agentteams.reply_txn"`
		Streaming   bool             `json:"org.agentteams.streaming"`
		Run         string           `json:"org.agentteams.run_id"`
		Msg         string           `json:"msgtype"`
		Relation    struct {
			Reply struct {
				ID string `json:"event_id"`
			} `json:"m.in_reply_to"`
		} `json:"m.relates_to"`
		Execution struct {
			Run    string `json:"message_run_id"`
			Status string `json:"status"`
		} `json:"com.agentteams.execution"`
	} `json:"content"`
}

// The authenticated Matrix query scopes events to the task room. Bind a
// completion to a direct reply to this amendment by the same assignee.
// Run IDs are opaque and have different encodings across adapters.
func amendmentReply(events []roomTurnEvent, worker, source string) (string, time.Time) {
	if worker == "" || !strings.HasPrefix(source, "$") {
		return "", time.Time{}
	}
	var reply, run string
	var at time.Time
	for _, e := range events {
		if e.Type != "m.room.message" || e.Sender != worker {
			continue
		}
		c := e.Content
		if c.Execution.Status != "" {
			if c.Execution.Status != "completed" || strings.TrimSpace(c.Execution.Run) == "" {
				break
			}
			if run != "" && run != c.Execution.Run {
				break
			}
			run = c.Execution.Run
			if reply != "" {
				return reply, at
			}
			continue
		}
		// The renderer can post a progress-only end marker between the
		// final message and the matching execution receipt.
		if c.Progress && c.Msg == "m.notice" && run != "" {
			continue
		}
		if c.Progress || c.Msg != "m.text" || c.Relation.Reply.ID != source || !strings.HasPrefix(e.ID, "$") || e.TS <= 0 || strings.TrimSpace(c.Run) == "" {
			break
		}
		if reply != "" {
			break
		}
		if run != "" && run == c.Run {
			return e.ID, time.UnixMilli(e.TS)
		}
		if run != "" {
			break
		}
		reply, run, at = e.ID, c.Run, time.UnixMilli(e.TS)
	}
	return "", time.Time{}
}

func (h *TaskHandler) reviewEvidence(ctx context.Context, task map[string]json.RawMessage, intents map[string]taskNotificationIntent, run *taskExecution, room, leader string, age time.Duration) bool {
	var kind, reviewed string
	_ = json.Unmarshal(task["amend_notification"], &kind)
	_ = json.Unmarshal(task["leader_checked_reply"], &reviewed)
	if kind == "" || reviewed != run.Checkpoint.ReplyEvent {
		return true
	}
	wake := intents[kind]
	assigned := intents["assigned"]
	if !strings.HasPrefix(kind, "amended-") || wake.Status != "queued" || !strings.HasPrefix(wake.EventID, "$") || wake.Event.TaskID != assigned.Event.TaskID || wake.Event.DeliveryID != assigned.Event.DeliveryID || wake.ActorRole != "team-leader" || wake.ActorName != leader || !strings.HasPrefix(wake.Recipient, "@") || h.coordination == nil {
		return false
	}
	hdl := h.coordination
	events := hdl.recentTaskMessages(ctx, room, wake.ActorRole, leader, wake.Recipient)
	id, at := amendmentReply(events, wake.Recipient, wake.EventID)
	if id == "" || time.Since(at) < age || intents["submission-check"].CheckedReply == id {
		return false
	}
	run.Checkpoint.ReplyEvent = id
	return true
}

func (hdl *CoordinationHandler) recentTaskMessages(ctx context.Context, room, role, leader, sender string) []roomTurnEvent {
	if hdl.deps.Provisioner == nil || hdl.http == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	token, err := hdl.deps.Provisioner.AgentMatrixToken(ctx, role, leader)
	if err != nil || token == "" {
		return nil
	}
	filter, _ := json.Marshal(map[string][]string{"types": {"m.room.message"}, "senders": {sender}})
	target := strings.TrimRight(hdl.deps.MatrixConfig.ServerURL, "/") + "/_matrix/client/v3/rooms/" + url.PathEscape(room) + "/messages?dir=b&limit=12&filter=" + url.QueryEscape(string(filter))
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := hdl.http.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	var page struct {
		Chunk []roomTurnEvent `json:"chunk"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&page) != nil {
		return nil
	}
	return page.Chunk
}
