package server

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Stored under the server-owned submitted notification. A new delivery of
// the same submission must not generate a second authorization prompt.
type taskReviewCard struct {
	EventID    string   `json:"event_id"`
	RequestID  string   `json:"request_id"`
	Submission string   `json:"submission_id"`
	Room       string   `json:"room_id"`
	Leader     string   `json:"leader"`
	Agent      string   `json:"agent_id"`
	Recipients []string `json:"recipients,omitempty"`
	Requester  string   `json:"requester"`
	Format     string   `json:"format,omitempty"`
	Receipt    string   `json:"receipt,omitempty"`
}

const reviewCardTool = "确认任务交付"

func (c taskReviewCard) content(task map[string]any, status string) map[string]any {
	title := coordinationString(task, "title")
	if title == "" {
		title = coordinationString(task, "task_id")
	}
	labels := map[string]string{"pending": "待你确认", "approved": "已批准，等待队长验收", "rejected": "已拒绝", "cancelled": "已失效"}
	body := title + " · " + labels[status]
	data := map[string]any{"version": 1, "runtime": "task", "reply_format": "task_review", "task_id": task["task_id"],
		"request_id": c.RequestID, "context_id": c.Submission, "status": status, "tool_name": reviewCardTool}
	if status == "pending" {
		data["parameters"] = "执行节点 " + coordinationString(task, "task_id") + "\n提交版本 " + c.Submission
		data["risk_details"] = "是否批准「" + title + "」这份提交？队长验收通过后将启动后续步骤，可能产生费用。拒绝会暂停后续执行。"
	}
	recipients := c.Recipients
	if len(recipients) == 0 {
		recipients = []string{c.Requester}
	}
	return map[string]any{"msgtype": "m.text", "body": body, "org.agentteams.approval": data, "m.mentions": map[string]any{"user_ids": recipients}}
}

func (h *TaskHandler) reviewRequester(ctx context.Context, team *v1beta1.Team, mxid string) string {
	var humans v1beta1.HumanList
	if !strings.HasPrefix(mxid, "@") || h.configReader.List(ctx, &humans, client.InNamespace(h.namespace)) != nil {
		return ""
	}
	var name string
	for i := range humans.Items {
		human := &humans.Items[i]
		if human.Status.MatrixUserID != mxid {
			continue
		}
		if name != "" || !human.DeletionTimestamp.IsZero() || !(human.Spec.PermissionLevel == 1 || human.Spec.PermissionLevel == 2 && taskRoomHumanAllowed(team, human)) {
			return ""
		}
		name = human.Name
	}
	return name
}

func (h *TaskHandler) recordReviewDecision(ctx context.Context, task map[string]any, actor, mxid, decision string) error {
	assignee, err := h.coordination.worker(ctx, coordinationString(task, "assigned_to"))
	if err != nil {
		return err
	}
	for _, alias := range []string{assignee.Name, assignee.Spec.EffectiveWorkerName(assignee.Name), assignee.Status.MatrixUserID} {
		if alias != "" && (canonicalAccount(actor) == canonicalAccount(alias) || mxid != "" && canonicalAccount(mxid) == canonicalAccount(alias)) {
			return errors.New("self approval forbidden")
		}
	}
	record, err := ensureReviewRequest(task)
	if err != nil || record["resolved"] == true {
		return errors.New("open approval required")
	}
	record["resolved"], record["resolvedActor"], record["resolvedRole"] = true, "human:"+actor, "human"
	record["decision"] = decision
	if mxid != "" {
		record["resolvedMatrixUserId"] = mxid
	}
	record["resolvedVia"], record["resolvedAt"] = "task_api", time.Now().UTC().Format(time.RFC3339Nano)
	return nil
}

func queueReviewRound(task map[string]any, action, actor, trigger string) {
	notice := coordinationMap(coordinationMap(task, "task_notifications"), "submitted")
	event := coordinationMap(notice, "event")
	event["delivery_id"] = canonicalNativeHash([]string{action, coordinationString(task, "task_id"), coordinationString(task, "submission_id"), trigger})
	notice["status"] = "pending"
	delete(notice, "event_id")
	delete(notice, "recipient")
	appendTaskOperationHistory(task, "submitted", "submitted", action, actor)
}

// A delivered pending card needs no polling. The decision write changes the
// node ETag and schedules the terminal receipt. Keep retrying failed sends.
func (h *TaskHandler) reconcileReviewCard(ctx context.Context, key string, body []byte, intent taskNotificationIntent) bool {
	c := intent.ReviewCard
	if c != nil && c.Receipt != "" {
		return true
	}
	var task map[string]any
	if json.Unmarshal(body, &task) != nil {
		return false
	}
	state := humanReviewState(task)
	if c == nil && state != "pending" {
		return true
	}
	hnd := h.coordination
	store, ok := h.oss.(conditionalWriter)
	if !ok || hnd == nil || hnd.deps.Provisioner == nil || hnd.deps.MatrixConfig.ServerURL == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	id, mainID, sub := coordinationString(task, "task_id"), coordinationString(task, "main_task_id"), coordinationString(task, "submission_id")
	if !isSafeTaskID(mainID) || !isSafeTaskID(id) || path.Base(path.Dir(key)) != id {
		return false
	}
	main, err := hnd.read(ctx, path.Join(path.Dir(path.Dir(key)), mainID, "meta.json"))
	if err != nil {
		return false
	}
	room := coordinationString(main, "room_id")
	requester := coordinationString(coordinationMap(main, "task_origin"), "requester")
	active := main["task_kind"] == "main" && main["task_id"] == mainID && main["status"] == "in_progress" &&
		main["team_id"] == task["team_id"] && task["room_id"] == room && taskReviewMembership(main, task) &&
		task["task_review"] == nil && task["task_kind"] == "execution" && sub != "" && coordinationMap(task, "task_submission")["id"] == sub &&
		intent.Event.Kind == "task_submitted" && intent.Event.TaskID == id && intent.Event.MainTaskID == mainID && intent.Event.SubmissionID == sub
	notice := coordinationMap(coordinationMap(task, "task_notifications"), "submitted")

	switch {
	case c != nil && (state != "pending" || !active || c.Room != room || c.Requester != requester || c.Submission != sub || main["assigned_to"] != c.Agent):
		status := "cancelled"
		if c.Submission == sub {
			if decision := submissionDecision(task); decision == "approved" || decision == "rejected" {
				status = decision
			} else if state == "approved" {
				status = state
			}
		}
		c.Receipt, err = hnd.sendMatrixContent(ctx, "worker", c.Leader, c.Room, c.RequestID+"-"+status, c.content(task, status), false)
		if err != nil {
			return false
		}
	case c != nil && c.EventID != "" && c.Format == "task_review":
		// A delivered card waits on the node. No Matrix timeline reads.
		return true
	default:
		if !active || intent.Status != "queued" || !isSafeTaskID(intent.EventID) || !strings.HasPrefix(room, "!") {
			return false
		}
		leader, err := hnd.worker(ctx, intent.Recipient)
		if err != nil || leader.Status.MatrixUserID != main["assigned_to"] || leader.Status.MatrixUserID == "" {
			return false
		}
		team, err := hnd.memberTeam(ctx, leader.Name, "team_leader", coordinationString(main, "team_id"))
		if err != nil {
			return false
		}
		// Wait for a terminal delivery. A failed Leader notification must
		// not strand a separate, durable request for human approval. The
		// decision wakes a fresh review and never accepts the node itself.
		data, err := h.oss.GetObject(ctx, coordinationDone+intent.EventID+".json")
		var d coordinationDelivery
		if err != nil || json.Unmarshal(data, &d) != nil || (d.Status != "completed" && d.Status != "failed") || d.Event.ID != intent.EventID ||
			d.Event.TaskID != id || d.Event.SubmissionID != sub || d.Event.RoomID != room || d.Event.Recipient != leader.Status.MatrixUserID {
			return false
		}
		var recipients []string
		identity := []string{room, id, sub}
		if coordinatorTask(main) {
			a, err := hnd.mainAudience(ctx, main)
			recipients = a.recipients()
			if err != nil || len(recipients) == 0 {
				return false
			}
		} else {
			// Preserve already-issued transaction IDs for legacy tasks.
			identity = append(identity, requester)
		}
		if !coordinatorTask(main) && h.reviewRequester(ctx, team, requester) == "" {
			return false
		}
		c = &taskReviewCard{Format: "task_review", Recipients: recipients, RequestID: "task-review-v1:" + canonicalNativeHash(identity)[:32], Submission: sub, Room: room, Leader: leader.Name, Agent: leader.Status.MatrixUserID, Requester: requester}
		c.EventID, err = hnd.sendMatrixContent(ctx, "worker", c.Leader, c.Room, c.RequestID+"-node", c.content(task, "pending"), false)
		if err != nil {
			return false
		}
	}
	notice["review_card"] = c
	next, err := json.Marshal(task)
	if err != nil || len(next) > taskMetaCommitMaxBytes || store.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) != nil {
		return false
	}
	return false
}
