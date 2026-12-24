package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// Matrix/Tuwunel rejects PDUs above 65,535 bytes. Leave headroom for the
// Matrix event envelope, signatures and progress_only metadata.
const (
	matrixPDULimitBytes           = 65535
	matrixNotificationBudgetBytes = 48000
)

// matrixSendError preserves the HTTP-level cause that used to be collapsed
// into a generic "notification unavailable" error.
type matrixSendError struct {
	StatusCode int
	ErrCode    string
	ErrorText  string
	Body       string
	PDUBytes   int
}

func (e *matrixSendError) Error() string {
	status := e.StatusCode
	if status == 0 {
		status = -1
	}
	text := strings.TrimSpace(e.ErrorText)
	if text == "" {
		text = strings.TrimSpace(e.Body)
	}
	if len(text) > 240 {
		text = text[:240] + "..."
	}
	return fmt.Sprintf("matrix send failed status=%d errcode=%s pdu_bytes=%d: %s", status, e.ErrCode, e.PDUBytes, text)
}

func matrixContentBytes(content map[string]any) int {
	b, err := json.Marshal(content)
	if err != nil {
		return 0
	}
	return len(b)
}

// matrixCoordinationPayload keeps the Matrix wire compact: routing/session
// metadata only, no input text, task specs, final report or candidate results.
// The full payload remains in the authenticated receipt; the managed runtime
// fetches it from GET /api/v1/coordination/events/{id} (task_coordination
// .notification) and uses the receipt's canonical input as the prompt.
// This closes the M_TOO_LARGE class: the previous compact form still kept
// control.input, so a 59 KB spec produced a ~68.7 KB content (PDU 413).
func matrixCoordinationPayload(e coordinationEvent) map[string]any {
	payload := coordinationPayload(e)
	meta := coordinationMap(payload, "channel_meta")
	delete(meta, "teamharness_main_tasks")
	delete(meta, "teamharness_final_report")
	delete(payload, "input")
	payload["text"] = "Notification payload omitted from the Matrix message for PDU safety. Full coordination payload is available from GET /api/v1/coordination/events/" + e.ID + "."
	return payload
}

func compactMatrixNotification(e coordinationEvent) map[string]any {
	payload := matrixCoordinationPayload(e)
	payload["text"] = "Notification payload omitted from the Matrix message for PDU safety. Full coordination payload is available from GET /api/v1/coordination/events/" + e.ID + "."
	body := e.Recipient + " 协作事件 " + e.ID + " 的任务内容已通过 controller receipt 提供，请在任务房间读取后继续。"
	if e.TaskID != "" || e.MainTaskID != "" {
		task := e.TaskID
		if task == "" {
			task = e.MainTaskID
		}
		body = e.Recipient + " 协作事件 " + e.ID + "（taskId: " + task + "）的任务内容已通过 controller receipt 提供，请在任务房间读取后继续。"
	}
	return map[string]any{
		"msgtype":                     "m.text",
		"body":                        body,
		"m.mentions":                  map[string]any{"user_ids": []string{e.Recipient}},
		"org.agentteams.coordination": payload,
	}
}

// fitMatrixNotification guarantees the serialized Matrix content stays under
// the safe budget; when it does not, the payload is reduced to the compact
// receipt pointer (the runtime fetches the full payload from the controller).
func fitMatrixNotification(e coordinationEvent, content map[string]any) map[string]any {
	if matrixContentBytes(content) <= matrixNotificationBudgetBytes {
		return content
	}
	return compactMatrixNotification(e)
}

func matrixSendFailurePermanent(err error) bool {
	me, ok := err.(*matrixSendError)
	if !ok {
		return false
	}
	switch me.StatusCode {
	case http.StatusRequestEntityTooLarge, http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest, http.StatusNotFound:
		return true
	}
	if me.ErrCode == "M_TOO_LARGE" || me.ErrCode == "M_UNKNOWN_TOKEN" || me.ErrCode == "M_USER_DEACTIVATED" || me.ErrCode == "M_FORBIDDEN" {
		return true
	}
	return false
}

// matrixAuthRefreshable reports whether a manager token should be refreshed
// once before the failure is treated as permanent.
func matrixAuthRefreshable(err error, role string) bool {
	me, ok := err.(*matrixSendError)
	if !ok || role != authpkg.RoleManager {
		return false
	}
	return me.StatusCode == http.StatusUnauthorized || me.StatusCode == http.StatusForbidden || me.ErrCode == "M_UNKNOWN_TOKEN" || me.ErrCode == "M_USER_DEACTIVATED"
}
