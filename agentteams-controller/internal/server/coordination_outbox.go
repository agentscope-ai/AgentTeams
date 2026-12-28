package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"k8s.io/apimachinery/pkg/util/wait"
)

const coordinationPending = "control/coordination/pending/"
const coordinationDone = "control/coordination/completed/"

type coordinationDelivery struct {
	DeliveredAt       time.Time            `json:"delivered_at,omitempty"`
	SentAt            time.Time            `json:"sent_at,omitempty"`
	ReportSnapshot    string               `json:"report_snapshot,omitempty"`
	ArtifactEvents    map[string]string    `json:"artifact_events,omitempty"`
	Transport         string               `json:"transport,omitempty"`
	Approvals         map[string]string    `json:"approvals,omitempty"`
	Event             coordinationEvent    `json:"event"`
	Status            string               `json:"status"`
	NativeID          string               `json:"native_id,omitempty"`
	PreviousNativeIDs []string             `json:"previous_native_ids,omitempty"`
	Replays           int                  `json:"replays,omitempty"`
	CompletionCheckAt time.Time            `json:"completion_check_at,omitzero"`
	HandoffRetryable  bool                 `json:"handoff_retryable,omitempty"`
	HandoffCheckAt    time.Time            `json:"handoff_check_at,omitzero"`
	NativeStart       *service.WorkerStart `json:"native_start,omitempty"`
	Created           time.Time            `json:"created"`
	NextAttempt       time.Time            `json:"next_attempt"`
	LeaseUntil        time.Time            `json:"lease_until"`
	Attempts          int                  `json:"attempts"`
	Error             string               `json:"error,omitempty"`
	HTTPStatus        int                  `json:"http_status,omitempty"`
	PDUBytes          int                  `json:"pdu_bytes,omitempty"`
	FailureKind       string               `json:"failure_kind,omitempty"`
	LastErrorDetail   string               `json:"last_error_detail,omitempty"`
	MatrixEventID     string               `json:"matrix_event_id,omitempty"`
	AckEventID        string               `json:"ack_event_id,omitempty"`
	UserEventID       string               `json:"user_event_id,omitempty"`
	FailureEventID    string               `json:"failure_event_id,omitempty"`
}

// PostEvent acknowledges durable queue admission, not delivery or acceptance.
func (h *CoordinationHandler) PostEvent(w http.ResponseWriter, r *http.Request) {
	if h.deps.OSS == nil {
		writeError(w, 503, "coordination storage unavailable")
		return
	}
	var event coordinationEvent
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := decoder.Decode(&event); err != nil {
		writeError(w, 400, "invalid coordination event")
		return
	}
	admission, err := h.enqueue(r.Context(), event, authpkg.CallerFromContext(r.Context()))
	if err != nil {
		var failure *coordinationAdmissionError
		if errors.As(err, &failure) {
			writeError(w, failure.Status, failure.Message)
		} else {
			writeError(w, 503, "coordination admission unavailable")
		}
		return
	}
	status := 202
	if admission.External {
		status = 200
	}
	httputil.WriteJSON(w, status, admission)

}

// outboxDeferral remembers, per pending receipt key, the next time the drain
// should read it again. Backed-off receipts and active leases
// are then not fetched on every 2 s tick. The durable queue stays authoritative:
// the map only avoids redundant reads within this process.
//
// maxOutboxDeferrals bounds the hint map (T-63). The pre-#2028 backoffCache
// had this cap; #2028's deferral dropped it, so a backlog of backed-off
// receipts could grow the map without limit and make every 2 s prune scan it
// in full. Evicting a hint is always safe: waiting() re-derives the deadline
// from the durable LeaseUntil/NextAttempt on the next fetch, so the worst
// case is one redundant GetObject, never a missed or early delivery.
const maxOutboxDeferrals = 4096

type outboxDeferral struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (d *outboxDeferral) waiting(key string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	until, ok := d.until[key]
	if !ok {
		return false
	}
	if !until.After(now) {
		delete(d.until, key)
		return false
	}
	return true
}

func (d *outboxDeferral) deferUntil(key string, until time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.until == nil {
		d.until = make(map[string]time.Time)
	}
	if _, ok := d.until[key]; !ok && len(d.until) >= maxOutboxDeferrals {
		for k := range d.until {
			delete(d.until, k)
			break
		}
	}
	d.until[key] = until
}

// prune drops expired entries, including keys whose receipts were archived or
// deleted and therefore never looked up again. The scan is bounded by
// maxOutboxDeferrals, so one prune per drain tick costs O(cap), not
// O(pending receipts).
func (d *outboxDeferral) prune(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, until := range d.until {
		if !until.After(now) {
			delete(d.until, key)
		}
	}
}

// The durable queue remains authoritative; this local hint only avoids waiting
// for the recovery scan. Coalescing hints is safe because each drain scans it.
func (h *CoordinationHandler) wakeRunner() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// Run resumes pending receipts after restart. CAS leases serialize replicas;
// no model is involved in retry, address lookup, pause or stale-event decisions.
func (h *CoordinationHandler) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	// A slow storage scan or reminder must not hold up already queued
	// assignments. Each periodic job runs at most once at a time.
	var jobs sync.WaitGroup
	defer jobs.Wait()
	if h.taskNotifications != nil {
		jobs.Go(func() { wait.UntilWithContext(ctx, h.taskNotifications.recoverTaskNotifications, 15*time.Second) })
	}
	if h.assistant != nil {
		jobs.Go(func() { wait.UntilWithContext(ctx, h.scheduleAssistants, time.Minute) })
	}
	for {
		h.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-h.wake:
		}
	}
}
func (h *CoordinationHandler) drain(ctx context.Context) {
	if h.deps.OSS == nil {
		return
	}
	now := time.Now().UTC()
	h.outboxDefer.prune(now)
	cursor := ""
	for {
		entries, next, err := h.deps.OSS.ListObjectsRecursive(ctx, coordinationPending, cursor, 100)
		if err != nil {
			return
		}
		// Bound concurrent network I/O without serializing all Worker callbacks.
		sem := make(chan struct{}, 12)
		done := make(chan struct{}, len(entries))
		spawned := 0
		for _, entry := range entries {
			key := path.Join(coordinationPending, entry.Name)
			if h.outboxDefer.waiting(key, now) {
				// Backed off or leased: skip the fetch until its deadline.
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			spawned++
			go func() { defer func() { <-sem; done <- struct{}{} }(); h.step(ctx, key) }()
		}
		for i := 0; i < spawned; i++ {
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
		if next == "" {
			return
		}
		cursor = next
	}
}
func (h *CoordinationHandler) step(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	strict, ok := h.deps.OSS.(conditionalWriter)
	if !ok {
		return
	}
	data, err := h.deps.OSS.GetObject(ctx, key)
	if err != nil {
		return
	}
	var d coordinationDelivery
	if json.Unmarshal(data, &d) != nil {
		return
	}
	now := time.Now().UTC()
	// A confirmed failed first turn stays addressable until an operator
	// explicitly requeues it. No delivery lease or failure notice is needed,
	// but another replica may requeue it at any time. Do not cache the failure.
	if d.Status == "failed" && d.HandoffRetryable {
		return
	}
	// Admission can precede the prepared -> assigned commit. Its local wake
	// must recheck that queued intent immediately, while real delivery errors
	// retain their retry backoff and every execution still acquires the lease.
	waitingAssignment := d.Status == "queued" && d.Event.Kind == "task_assigned" && d.Error == ""
	if d.LeaseUntil.After(now) {
		h.outboxDefer.deferUntil(key, d.LeaseUntil)
		return
	}
	if d.NextAttempt.After(now) && !waitingAssignment {
		h.outboxDefer.deferUntil(key, d.NextAttempt)
		return
	}
	d.LeaseUntil = now.Add(30 * time.Second)
	claim, _ := json.Marshal(d)
	if strict.PutObjectIfMatchStrict(ctx, key, claim, contentETag(data)) != nil {
		return
	}
	if d.Status == "completed" || d.Status == "ignored" || d.Status == "failed" {
		// Resume a terminal receipt archive without invoking the Agent again.
	} else if d.Status == "dispatching" {
		// A crash/lost admission response is ambiguous. Never replay a possibly
		// side-effecting execution; a runtime idempotency receipt is required.
		d.Status = "failed"
		d.Error = "native admission outcome unknown; operator recovery required"
	} else {
		h.advance(ctx, &d, func() error {
			next, _ := json.Marshal(d)
			if err := strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(claim)); err != nil {
				return err
			}
			claim = next
			return nil
		})
	}
	if d.Status == "completed" && d.DeliveredAt.IsZero() {
		d.DeliveredAt = time.Now().UTC()
	}
	d.LeaseUntil = time.Time{}
	if d.Status == "failed" && !d.HandoffRetryable && d.FailureEventID == "" {
		id, err := h.projectEvent(ctx, d.Event, d.Event.ActorRole, d.Event.ActorName, d.Event.RoomID,
			d.Event.ID+"-failure", "协作通知未完成 · "+coordinationLabel(d.Event)+"\n"+d.Error+"\n回执："+d.Event.ID)
		if err == nil {
			d.FailureEventID = id
		}
	}
	d.NextAttempt = now.Add(2 * time.Second)
	if d.Error != "" {
		d.Attempts++
		d.NextAttempt = now.Add(10 * time.Second)
	}
	updated, _ := json.Marshal(d)
	if strict.PutObjectIfMatchStrict(ctx, key, updated, contentETag(claim)) != nil {
		return
	}
	if d.Status == "completed" || d.Status == "ignored" || d.Status == "failed" {
		if d.Status == "failed" && (d.HandoffRetryable || d.FailureEventID == "") {
			return
		}
		if err = h.deps.OSS.PutObjectIfAbsent(ctx, coordinationDone+d.Event.ID+".json", updated); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
			return
		}
		// Archive first: a repeated admission can always find its durable receipt.
		_ = h.deps.OSS.DeleteObject(ctx, key)
	}
}

// GetEvent exposes delivery receipts to the originating/receiving Agent and operators;
// task state and report contents stay on their existing scoped read surfaces.
func (h *CoordinationHandler) GetEvent(w http.ResponseWriter, r *http.Request) {
	if h.deps.OSS == nil {
		writeError(w, 503, "coordination storage unavailable")
		return
	}
	id := r.PathValue("id")
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		writeError(w, 404, "coordination receipt not found")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil {
		writeError(w, 403, "coordination receipt not available")
		return
	}
	for _, prefix := range []string{coordinationPending, coordinationDone} {
		data, err := h.deps.OSS.GetObject(r.Context(), prefix+id+".json")
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			writeError(w, 503, "coordination storage unavailable")
			return
		}
		var d coordinationDelivery
		if json.Unmarshal(data, &d) != nil {
			writeError(w, 503, "invalid coordination receipt")
			return
		}
		if d.Event.Kind == "assistant_digest" && caller.Role != authpkg.RoleAdmin {
			if _, err := h.resolveAssistant(r.Context(), d.Event, caller); err != nil {
				writeError(w, 404, "assistant execution no longer available")
				return
			}
		}
		recipient := false
		if d.Event.RecipientKind == "worker" && (caller.Role == authpkg.RoleWorker || caller.Role == authpkg.RoleTeamLeader) {
			worker, lookupErr := h.worker(r.Context(), caller.Username)
			recipient = lookupErr == nil && worker.Name == d.Event.RecipientName && worker.Status.MatrixUserID == d.Event.Recipient
		}
		if d.Event.RecipientKind == "manager" && caller.Role == authpkg.RoleManager {
			manager, lookupErr := h.manager(r.Context(), caller.Username)
			recipient = lookupErr == nil && manager.Name == d.Event.RecipientName && manager.Status.MatrixUserID == d.Event.Recipient
		}
		if caller.Role != authpkg.RoleAdmin && (caller.Username != d.Event.ActorName || caller.Role != d.Event.ActorRole) && !recipient {
			writeError(w, 404, "coordination receipt not found")
			return
		}
		httputil.WriteJSON(w, 200, map[string]any{"protocol": d.Event.Protocol, "event_id": id, "kind": d.Event.Kind, "project_id": d.Event.ProjectID, "main_task_id": d.Event.MainTaskID, "task_id": d.Event.TaskID, "status": d.Status, "created": d.Created, "error": d.Error, "http_status": d.HTTPStatus, "pdu_bytes": d.PDUBytes, "failure_kind": d.FailureKind, "last_error_detail": d.LastErrorDetail, "native_id": d.NativeID, "previous_native_ids": d.PreviousNativeIDs, "replays": d.Replays, "user_event_id": d.UserEventID, "artifact_events": d.ArtifactEvents, "artifacts": d.Event.Artifacts, "requester_room_id": coordinationString(d.Event.RequesterRoute, "target_session"), "failure_event_id": d.FailureEventID, "actor": d.Event.Actor, "recipient": d.Event.Recipient, "delivery_id": d.Event.DeliveryID, "submission_id": d.Event.SubmissionID, "room_id": d.Event.RoomID, "transport": d.Transport, "control": coordinationPayload(d.Event)})
		return
	}
	writeError(w, 404, "coordination receipt not found")
}
