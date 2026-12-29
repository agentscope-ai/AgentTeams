package task

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
)

// authorizeLoop applies A1-style scope ACL to loops (13/30 section 4.5):
// project loops keep the project ACL; team loops require the caller's own
// team (admin bypasses); independent plans are owner-private (404 otherwise
// so existence never leaks).
func (h *Handler) authorizeLoop(ctx context.Context, r *http.Request, l *Loop, write bool) error {
	c := CallerFromRequest(r)
	if l.ProjectUID != "" {
		return h.authorizeProject(ctx, r, l.ProjectUID, write)
	}
	if c.IsAdmin() {
		return nil
	}
	if l.TeamUID != "" {
		if c.TeamUID == l.TeamUID {
			return nil
		}
		if write {
			return ErrForbidden
		}
		return ErrLoopNotFound
	}
	if l.OwnerID != "" && l.OwnerID == c.ActorID {
		return nil
	}
	if write {
		return ErrForbidden
	}
	return ErrLoopNotFound
}

// loopsFrozen is the Persist-era freeze (design §2): loops are no longer
// created or resumed — stock loops are drained read-only and new work runs
// under Persist watches instead. Writes answer 410 Gone.
var loopsFrozen = true

// createLoop serves POST /loops (A2: project/team optional, scope=principal).
// Frozen: new loop creation is refused (410 Gone).
func (h *Handler) createLoop(w http.ResponseWriter, r *http.Request) {
	if loopsFrozen {
		writeJSON(w, http.StatusGone, map[string]any{"code": "loops_frozen", "error": "loop creation is frozen; use Persist watches"})
		return
	}
	var body struct {
		TeamUID        string          `json:"team_uid"`
		ProjectUID     string          `json:"project_uid"`
		Name           string          `json:"name"`
		Goal           string          `json:"goal"`
		Trigger        json.RawMessage `json:"trigger"`
		MaxIterations  int             `json:"max_iterations"`
		MaxHumanTouch  int             `json:"max_human_touch"`
		MinIntervalSec int             `json:"min_interval_seconds"`
		MaxIntervalSec int             `json:"max_interval_seconds"`
		TaskID         string          `json:"task_id"`
		OwnerType      string          `json:"owner_type"`
		OwnerID        string          `json:"owner_id"`
		TargetKind     string          `json:"target_kind"`
		TargetID       string          `json:"target_id"`
		TargetRoomID   string          `json:"target_room_id"`
		SenderType     string          `json:"sender_type"`
		SenderID       string          `json:"sender_id"`
		Prompt         string          `json:"prompt"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	c := CallerFromRequest(r)
	if body.ProjectUID != "" {
		if err := h.authorizeProject(r.Context(), r, body.ProjectUID, true); err != nil {
			writeTaskError(w, err)
			return
		}
	} else if !c.IsAdmin() && body.TeamUID != "" && c.TeamUID != body.TeamUID {
		// scoping a team plan to a foreign team is an explicit intent: 403.
		writeTaskError(w, ErrForbidden)
		return
	}
	if body.OwnerID != "" && !c.IsAdmin() && body.OwnerID != c.ActorID {
		writeTaskError(w, ErrForbidden)
		return
	}
	l, err := h.Store.CreateLoop(r.Context(), &Loop{
		TeamUID: body.TeamUID, ProjectUID: body.ProjectUID, Name: body.Name, Goal: body.Goal,
		Trigger: body.Trigger, MaxIterations: body.MaxIterations, MaxHumanTouch: body.MaxHumanTouch,
		MinIntervalSec: body.MinIntervalSec, MaxIntervalSec: body.MaxIntervalSec,
		TaskID: body.TaskID, OwnerType: body.OwnerType, OwnerID: body.OwnerID,
		TargetKind: body.TargetKind, TargetID: body.TargetID, TargetRoomID: body.TargetRoomID,
		SenderType: body.SenderType, SenderID: body.SenderID, Prompt: body.Prompt,
	}, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toLoopView(l))
}

func (h *Handler) loopAction(w http.ResponseWriter, r *http.Request, action string) {
	if loopsFrozen && action == "resume" {
		writeJSON(w, http.StatusGone, map[string]any{"code": "loops_frozen", "error": "loop resume is frozen; use Persist watches"})
		return
	}
	var body struct {
		Source string `json:"source"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	if h.ACL != nil {
		cur, err := h.Store.GetLoop(r.Context(), r.PathValue("id"))
		if err != nil {
			writeTaskError(w, err)
			return
		}
		if err := h.authorizeLoop(r.Context(), r, cur, true); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	l, err := h.Store.LoopAction(r.Context(), r.PathValue("id"), action, body.Source, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toLoopView(l))
}

// triggerLoop serves POST /loops/{id}/trigger (manual occurrence).
// Frozen with loop creation/resume: manual occurrence creation is a new
// dispatch write and answers 410 Gone.
func (h *Handler) triggerLoop(w http.ResponseWriter, r *http.Request) {
	if loopsFrozen {
		writeJSON(w, http.StatusGone, map[string]any{"code": "loops_frozen", "error": "manual loop trigger is frozen; use Persist watches"})
		return
	}
	l, err := h.Store.GetLoop(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeLoop(r.Context(), r, l, true); err != nil {
		writeTaskError(w, err)
		return
	}
	if len(l.PauseSources) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "loop_paused", "error": "loop is paused", "pause_sources": l.PauseSources})
		return
	}
	now := h.Store.now()
	occ, created, err := h.Store.TriggerManualOccurrence(r.Context(), l, actorOf(r), now)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"occurrence": toOccurrenceView(occ), "created": created})
}

func (h *Handler) listLoopOccurrences(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	l, err := h.Store.GetLoop(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeLoop(r.Context(), r, l, false); err != nil {
		writeTaskError(w, err)
		return
	}
	list, err := h.Store.ListOccurrences(r.Context(), l.ID, r.URL.Query().Get("status"), limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, o := range list {
		out = append(out, toOccurrenceView(o))
	}
	writeJSON(w, http.StatusOK, map[string]any{"occurrences": out})
}

func (h *Handler) listLoopIterations(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := h.Store.ListIterations(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, it := range list {
		out = append(out, map[string]any{
			"id": it.ID, "loop_id": it.LoopID, "occurrence_id": it.OccurrenceID, "n": it.N,
			"status": it.Status, "dispatch_ref": it.DispatchRef, "next_action": it.NextAction,
			"kick_state": it.KickState, "created_at": it.CreatedAt, "updated_at": it.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"iterations": out})
}

func (h *Handler) getOccurrence(w http.ResponseWriter, r *http.Request) {
	o, err := h.Store.GetOccurrence(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toOccurrenceView(o))
}

func toOccurrenceView(o *Occurrence) map[string]any {
	v := map[string]any{
		"id": o.ID, "loop_id": o.LoopID, "trigger_kind": o.TriggerKind,
		"window_start": o.WindowStart, "window_end": o.WindowEnd, "status": o.Status,
		"attempt": o.Attempt, "created_at": o.CreatedAt, "updated_at": o.UpdatedAt,
	}
	if o.TaskID != "" {
		v["task_id"] = o.TaskID
	}
	if o.SenderType != "" {
		v["sender_type"] = o.SenderType
		v["sender_id"] = o.SenderID
	}
	if o.RoomID != "" {
		v["room_id"] = o.RoomID
	}
	if o.OwnerType != "" {
		v["owner_type"] = o.OwnerType
		v["owner_id"] = o.OwnerID
	}
	if o.DeliveredAt != nil {
		v["delivered_at"] = o.DeliveredAt
	}
	return v
}

// updateOccurrenceStatus serves POST /loops/{id}/occurrences/{oid}/status.
// Delivery is a controller/manager-side action, so only the system admin
// can report delivered/answered (13/30 section 5).
func (h *Handler) updateOccurrenceStatus(w http.ResponseWriter, r *http.Request) {
	if !CallerFromRequest(r).IsAdmin() {
		writeTaskError(w, ErrForbidden)
		return
	}
	var body struct {
		Status string `json:"status"`
		TaskID string `json:"task_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	l, err := h.Store.GetLoop(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeLoop(r.Context(), r, l, true); err != nil {
		writeTaskError(w, err)
		return
	}
	o, err := h.Store.UpdateOccurrenceStatus(r.Context(), r.PathValue("oid"), body.Status, body.TaskID, actorOf(r), h.Store.now())
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toOccurrenceView(o))
}
